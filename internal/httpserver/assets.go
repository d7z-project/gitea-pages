package httpserver

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// ServeAsset serves a relative path from the deployment's public directory.
func ServeAsset(w http.ResponseWriter, r *http.Request, root *os.Root, rel, policy string) {
	h := w.Header()
	h.Set("Cache-Control", "no-store")
	if root == nil || rel == "" || strings.HasSuffix(rel, "/") {
		http.NotFound(w, r)
		return
	}
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		h.Set("Allow", "GET, HEAD")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	local, err := filepath.Localize(rel)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	// Avoid opening directories and special files such as named pipes.
	info, err := root.Stat(local)
	if err != nil || !info.Mode().IsRegular() {
		http.NotFound(w, r)
		return
	}
	file, err := root.Open(local)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			http.NotFound(w, r)
		} else {
			http.Error(w, "asset unavailable", http.StatusInternalServerError)
		}
		return
	}
	defer func() { _ = file.Close() }()
	// Derive validators from the open handle, even during an atomic replacement.
	info, err = file.Stat()
	if err != nil || !info.Mode().IsRegular() {
		http.Error(w, "asset unavailable", http.StatusInternalServerError)
		return
	}
	h.Set("Cache-Control", policy)
	h.Set("ETag", fmt.Sprintf(`W/"%x-%x"`, info.ModTime().UnixNano(), info.Size()))
	h.Set("X-Content-Type-Options", "nosniff")
	http.ServeContent(&staticFileWriter{ResponseWriter: w}, r, info.Name(), info.ModTime(), file)
}

// ServeSiteFile uses an immutable artifact cache key as the strong validator.
func ServeSiteFile(w http.ResponseWriter, r *http.Request, name, cacheKey string, content io.ReadSeeker) {
	w.Header().Set("ETag", fmt.Sprintf(`"%x"`, sha256.Sum256([]byte(cacheKey))))
	http.ServeContent(&staticFileWriter{ResponseWriter: w, request: r}, r, name, time.Time{}, content)
}

type staticFileWriter struct {
	http.ResponseWriter
	request   *http.Request
	errorSent bool
}

func (w *staticFileWriter) WriteHeader(status int) {
	if status >= 400 {
		if w.request != nil {
			w.errorSent = true
			Error(w.ResponseWriter, w.request, http.StatusText(status), status)
			return
		}
		setErrorHeaders(w.Header())
	}
	w.ResponseWriter.WriteHeader(status)
}

func (w *staticFileWriter) Write(p []byte) (int, error) {
	if w.errorSent {
		// ServeContent writes a plain-text error body after WriteHeader.
		return len(p), nil
	}
	return w.ResponseWriter.Write(p)
}
