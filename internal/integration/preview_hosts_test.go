package integration_test

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestPreviewRepositoryMountAcceptsAnyHost(t *testing.T) {
	source := writeSiteFixture(t, map[string]string{
		".pages.yaml":       mixedConfig,
		"public/index.html": "site",
		"app/main.js":       "serve(request => http.text(request.url))",
	})
	pages := previewRepository(t, "demo", source)
	for _, test := range []struct {
		host, path, body string
		status           int
	}{
		{"localhost:8080", "/demo/", "site", http.StatusOK},
		{"[::1]:8080", "/demo/", "site", http.StatusOK},
		{"workbench.example.net:8080", "/demo/api?limit=1", "http://workbench.example.net:8080/demo/api?limit=1", http.StatusOK},
		{"workbench.example.net:8080", "/demo", "", http.StatusPermanentRedirect},
		{"workbench.example.net:8080", "/demonstration/", "", http.StatusNotFound},
	} {
		w := httptest.NewRecorder()
		r := httptest.NewRequest(http.MethodGet, test.path, nil)
		r.Host = test.host
		pages.ServeHTTP(w, r)
		if w.Code != test.status || test.body != "" && w.Body.String() != test.body {
			t.Errorf("%s%s returned %d %q, want %d %q", test.host, test.path, w.Code, w.Body.String(), test.status, test.body)
		}
		if test.status == http.StatusPermanentRedirect && w.Header().Get("Location") != "./demo/" {
			t.Errorf("directory redirect: %v", w.Header())
		}
	}
}

func TestPreviewBrowserRequests(t *testing.T) {
	pages := previewSite(t, map[string]string{
		".pages.yaml":       mixedConfig,
		"public/index.html": "site",
		"app/main.js": `serve(request => http.text(request.headers.get("Cookie") ?? "no cookie", {
			headers: {"Set-Cookie": "example=ready; Path=/"}
		}))`,
	})
	const previewURL = "http://preview.example.net/api"
	req := httptest.NewRequest(http.MethodGet, previewURL, nil)
	req.Header.Set("Cookie", "example=local")
	w := httptest.NewRecorder()
	pages.ServeHTTP(w, req)
	if w.Code != http.StatusOK || w.Body.String() != "example=local" || w.Header().Get("Set-Cookie") == "" {
		t.Fatalf("local HTTP cookie: %d %v %q", w.Code, w.Header(), w.Body.String())
	}

	req = httptest.NewRequest(http.MethodOptions, previewURL, nil)
	req.Header.Set("Origin", "http://another.example.net")
	req.Header.Set("Access-Control-Request-Method", http.MethodPut)
	req.Header.Set("Access-Control-Request-Headers", "X-Preview")
	w = httptest.NewRecorder()
	pages.ServeHTTP(w, req)
	if w.Code != http.StatusNoContent || w.Header().Get("Access-Control-Allow-Origin") != "*" ||
		w.Header().Get("Access-Control-Allow-Methods") != http.MethodPut || w.Header().Get("Access-Control-Allow-Headers") != "X-Preview" {
		t.Fatalf("cross-origin preflight: %d %v", w.Code, w.Header())
	}

	req = httptest.NewRequest(http.MethodGet, previewURL, nil)
	req.Header.Set("Origin", "http://another.example.net")
	req.Header.Set("Cookie", "example=local")
	w = httptest.NewRecorder()
	pages.ServeHTTP(w, req)
	if w.Code != http.StatusOK || w.Body.String() != "no cookie" || w.Header().Get("Access-Control-Allow-Origin") != "*" ||
		w.Header().Get("Access-Control-Allow-Credentials") != "" {
		t.Fatalf("cross-origin request: %d %v %q", w.Code, w.Header(), w.Body.String())
	}
}
