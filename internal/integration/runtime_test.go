package integration_test

import (
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"gopkg.d7z.net/gitea-pages/internal/app"
	"gopkg.d7z.net/gitea-pages/internal/script"
)

func scriptStats(t *testing.T, pages *app.App) script.Stats {
	t.Helper()
	var status struct{ Scripts script.Stats }
	response := serveRequest(pages.Management(), http.MethodGet, "/status")
	if err := json.Unmarshal(response.Body.Bytes(), &status); err != nil {
		t.Fatal(err)
	}
	return status.Scripts
}

type binaryEngine struct{ started chan struct{} }

func (binaryEngine) Validate(_ context.Context, h script.Host, entry string) (script.Plan, error) {
	if h.Fetch.Enabled || h.Proxy != nil || h.Event != nil {
		return script.Plan{}, errors.New("validation has outbound access")
	}
	if _, err := h.Storage.Create("test"); !errors.Is(err, fs.ErrPermission) {
		return script.Plan{}, errors.New("validation has write access")
	}
	b := h.Resources.Buffer()
	defer b.Release()
	data, err := b.ReadFile(h.Files, entry)
	if err != nil {
		return script.Plan{}, err
	}
	if string(data) != "\x00\xff" {
		return script.Plan{}, errors.New("invalid binary entry")
	}
	return script.Plan{}, nil
}

func (e binaryEngine) Start(_ context.Context, h script.Host, _ string) (script.Instance, error) {
	return &binaryInstance{host: h, started: e.started}, nil
}

type binaryInstance struct {
	host    script.Host
	started chan struct{}
}

func (*binaryInstance) Activate() {}
func (*binaryInstance) Drain()    {}
func (*binaryInstance) Close()    {}
func (*binaryInstance) Wait()     {}
func (vm *binaryInstance) Serve(w *script.Writer, r *http.Request) {
	if r.URL.Query().Has("fail") {
		script.WriteError(w, r, script.ErrUpstream)
		vm.host.OnFailure()
		return
	}
	b := vm.host.Resources.Buffer()
	defer b.Release()
	if err := b.Grow(1024); err != nil {
		script.WriteError(w, r, err)
		return
	}
	close(vm.started)
	<-r.Context().Done()
}

