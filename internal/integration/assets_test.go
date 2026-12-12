package integration_test

import (
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"gopkg.d7z.net/gitea-pages/internal/app"
)

func TestDeploymentAssetsBeforeSiteSelection(t *testing.T) {
	const themeURL = "/@gitea-pages/assets/css/theme.css"
	root := writeSiteFixture(t, map[string]string{
		"config.yaml": `server:
  error_page: error.html
  assets: { directory: public }
data: { directory: data }
gitea: { data_namespace: test }
`,
		"error.html":           `<link rel="stylesheet" href="` + themeURL + `">{{.Status}}`,
		"public/css/theme.css": "body{}",
		"public/.git/config":   "private",
	})
	cfg, err := app.LoadConfig(filepath.Join(root, "config.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	pages, err := app.Open(cfg, app.Options{Preview: true, EphemeralScriptData: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pages.Close)
	head := serveRequest(pages, http.MethodHead, themeURL)
	if head.Code != http.StatusOK || head.Body.Len() != 0 || head.Header().Get("Content-Length") != "6" || head.Header().Get("ETag") == "" {
		t.Fatalf("asset HEAD: %d %v", head.Code, head.Header())
	}
	post := serveRequest(pages, http.MethodPost, themeURL)
	if post.Code != http.StatusMethodNotAllowed || post.Header().Get("Allow") != "GET, HEAD" || post.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("asset POST: %d %v", post.Code, post.Header())
	}
	if err := os.Symlink(filepath.Join(root, "config.yaml"), filepath.Join(root, "public", "outside")); err == nil {
		w := serveRequest(pages, http.MethodGet, "/@gitea-pages/assets/outside")
		if w.Code != http.StatusNotFound {
			t.Fatalf("outside symlink: %d", w.Code)
		}
	}
	if w := serveRequest(pages, http.MethodGet, "/deep/page"); w.Code != 503 || !strings.Contains(w.Body.String(), themeURL) {
		t.Fatalf("initial error: %d %q", w.Code, w.Body.String())
	}
	if w := serveRequest(pages, http.MethodGet, themeURL); w.Code != 200 || w.Body.String() != "body{}" || w.Header().Get("Cache-Control") != "no-cache" {
		t.Fatalf("unready assets: %d %v %q", w.Code, w.Header(), w.Body.String())
	}
	site := writeSiteFixture(t, map[string]string{
		".pages.yaml": "version: 1\nservices: { main: { runtime: goja, entry: main.js } }\nroutes: [{path: /, service: main}]",
		"main.js":     `serve(req => http.text(req.routePath))`,
	})
	if err := pages.Preview(t.Context(), "docs", ".pages", site, false); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		path string
		code int
		want string
	}{
		{themeURL, 200, "body{}"},
		{"/@gitea-pages-other", 200, "/@gitea-pages-other"},
		{"/@gitea-pages", 404, ""},
		{"/@gitea-pages/assets/", 404, ""},
		{"/@gitea-pages/assets/css", 404, ""},
		{"/@gitea-pages/assets/missing", 404, ""},
		{"/@gitea-pages/assets/.git/config", 404, ""},
		{"/@gitea-pages/assets/%2E%2E/config.yaml", 400, ""},
	} {
		w := serveRequest(pages, http.MethodGet, tc.path)
		if w.Code != tc.code || tc.want != "" && w.Body.String() != tc.want {
			t.Errorf("%s: %d %q", tc.path, w.Code, w.Body.String())
		}
		if tc.code >= 400 && (strings.Contains(w.Body.String(), themeURL) || w.Header().Get("Cache-Control") != "no-store") {
			t.Errorf("asset error %s: %v %q", tc.path, w.Header(), w.Body.String())
		}
	}
	if err := pages.Preview(t.Context(), "docs", "demo", site, false); err != nil {
		t.Fatal(err)
	}
	for path, want := range map[string]string{themeURL: "body{}", "/demo" + themeURL: themeURL} {
		if w := serveRequest(pages, http.MethodGet, path); w.Code != 200 || w.Body.String() != want {
			t.Errorf("%s: %d %s", path, w.Code, w.Body.String())
		}
	}
	if w := serveRequest(pages, http.MethodGet, "/outside"); w.Code != 404 || !strings.Contains(w.Body.String(), themeURL) {
		t.Fatalf("global 404: %s", w.Body.String())
	}
}
