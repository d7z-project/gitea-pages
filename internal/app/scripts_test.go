package app

import (
	"bufio"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/spf13/afero"
	"gopkg.d7z.net/middleware/storage"
)

func scriptFixture(t *testing.T, lifecycle, source string) string {
	t.Helper()
	root := t.TempDir()
	config := fmt.Sprintf(`version: 1
services:
  api:
    runtime: goja
    entry: app/index.js
    lifecycle: %s
routes:
  - path: /api
    service: api
  - path: /
    static:
      root: public
`, lifecycle)
	for file, body := range map[string]string{".pages.yaml": config, "public/index.html": "static", "app/index.js": source} {
		name := filepath.Join(root, filepath.FromSlash(file))
		if err := os.MkdirAll(filepath.Dir(name), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(name, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return root
}

func openScriptTestApp(t *testing.T, idle time.Duration) *App {
	t.Helper()
	cfg := Config{
		Data: DataConfig{Directory: t.TempDir()}, Gitea: GiteaConfig{DataNamespace: "test"},
		Scripts: ScriptConfig{MaxInstances: 1, IdleTimeout: idle},
	}
	a, err := Open(cfg, Options{Preview: true, EphemeralScriptData: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(a.Close)
	return a
}

func TestGojaColdStartAndIdleWithLiveSSE(t *testing.T) {
	a := openScriptTestApp(t, 250*time.Millisecond)
	source := scriptFixture(t, "on_demand", `
let n = 0
const router = http.router()
router.get("/", () => http.text(String(++n)))
router.get("/events", () => {
    const {stream,response} = http.sse()
    void stream.send("ready")
    return response
})
serve(router)
`)
	if err := a.Preview(t.Context(), "docs", "repo1", source, false); err != nil {
		t.Fatal(err)
	}
	svc := a.active[1].services["api"]
	a.scripts.mu.Lock()
	cold := len(a.scripts.instances) == 0
	a.scripts.mu.Unlock()
	if !cold {
		t.Fatal("on-demand publication retained a running VM")
	}

	const concurrent = 24
	seen := make(chan int, concurrent)
	var requests sync.WaitGroup
	for range concurrent {
		requests.Go(func() {
			w := httptest.NewRecorder()
			a.ServeHTTP(w, httptest.NewRequest(http.MethodGet, testRepoURL+"/api", nil))
			if w.Code != http.StatusOK {
				t.Errorf("cold request responded with %d", w.Code)
				return
			}
			n, err := strconv.Atoi(w.Body.String())
			if err != nil {
				t.Error(err)
			}
			seen <- n
		})
	}
	requests.Wait()
	close(seen)
	unique := make(map[int]bool)
	for n := range seen {
		if n < 1 || n > concurrent || unique[n] {
			t.Fatalf("unexpected request %d, cold start was not shared", n)
		}
		unique[n] = true
	}

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.Host = "docs.pages.example.net"
		a.ServeHTTP(w, r)
	}))
	t.Cleanup(server.Close)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, server.URL+"/repo1/api/events", nil)
	if err != nil {
		t.Fatal(err)
	}
	res, err := server.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	scan := bufio.NewScanner(res.Body)
	if res.StatusCode != http.StatusOK || !scan.Scan() || scan.Text() != "data: ready" {
		t.Fatalf("failed to open SSE, status %d, first line %q", res.StatusCode, scan.Text())
	}
	a.scripts.mu.Lock()
	inst := svc.instance
	a.scripts.mu.Unlock()
	a.scripts.maintain(time.Now().Add(time.Hour))
	if inst == nil || inst.ctx.Err() != nil {
		t.Fatal("instance holding an SSE connection was reclaimed")
	}
	cancel()
	select {
	case <-inst.done:
	case <-time.After(5 * time.Second):
		t.Fatal("idle scheduler did not reclaim the instance after SSE disconnected")
	}
	visit(t, a, testRepoURL+"/api", http.StatusOK, "1")
}

func TestGojaColdStartCancellationDuringReplacement(t *testing.T) {
	a := openScriptTestApp(t, time.Hour)
	first := scriptFixture(t, "on_demand", `serve(() => http.text("old"))`)
	next := scriptFixture(t, "on_demand", `serve(() => http.text("new"))`)
	if err := a.Preview(t.Context(), "docs", "repo1", first, false); err != nil {
		t.Fatal(err)
	}
	old := a.active[1].services["api"]
	gate := &gatedScriptFiles{Storage: old.host.Files, started: make(chan struct{}), resume: make(chan struct{})}
	old.host.Files = gate
	var resume sync.Once
	defer resume.Do(func() { close(gate.resume) })
	caller, cancel := context.WithCancel(t.Context())
	defer cancel()

	results := make(chan int, 2)
	request := func(ctx context.Context) {
		w := httptest.NewRecorder()
		a.ServeHTTP(w, httptest.NewRequest(http.MethodGet, testRepoURL+"/api", nil).WithContext(ctx))
		results <- w.Code
	}
	go request(caller)
	select {
	case <-gate.started:
	case <-time.After(5 * time.Second):
		t.Fatal("cold start did not open script")
	}
	go request(t.Context())
	awaitResource(t, func() bool {
		a.scripts.mu.Lock()
		defer a.scripts.mu.Unlock()
		return old.instance != nil && old.instance.users == 2
	})
	cancel()
	select {
	case <-results:
	case <-time.After(5 * time.Second):
		t.Fatal("canceled caller did not detach from initialization")
	}
	a.scripts.mu.Lock()
	inst := old.instance
	a.scripts.mu.Unlock()
	if inst.ctx.Err() != nil {
		t.Fatal("first caller canceled the shared initialization")
	}
	if err := a.Preview(t.Context(), "docs", "repo1", next, false); err != nil {
		t.Fatal(err)
	}
	if inst.ctx.Err() == nil {
		t.Fatal("old startup survived replacement")
	}
	resume.Do(func() { close(gate.resume) })
	select {
	case status := <-results:
		if status != http.StatusServiceUnavailable {
			t.Fatalf("retired startup returned %d", status)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("old request did not unblock")
	}
	visit(t, a, testRepoURL+"/api", http.StatusOK, "new")
}

func TestGojaResidentReplacesAtCapacity(t *testing.T) {
	a := openScriptTestApp(t, time.Hour)
	publish := func(lifecycle, value string) {
		t.Helper()
		source := scriptFixture(t, lifecycle, fmt.Sprintf(`
page.onActivate(() => { kv.repo("lifecycle").set("value", %q) })
serve(() => http.text(%q))
`, value, value))
		if err := a.Preview(t.Context(), "docs", "repo1", source, false); err != nil {
			t.Fatal(err)
		}
	}
	publish("always_on", "original")
	kv := a.user.Child("repo", "test", "1", "lifecycle")
	awaitResource(t, func() bool {
		value, _ := kv.Get(t.Context(), "value")
		return value == "original"
	})
	a.scripts.maintain(time.Now().Add(48 * time.Hour))
	visit(t, a, testRepoURL+"/api", http.StatusOK, "original")
	publish("always_on", "updated")
	awaitResource(t, func() bool {
		value, _ := kv.Get(t.Context(), "value")
		return value == "updated"
	})
	visit(t, a, testRepoURL+"/api", http.StatusOK, "updated")
	publish("on_demand", "request")
	visit(t, a, testRepoURL+"/api", http.StatusOK, "request")
}

func TestGojaCapacityEvictsOnlyIdleInstances(t *testing.T) {
	a := openScriptTestApp(t, time.Hour)
	source := scriptFixture(t, "on_demand", `serve(() => http.text("running"))`)
	if err := os.WriteFile(filepath.Join(source, ".pages.yaml"), []byte(`version: 1
services:
  api:
    runtime: goja
    entry: app/index.js
  other:
    runtime: goja
    entry: app/index.js
routes:
  - path: /api
    service: api
  - path: /other
    service: other
`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := a.Preview(t.Context(), "docs", "repo1", source, false); err != nil {
		t.Fatal(err)
	}
	first := a.active[1].services["api"]
	inst, err := first.acquire(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	const second = testRepoURL + "/other"
	w := httptest.NewRecorder()
	a.ServeHTTP(w, httptest.NewRequest(http.MethodGet, second, nil))
	first.release(inst)
	if w.Code != http.StatusServiceUnavailable || w.Header().Get("Retry-After") == "" || inst.ctx.Err() != nil {
		t.Fatalf("busy instance was displaced or retry response was lost: %d %v", w.Code, w.Header())
	}
	visit(t, a, second, http.StatusOK, "running")
	select {
	case <-inst.done:
	default:
		t.Fatal("new instance started before the idle one stopped")
	}
}

type gatedScriptFiles struct {
	storage.Storage
	started, resume chan struct{}
	once            sync.Once
}

func (f *gatedScriptFiles) Open(name string) (afero.File, error) {
	if name == "app/index.js" {
		f.once.Do(func() { close(f.started) })
		<-f.resume
	}
	return f.Storage.Open(name)
}

func awaitResource(t *testing.T, condition func() bool) {
	t.Helper()
	timeout := time.NewTimer(5 * time.Second)
	defer timeout.Stop()
	ticker := time.NewTicker(5 * time.Millisecond)
	defer ticker.Stop()
	for !condition() {
		select {
		case <-ticker.C:
		case <-timeout.C:
			t.Fatal("resource did not reach expected state")
		}
	}
}
