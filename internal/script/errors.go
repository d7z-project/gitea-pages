package script

import (
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"log/slog"
	"net"
	"net/http"
	"runtime/debug"
	"sync"
	"time"

	"gopkg.d7z.net/gitea-pages/internal/httpserver"
	"gopkg.d7z.net/middleware/kv"
	"gopkg.d7z.net/middleware/storage"
)

var (
	ErrLimit     = errors.New("script data limit exceeded")
	ErrBusy      = errors.New("script capacity exhausted")
	ErrTaskLimit = errors.New("async task limit exceeded")
	ErrOverflow  = errors.New("event backlog overflow")
	ErrInvalid   = errors.New("invalid argument")
	ErrStopped   = errors.New("runtime is closing")
	ErrTimeout   = errors.New("script execution timeout")
	ErrUpstream  = errors.New("upstream request failed")
)

func Code(err error) string {
	var large *http.MaxBytesError
	var timeout net.Error
	var syntax *json.SyntaxError
	switch {
	case errors.As(err, &large), errors.Is(err, ErrLimit):
		return "LIMIT_EXCEEDED"
	case errors.Is(err, ErrBusy), errors.Is(err, ErrTaskLimit):
		return "BUSY"
	case errors.Is(err, ErrOverflow):
		return "EVENT_OVERFLOW"
	case errors.Is(err, context.Canceled), errors.Is(err, ErrStopped):
		return "CANCELED"
	case errors.Is(err, ErrTimeout), errors.Is(err, context.DeadlineExceeded), errors.As(err, &timeout) && timeout.Timeout():
		return "TIMEOUT"
	case errors.Is(err, ErrInvalid), errors.Is(err, fs.ErrInvalid), errors.Is(err, kv.ErrInvalidKey),
		errors.Is(err, kv.ErrInvalidTTL), errors.Is(err, storage.ErrInvalidPath), errors.As(err, &syntax):
		return "INVALID_ARGUMENT"
	default:
		return "BACKEND_ERROR"
	}
}

func WriteError(w http.ResponseWriter, r *http.Request, err error) {
	if r.Context().Err() != nil {
		return
	}
	status := http.StatusInternalServerError
	var large *http.MaxBytesError
	code := Code(err)
	switch {
	case errors.As(err, &large):
		status = http.StatusRequestEntityTooLarge
	case code == "BUSY", errors.Is(err, ErrStopped):
		w.Header().Set("Retry-After", "1")
		status = http.StatusServiceUnavailable
	case code == "TIMEOUT":
		status = http.StatusGatewayTimeout
	case errors.Is(err, ErrUpstream):
		status = http.StatusBadGateway
	}
	httpserver.Error(w, r, http.StatusText(status), status)
}

// Only fixed diagnostic categories are used as keys. Per-request detail
// remains available through the optional diagnostic sink.
var warnings sync.Map

func Warn(category string, fields ...any) {
	now := time.Now().Unix()
	if last, ok := warnings.Swap(category, now); !ok || last != now {
		slog.Warn(category, fields...)
	}
}

// RunOperation confines backend panics to the operation and keeps internal
// diagnostics out of the script's error.
func RunOperation[T any](work func() (T, error)) (result T, err error) {
	defer func() {
		if fault := recover(); fault != nil {
			Warn("script host operation panicked", "stack", string(debug.Stack()))
			err = errors.New("host operation failed")
		}
	}()
	return work()
}
