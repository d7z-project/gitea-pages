package app

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"

	"gopkg.d7z.net/gitea-pages/internal/giteasync"
)

const (
	apiPrefix   = "/forge/api/internal/pages"
	rootURL     = "http://pages.example.net"
	testCustom  = "manual.example.net"
	testRepoURL = "http://docs.pages.example.net/repo1"
)

type fakeGitea struct {
	mu                       sync.Mutex
	sites                    map[int64]giteasync.Site
	blobs                    map[string][]byte
	upper                    int64
	registered               int
	updates                  func()
	failPage                 bool
	delayDigest              string
	delayStart, delayRelease chan struct{}
	lostACK                  bool
	resultRequests           int
	reported                 []giteasync.DeploymentResult
}

func (g *fakeGitea) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("Authorization") != "Bearer test-secret" {
		w.WriteHeader(http.StatusForbidden)
		_ = json.NewEncoder(w).Encode(map[string]string{"code": "invalid_instance_token"})
		return
	}
	tail := strings.TrimPrefix(r.URL.Path, apiPrefix)
	if !strings.HasPrefix(r.URL.Path, apiPrefix) {
		http.NotFound(w, r)
		return
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	enc := json.NewEncoder(w)
	switch {
	case tail == "/instance" && r.Method == http.MethodPut:
		var root map[string]string
		if json.NewDecoder(r.Body).Decode(&root) != nil || root["root_url"] != rootURL {
			http.Error(w, "bad registration", http.StatusBadRequest)
			return
		}
		g.registered++
		_ = enc.Encode(giteasync.RegisterResponse{RootURL: rootURL, RootUpdatedUnixNano: 1})
	case tail == "/sites" || tail == "/sites/updated":
		value := func(k string) int64 { v, _ := strconv.ParseInt(r.URL.Query().Get(k), 10, 64); return v }
		until, since, after, afterID := value("until"), value("since"), value("after_time"), value("after_repo_id")
		if after != 0 && g.failPage {
			w.WriteHeader(http.StatusServiceUnavailable)
			_ = enc.Encode(map[string]string{"code": "pages_sync_failed"})
			return
		}
		if until == 0 {
			until = g.upper
		}
		if since > until {
			w.WriteHeader(http.StatusConflict)
			_ = enc.Encode(map[string]string{"code": "pages_cursor_ahead"})
			return
		}
		rows := []giteasync.Site{}
		for _, s := range g.sites {
			if s.PagesUpdatedUnixNano <= since || s.PagesUpdatedUnixNano > until || s.PagesUpdatedUnixNano < after || s.PagesUpdatedUnixNano == after && s.RepoID <= afterID {
				continue
			}
			rows = append(rows, s)
		}
		slices.SortFunc(rows, func(a, b giteasync.Site) int {
			if c := a.PagesUpdatedUnixNano - b.PagesUpdatedUnixNano; c != 0 {
				return int(c)
			}
			return int(a.RepoID - b.RepoID)
		})
		res := giteasync.SitesResponse{RootURL: rootURL, RootUpdatedUnixNano: 1, Until: until, ArchiveLimits: archiveLimits, Sites: rows}
		if len(rows) > 1 {
			res.Sites = rows[:1]
			res.NextCursor = &giteasync.Cursor{RepoID: rows[0].RepoID, PagesUpdatedUnixNano: rows[0].PagesUpdatedUnixNano}
			if tail == "/sites" && g.updates != nil {
				g.updates()
				g.updates = nil
			}
		}
		_ = enc.Encode(res)
	case strings.Contains(tail, "/content/"):
		parts := strings.Split(tail, "/")
		if len(parts) != 5 {
			http.NotFound(w, r)
			return
		}
		digest := parts[4]
		if g.delayDigest == digest {
			began, release := g.delayStart, g.delayRelease
			g.delayDigest = ""
			close(began)
			g.mu.Unlock()
			select {
			case <-r.Context().Done():
			case <-release:
			}
			g.mu.Lock()
		}
		blob, ok := g.blobs[digest]
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			_ = enc.Encode(map[string]string{"code": "pages_content_not_found"})
			return
		}
		_, _ = w.Write(blob)
	case tail == "/results" && r.Method == http.MethodPost:
		g.resultRequests++
		var result giteasync.DeploymentResult
		if err := json.NewDecoder(r.Body).Decode(&result); err != nil {
			http.Error(w, "bad result", http.StatusBadRequest)
			return
		}
		site := g.sites[result.RepoID]
		if result.AppliedPagesUpdatedUnixNano != site.PagesUpdatedUnixNano {
			w.WriteHeader(http.StatusConflict)
			_ = enc.Encode(map[string]string{"code": "state_changed"})
			return
		}
		if (result.DefaultPublished || result.CustomPublished) && (!result.ConfigApplied || result.ActualTarGzSHA256 != site.TarGzSHA256) {
			w.WriteHeader(http.StatusBadRequest)
			_ = enc.Encode(map[string]string{"code": "invalid_result"})
			return
		}
		g.reported = append(g.reported, result)
		if g.lostACK {
			g.lostACK = false
			conn, _, err := http.NewResponseController(w).Hijack()
			if err == nil {
				_ = conn.Close()
				return
			}
		}
		w.WriteHeader(http.StatusNoContent)
	default:
		http.NotFound(w, r)
	}
}

func makeArtifact(t *testing.T, body string) (string, []byte) {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "index.html"), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return packFixture(t, dir)
}

func packFixture(t *testing.T, dir string) (string, []byte) {
	t.Helper()
	var out bytes.Buffer
	digest, err := packDirectory(t.Context(), dir, &out)
	if err != nil {
		t.Fatal(err)
	}
	return digest, out.Bytes()
}

func remoteApp(t *testing.T, g *fakeGitea) (*App, Config) {
	t.Helper()
	remote := httptest.NewServer(g)
	t.Cleanup(remote.Close)
	token := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(token, []byte("test-secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := Config{Data: DataConfig{Directory: t.TempDir()}, Gitea: GiteaConfig{DataNamespace: "test", InstanceTokenFile: token, PagesURL: rootURL, URL: remote.URL + "/forge"}}
	return openRemote(t, cfg), cfg
}

func openRemote(t *testing.T, cfg Config) *App {
	t.Helper()
	a, err := Open(cfg, Options{EphemeralScriptData: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(a.Close)
	return a
}

func visit(t *testing.T, a *App, url string, want int, body string) {
	t.Helper()
	w := httptest.NewRecorder()
	a.ServeHTTP(w, httptest.NewRequest(http.MethodGet, url, nil))
	if w.Code != want || body != "" && w.Body.String() != body {
		t.Fatalf("%s: got %d %q, want %d %q", url, w.Code, w.Body.String(), want, body)
	}
}

func desired(id, rev int64, sha string) giteasync.Site {
	return giteasync.Site{RepoID: id, PagesUpdatedUnixNano: rev, TarGzSHA256: sha, OwnerName: "docs", RepoName: fmt.Sprintf("repo%d", id), Enabled: true}
}

func syncAndPublish(t *testing.T, pages *App) {
	t.Helper()
	if err := pages.syncSites(t.Context(), false); err != nil {
		t.Fatal(err)
	}
	if err := pages.publish(t.Context(), 1); err != nil {
		t.Fatal(err)
	}
}