func TestEnginesShareCapacityAndIsolateFailures(t *testing.T) {
	dir := writeSiteFixture(t, map[string]string{
		".pages.yaml": `version: 1
services:
  js: {runtime: goja, entry: app/main.js}
  test: {runtime: binary, entry: app/test.bin}
routes:
  - {path: /js, service: js}
  - {path: /binary, service: test}
  - {path: /, static: {root: public}}
`,
		"public/index.html": "static", "app/test.bin": "\x00\xff",
		"app/main.js": `serve(()=>http.text(page.service.runtime+":"+page.limits.maxBufferBytes))`,
	})
	cfg := app.Config{
		Data: app.DataConfig{Directory: t.TempDir()}, Gitea: app.GiteaConfig{DataNamespace: "test"},
		Scripts: app.ScriptConfig{MaxInstances: 2, Limits: script.Limits{MaxBufferBytes: 1024, MaxInflightBytesPerInstance: 1024, MaxInflightBytes: 1024}},
	}
	started := make(chan struct{})
	pages, err := app.Open(cfg, app.Options{Preview: true, EphemeralScriptData: true, Engines: map[string]script.Engine{"binary": binaryEngine{started}}})
	if err != nil {
		t.Fatal(err)
	}
	defer pages.Close()
	publish := func() error { return pages.Preview(t.Context(), "owner", ".pages", dir, false) }
	if err := publish(); err != nil {
		t.Fatal(err)
	}
	if w := serveRequest(pages, "GET", "/js"); w.Code != 200 || w.Body.String() != "goja:1024" {
		t.Fatalf("JS: %d %q", w.Code, w.Body.String())
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	done := make(chan struct{})
	go func() {
		defer close(done)
		pages.ServeHTTP(httptest.NewRecorder(), httptest.NewRequestWithContext(ctx, "GET", "/binary", nil))
	}()
	select {
	case <-started:
	case <-ctx.Done():
		t.Fatal("binary did not start")
	}
	if st := scriptStats(t, pages); st.Engines["goja"] != 1 || st.Engines["binary"] != 1 || st.InflightBytes != 1024 {
		t.Fatalf("mixed runtimes: %+v", st)
	}
	if w := serveRequest(pages, "GET", "/js"); w.Code != 503 || w.Header().Get("Retry-After") == "" {
		t.Fatalf("global limit: %d", w.Code)
	}
	if err := os.WriteFile(filepath.Join(dir, "public/index.html"), []byte("new"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := publish(); !errors.Is(err, script.ErrBusy) {
		t.Fatalf("validation under pressure: %v", err)
	}
	if w := serveRequest(pages, "GET", "/"); w.Code != 200 || w.Body.String() != "static" {
		t.Fatalf("static site: %d %q", w.Code, w.Body.String())
	}
	cancel()
	<-done
	if w := serveRequest(pages, "GET", "/binary?fail"); w.Code != 502 {
		t.Fatalf("upstream failure: %d", w.Code)
	}
	if w := serveRequest(pages, "GET", "/js"); w.Code != 200 || w.Body.String() != "goja:1024" {
		t.Fatalf("unrelated script: %d", w.Code)
	}
	if st := scriptStats(t, pages); st.InflightBytes != 0 || st.Rejected < 2 {
		t.Fatalf("after recovery: %+v", st)
	}
	if err := publish(); err != nil {
		t.Fatal(err)
	}
	if w := serveRequest(pages, "GET", "/"); w.Body.String() != "new" {
		t.Fatal("retry did not publish")
	}
}

func TestFullBroadcastDuringReplacement(t *testing.T) {
	const connections = 4
	cfg := app.Config{
		Data: app.DataConfig{Directory: t.TempDir()}, Gitea: app.GiteaConfig{DataNamespace: "test"},
		Server:  app.ServerConfig{DrainTimeout: 150 * time.Millisecond},
		Scripts: app.ScriptConfig{MaxInstances: 2, IdleTimeout: new(time.Duration), Limits: script.Limits{MaxRequestsPerInstance: 1, MaxStreamsPerInstance: connections}},
	}
	pages, err := app.Open(cfg, app.Options{Preview: true, EphemeralScriptData: true})
	if err != nil {
		t.Fatal(err)
	}
	defer pages.Close()
	dir := writeSiteFixture(t, map[string]string{
		".pages.yaml": mixedConfig, "public/index.html": "static",
		"app/main.js": `
serve(async req => {
    if (req.routePath === "/publish") {
        await event.put("topic", "message")
        return http.text("ok")
    }
    const {socket,response} = upgradeWebSocket(req)
    socket.onopen = async () => {
        while (socket.readyState === socket.OPEN) {
            const next = event.load("topic")
            await socket.send(await next)
        }
    }
    return response
})
`,
	})
	if err := pages.Preview(t.Context(), "owner", ".pages", dir, false); err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(pages)
	defer server.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
	defer cancel()
	deadline, _ := ctx.Deadline()
	url := "ws" + strings.TrimPrefix(server.URL, "http") + "/api/ws"
	var clients []*websocket.Conn
	for range connections {
		conn, _, err := websocket.DefaultDialer.DialContext(ctx, url, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		_ = conn.SetReadDeadline(deadline)
		clients = append(clients, conn)
	}
	waitFor := func(test func(script.Stats) bool) {
		t.Helper()
		for {
			st := scriptStats(t, pages)
			if test(st) {
				return
			}
			select {
			case <-ctx.Done():
				t.Fatalf("runtime stats: %+v", st)
			case <-time.After(5 * time.Millisecond):
			}
		}
	}
	waitFor(func(st script.Stats) bool {
		return st.LongTasks == 4*connections && st.Streams == connections && st.Requests == 0
	})
	conn, res, err := websocket.DefaultDialer.DialContext(ctx, url, nil)
	if err == nil {
		conn.Close()
		t.Fatal("stream limit not enforced")
	}
	if res == nil || res.StatusCode != http.StatusServiceUnavailable || res.Header.Get("Retry-After") == "" {
		t.Fatalf("upgrade: %v %v", err, res)
	}
	res.Body.Close()
	if w := serveRequest(pages, "GET", "/api/publish"); w.Code != 200 {
		t.Fatalf("publish at capacity: %d", w.Code)
	}
	for _, conn := range clients {
		if _, data, err := conn.ReadMessage(); err != nil || string(data) != "message" {
			t.Fatalf("broadcast: %q %v", data, err)
		}
	}
	next := writeSiteFixture(t, map[string]string{".pages.yaml": mixedConfig, "public/index.html": "static", "app/main.js": `serve(()=>http.text("next"))`})
	var race sync.WaitGroup
	race.Go(func() {
		for range 12 {
			w := serveRequest(pages, "GET", "/api/publish")
			if w.Code != 200 && w.Code != 503 {
				t.Errorf("concurrent publish: %d", w.Code)
			}
		}
	})
	race.Go(func() {
		for i := 0; i < len(clients); i += 2 {
			_ = clients[i].Close()
		}
	})
	if err := pages.Preview(ctx, "owner", ".pages", next, false); err != nil {
		t.Fatal(err)
	}
	race.Wait()
	if w := serveRequest(pages, "GET", "/"); w.Code != 200 || w.Body.String() != "static" {
		t.Fatal("static unavailable")
	}
	if w := serveRequest(pages, "GET", "/api"); w.Code != 200 || w.Body.String() != "next" {
		t.Fatalf("replacement: %d", w.Code)
	}
	for i := 1; i < len(clients); i += 2 {
		for {
			_, _, err := clients[i].ReadMessage()
			if err == nil {
				continue
			}
			if !websocket.IsCloseError(err, websocket.CloseServiceRestart) {
				t.Errorf("drain: %v", err)
			}
			break
		}
	}
	waitFor(func(st script.Stats) bool {
		return st.Instances == 0 && st.InflightBytes == 0 && st.LongTasks == 0 && st.ShortTasks == 0 && st.Streams == 0 && st.Requests == 0
	})
}
