package app

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"time"
)

const diagnosticTTL = 10 * time.Minute

func (a *App) saveDiagnostic(w *observedWriter, r *http.Request, id string, started time.Time) {
	payload := fmt.Sprintf("%s %s\nstatus=%d duration=%s bytes=%d\n%s", r.Method, r.URL.Path, w.status, time.Since(started), w.bytes, w.sample)
	if err := a.debug.Put(a.ctx, id, nil, strings.NewReader(payload), diagnosticTTL); err != nil {
		slog.Debug("debug sample unavailable", "request_id", id)
	}
}

func (a *App) saveScriptTrace(ctx context.Context, id, trace string) {
	if id != "" && trace != "" {
		_ = a.debug.Child("script").Put(ctx, id, nil, strings.NewReader(trace), diagnosticTTL)
	}
}

func (a *App) serveDiagnostic(w http.ResponseWriter, r *http.Request) {
	v, err := a.debug.Get(r.Context(), r.PathValue("id"))
	if err != nil {
		http.NotFound(w, r)
		return
	}
	defer func() { _ = v.Close() }()
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	_, _ = io.Copy(w, v)
	if logs, err := a.debug.Child("script").Get(r.Context(), r.PathValue("id")); err == nil {
		defer func() { _ = logs.Close() }()
		_, _ = io.WriteString(w, "\nScript:\n")
		_, _ = io.Copy(w, logs)
	}
}

type observedWriter struct {
	http.ResponseWriter
	status int
	bytes  int
	sample []byte
}

func (w *observedWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }
func (w *observedWriter) WriteHeader(status int) {
	if w.status != 0 {
		return
	}
	if status >= 200 || status == http.StatusSwitchingProtocols {
		w.status = status
	}
	w.ResponseWriter.WriteHeader(status)
}

func (w *observedWriter) Write(b []byte) (int, error) {
	if w.status == 0 {
		w.WriteHeader(http.StatusOK)
	}
	n, err := w.ResponseWriter.Write(b)
	w.bytes += n
	ct := w.Header().Get("Content-Type")
	if n > 0 && strings.HasPrefix(ct, "text/plain") {
		w.sample = append(w.sample, b[:min(n, cap(w.sample)-len(w.sample))]...)
	}
	return n, err
}

func (w *observedWriter) FlushError() error {
	if w.status == 0 {
		w.WriteHeader(http.StatusOK)
	}
	return http.NewResponseController(w.ResponseWriter).Flush()
}

func (w *observedWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	conn, rw, err := http.NewResponseController(w.ResponseWriter).Hijack()
	if err == nil {
		w.status = http.StatusSwitchingProtocols
	}
	return conn, rw, err
}
