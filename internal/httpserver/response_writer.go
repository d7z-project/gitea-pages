package httpserver

import (
	"bufio"
	"net"
	"net/http"
	"sync/atomic"
)

// WrittenResponseWriter tracks whether the script response can still be replaced.
type WrittenResponseWriter struct {
	http.ResponseWriter
	written atomic.Bool
}

func (w *WrittenResponseWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func (w *WrittenResponseWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	conn, rw, err := http.NewResponseController(w.ResponseWriter).Hijack()
	if err == nil {
		w.written.Store(true)
	}
	return conn, rw, err
}

func (w *WrittenResponseWriter) Write(b []byte) (int, error) {
	w.written.Store(true)
	return w.ResponseWriter.Write(b)
}

func (w *WrittenResponseWriter) WriteHeader(status int) {
	if status >= 200 || status == http.StatusSwitchingProtocols {
		w.written.Store(true)
	}
	w.ResponseWriter.WriteHeader(status)
}

func (w *WrittenResponseWriter) FlushError() error {
	err := http.NewResponseController(w.ResponseWriter).Flush()
	if err == nil {
		w.written.Store(true)
	}
	return err
}

func (w *WrittenResponseWriter) IsWritten() bool { return w.written.Load() }
