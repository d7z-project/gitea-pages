package app

import (
	"bufio"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func scriptFixture(t *testing.T, source string) string {
	t.Helper()
	root := t.TempDir()
	config := `version: 1
services:
  api:
    runtime: goja
    entry: app/index.js
routes:
  - path: /api
    service: api
  - path: /
    static:
      root: public
`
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
		Scripts: ScriptConfig{MaxInstances: 1, IdleTimeout: &idle},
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
	source := scriptFixture(t, `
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
	if a.scripts.Stats().Instances != 0 {
		t.Fatal("on-demand publication retained a running VM")
	}

	visit(t, a, testRepoURL+"/api", http.StatusOK, "1")
	server := httptest.NewServer(a)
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
	if stats := a.scripts.Stats(); stats.Streams != 1 || stats.Requests != 0 || stats.Idle != 0 {
		t.Fatalf("live SSE: %+v", stats)
	}
	visit(t, a, testRepoURL+"/api", http.StatusOK, "2")
	cancel()
	awaitResource(t, func() bool { return a.scripts.Stats().Instances == 0 })
	visit(t, a, testRepoURL+"/api", http.StatusOK, "1")
}

func TestGojaBackgroundReplacesAtCapacity(t *testing.T) {
	a := openScriptTestApp(t, time.Hour)
	publish := func(value string) {
		t.Helper()
		source := scriptFixture(t, fmt.Sprintf(`
page.onActivate(() => { setInterval(()=>{},60000);kv.repo("lifecycle").set("value", %q) })
serve(() => http.text(%q))
`, value, value))
		if err := a.Preview(t.Context(), "docs", "repo1", source, false); err != nil {
			t.Fatal(err)
		}
	}
	publish("original")
	kv := a.user.Child("repo", "test", "1", "lifecycle")
	awaitResource(t, func() bool {
		value, _ := kv.Get(t.Context(), "value")
		return value == "original"
	})
	if a.scripts.Stats().Background != 1 {
		t.Fatal("background interval lost")
	}
	visit(t, a, testRepoURL+"/api", http.StatusOK, "original")
	publish("updated")
	awaitResource(t, func() bool {
		value, _ := kv.Get(t.Context(), "value")
		return value == "updated"
	})
	visit(t, a, testRepoURL+"/api", http.StatusOK, "updated")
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

func TestGojaActivationCompletesOnce(t *testing.T) {
	a := openScriptTestApp(t, time.Hour)
	dir := scriptFixture(t, `
page.onActivate(async () => {
    const db = kv.repo("startup")
    db.set("starts",String(Number(db.get("starts"))+1))
    await new Promise(resolve => setImmediate(resolve))
    await new Promise(resolve => setTimeout(resolve, 5))
    await storage.writeFile("memo","done")
    db.set("step",await storage.readFile("memo","utf8"))
    return new Promise(() => {})
})
serve(()=>http.text("ok"))
`)
	db := a.user.Child("repo", "test", "1", "startup")
	if err := a.Preview(t.Context(), "docs", "repo1", dir, true); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Get(t.Context(), "starts"); err == nil {
		t.Fatal("validation ran activation")
	}
	for range 2 {
		if err := a.Preview(t.Context(), "docs", "repo1", dir, false); err != nil {
			t.Fatal(err)
		}
		awaitResource(t, func() bool {
			step, _ := db.Get(t.Context(), "step")
			st := a.scripts.Stats()
			return step == "done" && st.Instances == 0 && st.Pending == 0 && st.InflightBytes == 0
		})
	}
	if n, _ := db.Get(t.Context(), "starts"); n != "1" {
		t.Fatalf("activation count %q", n)
	}
}

func TestGojaEventWaitKeepsOnlyActiveWork(t *testing.T) {
	a := openScriptTestApp(t, 0)
	dir := scriptFixture(t, `
let name = "starting"
page.onActivate(async () => {
    const db=kv.repo("result")
    name = "waiting"
    const first = await event.load("item")
    const second = await event.load("item")
    db.set("done", first + second)
})
serve(() => {
    setInterval(() => {}, 60000)
    return http.text(name)
})
`)
	if err := a.Preview(t.Context(), "docs", "repo1", dir, false); err != nil {
		t.Fatal(err)
	}
	visit(t, a, testRepoURL+"/api", http.StatusOK, "waiting")
	awaitResource(t, func() bool { return a.scripts.Stats().LongTasks == 2 })
	bus := a.events.Child("repo", "test", "1")
	for _, value := range []string{"a", "b"} {
		if err := bus.Publish(t.Context(), "item", value); err != nil {
			t.Fatal(err)
		}
	}
	db := a.user.Child("repo", "test", "1", "result")
	awaitResource(t, func() bool {
		value, _ := db.Get(t.Context(), "done")
		st := a.scripts.Stats()
		return value == "ab" && st.Instances == 0 && st.LongTasks == 0 && st.InflightBytes == 0
	})
}

func TestGojaZeroIdleTime(t *testing.T) {
	a := openScriptTestApp(t, 0)
	dir := scriptFixture(t, `let n=0; serve(()=>http.text(String(++n)))`)
	if err := a.Preview(t.Context(), "docs", "repo1", dir, false); err != nil {
		t.Fatal(err)
	}
	for range 3 {
		visit(t, a, testRepoURL+"/api", http.StatusOK, "1")
	}
}
