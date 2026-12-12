package integration_test

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"gopkg.d7z.net/gitea-pages/internal/app"
)

func writeSiteFixture(t *testing.T, files map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	for name, body := range files {
		target := filepath.Join(dir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(target), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(target, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func previewSite(t *testing.T, files map[string]string) *app.App {
	t.Helper()
	return previewDirectory(t, writeSiteFixture(t, files))
}

func previewDirectory(t *testing.T, dir string) *app.App {
	t.Helper()
	return previewRepository(t, ".pages", dir)
}

func previewRepository(t *testing.T, repo, dir string) *app.App {
	t.Helper()
	cfg := app.Config{Data: app.DataConfig{Directory: t.TempDir()}, Gitea: app.GiteaConfig{DataNamespace: "test"}}
	pages, err := app.Open(cfg, app.Options{Preview: true, EphemeralScriptData: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pages.Close)
	if err = pages.Preview(t.Context(), "preview", repo, dir, false); err != nil {
		t.Fatal(err)
	}
	return pages
}

func serveRequest(handler http.Handler, method, target string) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, httptest.NewRequest(method, target, nil))
	return w
}
