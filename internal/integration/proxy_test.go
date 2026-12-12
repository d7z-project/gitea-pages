package integration_test

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestGojaFetchAbortDuringBodyRead(t *testing.T) {
	cancelled := make(chan struct{})
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.(http.Flusher).Flush()
		select {
		case <-r.Context().Done():
			close(cancelled)
		case <-time.After(5 * time.Second):
			t.Error("upstream request still running")
		}
	}))
	t.Cleanup(upstream.Close)
	pages := previewSite(t, map[string]string{
		".pages.yaml": mixedConfig, "public/index.html": "static",
		"app/main.js": fmt.Sprintf(`serve(async () => {
			const controller = new AbortController()
			const response = await fetch(%q, {signal: controller.signal})
			const read = response.text()
			controller.abort()
			try { await read } catch (error) { return http.text(error.code) }
			return http.text("completed")
		})`, upstream.URL),
	})
	w := serveRequest(pages, http.MethodGet, "/api")
	if w.Code != http.StatusOK || w.Body.String() != "CANCELED" {
		t.Fatalf("fetch returned %d %q", w.Code, w.Body.String())
	}
	select {
	case <-cancelled:
	case <-time.After(time.Second):
		t.Fatal("upstream did not receive cancellation")
	}
}

func TestGojaProxyUsesMountPathAndStreamsBody(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "" || r.Header.Get("X-Pages-Mount") != "" || r.Header.Get("X-Pages-Route") != "" {
			t.Error("proxy forwarded a private header")
		}
		if r.URL.Path == "/base/hints" {
			w.WriteHeader(http.StatusEarlyHints)
			w.Header().Set("X-Request-ID", "upstream")
		}
		if r.URL.Path != "/base/example" {
			w.Header().Set("Cache-Control", "public, max-age=30")
			w.Header().Set("Expires", "Wed, 21 Oct 2037 07:28:00 GMT")
		}
		content, err := io.ReadAll(r.Body)
		if err != nil {
			t.Error(err)
		}
		_, _ = fmt.Fprintf(w, "%s %s %s", r.Method, r.URL.RequestURI(), content)
	}))
	t.Cleanup(upstream.Close)
	source := writeSiteFixture(t, map[string]string{
		".pages.yaml":       mixedConfig,
		"public/index.html": "static",
		"app/main.js": fmt.Sprintf(`serve(request => {
			const res = http.proxy(request, %q)
			if (request.routePath === "/private") res.headers.set("Cache-Control", "private, max-age=5")
			return res
		})`, upstream.URL+"/base"),
	})
	pages := previewRepository(t, "repo", source)
	r := httptest.NewRequest(http.MethodPost, "http://docs.pages.example.net/repo/api/example?query=1", strings.NewReader("payload"))
	r.Header.Set("Authorization", "Bearer private")
	r.Header.Set("X-Pages-Mount", "/forged")
	r.Header.Set("X-Pages-Route", "/forged")
	w := httptest.NewRecorder()
	pages.ServeHTTP(w, r)
	if w.Code != http.StatusOK || w.Result().Header.Get("Cache-Control") != "no-store" || w.Body.String() != "POST /base/example?query=1 payload" {
		t.Fatalf("proxy response %d %q", w.Code, w.Body.String())
	}
	for path, policy := range map[string]string{"private": "private, max-age=5", "public": "public, max-age=30"} {
		w := serveRequest(pages, http.MethodGet, "/repo/api/"+path)
		h := w.Result().Header
		if w.Code != 200 || strings.Join(h.Values("Cache-Control"), ",") != policy || (h.Get("Expires") == "") != (path == "private") {
			t.Fatalf("proxy %s: %d %v", path, w.Code, h)
		}
	}

	// A real connection can carry an informational response before the final headers.
	server := httptest.NewServer(pages)
	t.Cleanup(server.Close)
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, server.URL+"/repo/api/hints", nil)
	if err != nil {
		t.Fatal(err)
	}
	res, err := server.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = res.Body.Close() }()
	if res.StatusCode != http.StatusOK || res.Header.Get("Cache-Control") != "public, max-age=30" ||
		len(res.Header.Values("X-Request-ID")) != 1 || res.Header.Get("X-Request-ID") == "upstream" || !strings.Contains(res.Header.Get("Vary"), "Origin") {
		t.Fatalf("final response after early hints: %d %v", res.StatusCode, res.Header)
	}
}
