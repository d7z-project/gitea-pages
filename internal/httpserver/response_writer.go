package httpserver

import (
	"bufio"
	"net"
	"net/http"
	"sync/atomic"
)

// ScriptResponseWriter applies the dynamic cache default when the final response commits.
type ScriptResponseWriter struct {
	http.ResponseWriter
	written atomic.Bool
}

func (w *ScriptResponseWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func (w *ScriptResponseWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	conn, rw, err := http.NewResponseController(w.ResponseWriter).Hijack()
	if err == nil {
		w.written.Store(true)
	}
	return conn, rw, err
}

func (w *ScriptResponseWriter) Write(b []byte) (int, error) {
	if !w.written.Load() {
		w.WriteHeader(http.StatusOK)
	}
	return w.ResponseWriter.Write(b)
}

func (w *ScriptResponseWriter) WriteHeader(status int) {
	if w.written.Load() {
		return
	}
	if status >= 200 {
		h := w.Header()
		if h.Get("Cache-Control") == "" && h.Get("Expires") == "" {
			h.Set("Cache-Control", "no-store")
		}
	}
	if status >= 200 || status == http.StatusSwitchingProtocols {
		w.written.Store(true)
	}
	w.ResponseWriter.WriteHeader(status)
}

func (w *ScriptResponseWriter) FlushError() error {
	if !w.written.Load() {
		w.WriteHeader(http.StatusOK)
	}
	return http.NewResponseController(w.ResponseWriter).Flush()
}

func (w *ScriptResponseWriter) IsWritten() bool { return w.written.Load() }
