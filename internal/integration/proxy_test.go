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
			try { await read } catch { return http.text("cancelled") }
			return http.text("completed")
		})`, upstream.URL),
	})
	w := httptest.NewRecorder()
	pages.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api", nil))
	if w.Code != http.StatusOK || w.Body.String() != "cancelled" {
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
		if r.Header.Get("Authorization") != "" || r.Header.Get("X-Pages-Mount") != "" {
			t.Error("proxy forwarded a private header")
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
		"app/main.js":       fmt.Sprintf("serve(request => http.proxy(request, %q))", upstream.URL+"/base"),
	})
	pages := previewRepository(t, "repo", source)
	r := httptest.NewRequest(http.MethodPost, "http://docs.pages.example.net/repo/api/example?query=1", strings.NewReader("payload"))
	r.Header.Set("Authorization", "Bearer private")
	w := httptest.NewRecorder()
	pages.ServeHTTP(w, r)
	if w.Code != http.StatusOK || w.Body.String() != "POST /base/example?query=1 payload" {
		t.Fatalf("proxy response %d %q", w.Code, w.Body.String())
	}
}
