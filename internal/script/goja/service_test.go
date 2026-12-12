package goja

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"gopkg.d7z.net/gitea-pages/internal/script"
)

type testService struct{ *instance }

func (s testService) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.host.Resources.ServeHTTP(s.instance, w, r)
}

func startTestService(t *testing.T, host script.Host, source string) testService {
	t.Helper()
	if host.Resources == nil {
		var limits script.Limits
		if err := limits.Prepare(); err != nil {
			t.Fatal(err)
		}
		host.Resources = script.NewPool(nil, limits, 1, 0).Resources()
	}
	if host.Background == nil {
		host.Background = t.Context()
	}
	host.Runtime = "goja"
	s, err := startInstance(t.Context(), host, "service.js", source)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		s.Close()
		s.Wait()
	})
	s.Activate()
	return testService{s}
}

func TestScriptErrorsStayInRequest(t *testing.T) {
	s := startTestService(t, script.Host{}, `
serve(request => {
    switch (new URL(request.url).pathname) {
    case "/large": return request.text().then(http.text)
    case "/ordinary": throw new Error("http: request body too large")
    case "/reject": return Promise.reject({toString() { throw new Error("invalid") }})
    case "/throw": throw Object.create(null)
    case "/promise": {
        const p = Promise.resolve(http.text("unreachable"))
        return Object.defineProperty(p, "then", {get() { throw new Error("invalid") }})
    }
    case "/recover": {
        const cycle = {}
        cycle.self = cycle
        for (const fn of [
            () => request.clone(),
            () => request.headers.forEach(null),
            () => storage.readFileSync("test", 42),
            () => storage.readdirSync(".", false),
            () => fs.openReadable("test", false),
            () => http.stream({status: 700}),
            () => Response.redirect("/", 200),
            () => Response.json(cycle)
        ]) {
            try { fn(); return http.error(500) }
            catch (e) { if (!(e instanceof TypeError) || e.code !== "INVALID_ARGUMENT") throw e }
        }
        break
    }
    case "/headers": request.headers.forEach(() => { throw new Error("invalid header") }); break
    case "/form": return request.formData().then(form => {
        form.forEach(() => { throw new Error("invalid field") })
        return http.text("unexpected")
    })
    }
    return http.text("ok")
})`)
	for _, tc := range []struct {
		path   string
		status int
	}{
		{"/large", 413},
		{"/ordinary", 500},
		{"/reject", 500},
		{"/throw", 500},
		{"/promise", 500},
		{"/headers", 500},
		{"/form", 500},
		{"/recover", 200},
		{"/", 200},
	} {
		w := httptest.NewRecorder()
		ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
		r := httptest.NewRequestWithContext(ctx, http.MethodPost, "http://example.test"+tc.path, strings.NewReader("a=b"))
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		if tc.path == "/large" {
			r.Body = http.MaxBytesReader(w, r.Body, 2)
		}
		s.ServeHTTP(w, r)
		cancel()
		if w.Code != tc.status {
			t.Errorf("%s returned %d, want %d", tc.path, w.Code, tc.status)
		}
	}
}

func TestAsyncTaskAdmission(t *testing.T) {
	subscriber := testEventSubscriber{opened: make(chan *testEventSubscription, 1)}
	s := startTestService(t, script.Host{Event: subscriber}, `
serve(async request => {
    switch (new URL(request.url).pathname) {
    case "/ws": return upgradeWebSocket(request).response
    case "/event": return http.text(await event.load("test"))
    }
    const first = new Response("a").text()
    try {
        await request.text()
        throw new Error("second read admitted")
    } catch (e) {
        if (!(e instanceof Error) || e.code !== "BUSY" || request.bodyUsed) throw e
    }
    return http.text(await first + await request.text())
})`)
	// Leave room for one task, including its result queued on the VM.
	held := s.host.Resources.Limits.Tasks() - 1
	if err := s.host.Resources.StartTasks(held, false); err != nil {
		t.Fatal(err)
	}
	defer s.host.Resources.FinishTasks(held, false)
	server := httptest.NewServer(s)
	defer server.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	conn, response, err := websocket.DefaultDialer.DialContext(ctx, "ws"+strings.TrimPrefix(server.URL, "http")+"/ws", nil)
	if conn != nil {
		_ = conn.Close()
	}
	if err == nil || response == nil || response.StatusCode != http.StatusServiceUnavailable || response.Header.Get("Retry-After") == "" {
		t.Fatalf("upgrade at capacity: %v %v", response, err)
	}
	response.Body.Close()
	w := httptest.NewRecorder()
	s.ServeHTTP(w, httptest.NewRequestWithContext(ctx, http.MethodGet, "http://example.test/event", nil))
	if w.Code != 503 || w.Header().Get("Retry-After") == "" || len(subscriber.opened) != 0 {
		t.Fatalf("load at capacity: %d %v subscriptions %d", w.Code, w.Header(), len(subscriber.opened))
	}
	w = httptest.NewRecorder()
	s.ServeHTTP(w, httptest.NewRequestWithContext(ctx, http.MethodPost, "http://example.test/", strings.NewReader("b")))
	if w.Code != 200 || w.Body.String() != "ab" {
		t.Fatalf("sequential reads after rejection: %d %q", w.Code, w.Body.String())
	}
}

func TestCallbackFailuresAreReported(t *testing.T) {
	trace := make(chan string, 1)
	s := startTestService(t, script.Host{Diagnostic: func(_ context.Context, _, text string) { trace <- text }}, `
serve(() => {
    const {socket, response} = upgradeWebSocket()
    let open = false
    socket.onopen = () => {
        open = true
        try { socket.close(1006) } catch (e) { if (e instanceof TypeError) throw new Error("reserved code") }
    }
    socket.addEventListener("message", async () => { await Promise.resolve(); throw new Error("listener failed") })
    socket.onmessage = () => {
        setImmediate(async () => { throw new Error("timer failed") })
        setImmediate(() => socket.send(open ? "ok" : "not open"))
    }
    socket.onclose = () => console.log("closed", socket.readyState)
    return response
})`)
	server := httptest.NewServer(s)
	defer server.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	conn, _, err := websocket.DefaultDialer.DialContext(ctx, "ws"+strings.TrimPrefix(server.URL, "http"), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	deadline, _ := ctx.Deadline()
	if err := conn.SetReadDeadline(deadline); err != nil {
		t.Fatal(err)
	}
	if err := conn.WriteMessage(websocket.TextMessage, []byte("first")); err != nil {
		t.Fatal(err)
	}
	if _, data, err := conn.ReadMessage(); err != nil || string(data) != "ok" {
		t.Fatalf("message: %s %v", data, err)
	}
	_ = conn.Close()
	select {
	case text := <-trace:
		for _, want := range []string{"reserved code", "listener failed", "timer failed", "closed 3"} {
			if !strings.Contains(text, want) {
				t.Errorf("missing %q in %q", want, text)
			}
		}
	case <-ctx.Done():
		t.Fatal("connection did not close")
	}
}
