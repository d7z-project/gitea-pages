package integration_test

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestStaticRouteBoundaries(t *testing.T) {
	site := previewSite(t, map[string]string{
		".pages.yaml": `version: 1
routes:
  - path: /
    static:
      root: public
      not_found: 404.html
  - path: /spa
    static:
      root: public/spa
      spa_fallback: index.html
`,
		"public/index.html":        "home",
		"public/404.html":          "missing",
		"public/spa/index.html":    "spa",
		"public/assets/index.html": "asset",
	})
	for _, test := range []struct {
		path, accept, body string
		status             int
	}{
		{"/spa/hello", "text/html", "spa", http.StatusOK},
		{"/spa/hello", "application/json", "", http.StatusNotFound},
		{"/spa/hello", "application/json, text/html;q=0", "", http.StatusNotFound},
		{"/spa/hello", "text/html-extra", "", http.StatusNotFound},
		{"/spa/hello", "application/json, TEXT/HTML;q=0.5", "spa", http.StatusOK},
		{"/spa/app.js", "text/html", "", http.StatusNotFound},
		{"/spare", "text/html", "missing", http.StatusNotFound},
		{"/assets", "", "", http.StatusPermanentRedirect},
		{"/.pages.yaml", "", "", http.StatusNotFound},
		{"/assets/%2e%2e", "", "", http.StatusBadRequest},
		{"/assets%2findex.html", "", "", http.StatusBadRequest},
	} {
		r := httptest.NewRequest(http.MethodGet, "http://custom.example.net"+test.path, nil)
		r.Header.Set("Accept", test.accept)
		w := httptest.NewRecorder()
		site.ServeHTTP(w, r)
		if test.path == "/spa/hello" && !strings.Contains(strings.Join(w.Header().Values("Vary"), ","), "Accept") {
			t.Errorf("missing Accept variation: %v", w.Header())
		}
		if test.status == http.StatusNotFound && w.Header().Get("Cache-Control") != "no-store" {
			t.Errorf("404 was cacheable: %v", w.Header())
		}
		if w.Code != test.status || test.body != "" && w.Body.String() != test.body {
			t.Errorf("%s Accept=%q: %d %q", test.path, test.accept, w.Code, w.Body.String())
		}
	}
}

func TestStaticMountRelativeLinks(t *testing.T) {
	pages := previewRepository(t, "demo", "../../examples/static/routing")
	file := serveRequest(pages, http.MethodGet, "/demo/downloads/readme.txt")
	if file.Code != http.StatusOK || file.Header().Get("Cache-Control") != "no-cache" {
		t.Fatalf("preview cache override: %d %v", file.Code, file.Header())
	}
	for _, method := range []string{http.MethodGet, http.MethodHead} {
		request := httptest.NewRequest(method, "http://localhost/demo/app?lang=zh", nil)
		redirect := httptest.NewRecorder()
		pages.ServeHTTP(redirect, request)
		if redirect.Code != http.StatusPermanentRedirect || redirect.Header().Get("Cache-Control") != "no-cache" || redirect.Header().Get("Location") != "./app/?lang=zh" {
			t.Fatalf("%s mount: %d %v", method, redirect.Code, redirect.Header())
		}
		index, err := request.URL.Parse(redirect.Header().Get("Location"))
		if err != nil {
			t.Fatal(err)
		}
		response := serveRequest(pages, method, index.String())
		if response.Code != http.StatusOK || (method == http.MethodHead) != (response.Body.Len() == 0) {
			t.Fatalf("%s %s: %d %q", method, index, response.Code, response.Body.String())
		}
		if method == http.MethodHead {
			continue
		}
		asset, err := index.Parse("./main.js")
		if err != nil {
			t.Fatal(err)
		}
		script := serveRequest(pages, http.MethodGet, asset.String())
		if script.Code != http.StatusOK || !strings.Contains(script.Body.String(), "location.pathname") {
			t.Fatalf("%s: %d %q", asset, script.Code, script.Body.String())
		}
	}
}
