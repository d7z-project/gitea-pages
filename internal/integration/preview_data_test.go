package integration_test

import (
	"encoding/json"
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
		w := serveRequest(pages, http.MethodGet, "/api")
		if w.Code != http.StatusOK || w.Body.String() != want {
			t.Fatalf("preview returned %d %q, want %q", w.Code, w.Body.String(), want)
		}
		id := w.Header().Get("X-Request-ID")
		debug := serveRequest(pages.Management(), http.MethodGet, "/debug/"+id)
		trace := debug.Body.String()
		if debug.Code != http.StatusOK || debug.Header().Get("Cache-Control") != "no-store" || !strings.Contains(trace, want) || !strings.Contains(trace, "visit") {
			t.Fatalf("request %s: %d %q", id, debug.Code, trace)
		}
		pages.Close()
	}
}

func TestPreviewStatusAcrossReload(t *testing.T) {
	const config = mixedConfig + "  - path: /other\n    service: api\n"
	dir := writeSiteFixture(t, map[string]string{
		".pages.yaml": config, "public/index.html": "old",
		"app/main.js": `serve(request => {
			const s = page.status()
			if (![s, s.published, page.service, page.meta].every(Object.isFrozen) ||
				s === page.status() || !page.meta.preview || page.meta.repoId !== null ||
				s.desiredVersion !== null || s.lastSuccessfulSync !== null ||
				!s.current || s.version !== page.meta.version || !s.published.default || s.published.custom)
				throw new Error("invalid preview snapshot")
			const copy = request.clone()
			return http.json([page.service.name, page.service.runtime, s.state,
				s.failure, copy.domainType, copy.sitePath, copy.mountPath, copy.routePath, copy.requestId])
		})`,
	})
	pages := previewRepository(t, "repo", dir)
	check := func(mount, state, failure string) {
		t.Helper()
		w := httptest.NewRecorder()
		r := httptest.NewRequest(http.MethodGet, "/repo/"+mount+"/abc", nil)
		r.Header.Set("X-Request-ID", "external")
		pages.ServeHTTP(w, r)
		id := w.Header().Get("X-Request-ID")
		want := `["api","goja","` + state + `",` + failure + `,"preview","/repo/","/repo/` + mount + `","/abc","` + id + `"]`
		if w.Code != 200 || id == "" || id == "external" || w.Body.String() != want {
			t.Fatalf("got %d %q, want %q", w.Code, w.Body.String(), want)
		}
	}
	check("api", "ready", "null")
	file := filepath.Join(dir, ".pages.yaml")
	if err := os.WriteFile(file, []byte("version: 1\nroutes: []\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := pages.Preview(t.Context(), "preview", "repo", dir, false); err == nil {
		t.Fatal("expected invalid route configuration")
	}
	check("other", "degraded", `"preview_reload_failed"`)
	status := serveRequest(pages.Management(), http.MethodGet, "/status")
	var report struct{ Sites map[string]map[string]any }
	if err := json.Unmarshal(status.Body.Bytes(), &report); err != nil {
		t.Fatal(err)
	}
	if site := report.Sites["1"]; site["state"] != "degraded" || site["failure"] != "preview_reload_failed" || site["desired"] != "" {
		t.Fatalf("reload status: %v", site)
	}
	previous := serveRequest(pages, http.MethodGet, "/repo/")
	if previous.Body.String() != "old" {
		t.Fatalf("last working release: %q", previous.Body.String())
	}
	if err := os.WriteFile(file, []byte(config), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := pages.Preview(t.Context(), "preview", "repo", dir, false); err != nil {
		t.Fatal(err)
	}
	check("api", "ready", "null")
	if err := os.WriteFile(filepath.Join(dir, "public", "index.html"), []byte("new"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := pages.Preview(t.Context(), "preview", "repo", dir, false); err != nil {
		t.Fatal(err)
	}
	r := httptest.NewRequest(http.MethodGet, "/repo/", nil)
	r.Header.Set("If-None-Match", previous.Header().Get("ETag"))
	next := httptest.NewRecorder()
	pages.ServeHTTP(next, r)
	if next.Code != http.StatusOK || next.Body.String() != "new" || next.Header().Get("ETag") == previous.Header().Get("ETag") {
		t.Fatalf("new release: %d %v %q", next.Code, next.Header(), next.Body.String())
	}
}
