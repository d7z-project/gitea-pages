package integration_test

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"gopkg.d7z.net/gitea-pages/internal/app"
)

func TestPreviewPersistenceAndDiagnostics(t *testing.T) {
	site := writeSiteFixture(t, map[string]string{
		".pages.yaml": mixedConfig, "public/index.html": "static",
		"app/main.js": `serve(async () => {
			const db = kv.repo("visits")
			const count = Number(db.get("count") ?? 0) + 1
			db.set("count", String(count))
			if (count === 1) await storage.writeFile("message", "hello")
			console.log("visit", count)
			return http.text(await storage.readFile("message", "utf8") + count)
		})`,
	})
	cfg := app.Config{
		Data:  app.DataConfig{Directory: filepath.Join(t.TempDir(), "preview #100%")},
		Gitea: app.GiteaConfig{DataNamespace: "preview"},
	}
	for _, want := range []string{"hello1", "hello2"} {
		pages, err := app.Open(cfg, app.Options{Preview: true, Debug: true})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(pages.Close)
		if err = pages.Preview(t.Context(), "preview", ".pages", site, false); err != nil {
			t.Fatal(err)
		}
		w := httptest.NewRecorder()
		pages.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api", nil))
		if w.Code != http.StatusOK || w.Body.String() != want {
			t.Fatalf("preview returned %d %q, want %q", w.Code, w.Body.String(), want)
		}
		id := w.Header().Get("X-Request-ID")
		debug := httptest.NewRecorder()
		pages.Management().ServeHTTP(debug, httptest.NewRequest(http.MethodGet, "/debug/"+id, nil))
		trace := debug.Body.String()
		if debug.Code != http.StatusOK || !strings.Contains(trace, want) || !strings.Contains(trace, "visit") {
			t.Fatalf("request %s: %d %q", id, debug.Code, trace)
		}
		pages.Close()
	}
}

func TestPreviewInvalidReloadKeepsLastRelease(t *testing.T) {
	dir := writeSiteFixture(t, map[string]string{"index.html": "old"})
	pages := previewRepository(t, "repo", dir)
	check := func(want string) {
		t.Helper()
		w := httptest.NewRecorder()
		pages.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/repo/", nil))
		if w.Code != http.StatusOK || w.Body.String() != want {
			t.Fatalf("preview = %d %q, want %q", w.Code, w.Body.String(), want)
		}
	}
	config := filepath.Join(dir, ".pages.yaml")
	if err := os.WriteFile(config, []byte("version: 1\nroutes: []\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "index.html"), []byte("new"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := pages.Preview(t.Context(), "preview", "repo", dir, false); err == nil {
		t.Fatal("expected invalid route configuration")
	}
	check("old")
	if err := os.Remove(config); err != nil {
		t.Fatal(err)
	}
	if err := pages.Preview(t.Context(), "preview", "repo", dir, false); err != nil {
		t.Fatal(err)
	}
	check("new")
}
