package goja

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"gopkg.d7z.net/gitea-pages/internal/script"
)

func TestTimerCapacityTracksLiveTimers(t *testing.T) {
	s := startTestService(t, script.Host{}, `
serve(async () => {
    const noop = () => {};
    for (let i = 0; i < 1050; i++) {
        await new Promise(resolve => setImmediate(resolve));
    }
    const timers = [];
    for (let i = 0; i < 1024; i++) {
        timers.push(setTimeout(noop, 60000));
    }
    let full = false;
    try {
        setImmediate(noop);
    } catch (error) {
        full = error.code === "LIMIT_EXCEEDED";
    }
    if (!full) throw new Error("expected limit on live timers");

    clearTimeout(timers.pop());
    for (let i = 0; i < 1050; i++) {
        clearTimeout(setTimeout(noop, 60000));
        clearInterval(setInterval(noop, 60000));
        clearImmediate(setImmediate(noop));
    }
    await new Promise(resolve => setTimeout(resolve, 0));
    return http.text("ok");
});
`)
	w := httptest.NewRecorder()
	r := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/", nil)
	s.ServeHTTP(w, r)
	if w.Code != http.StatusOK || w.Body.String() != "ok" {
		t.Fatalf("timer request returned %d %q", w.Code, w.Body.String())
	}
}
