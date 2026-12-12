package httpserver

import (
	"bytes"
	"context"
	_ "embed"
	"html/template"
	"log/slog"
	"net/http"
	"os"
	"strconv"
)

//go:embed error.html
var defaultErrorHTML string

var defaultErrorPage = template.Must(template.New("error.html").Parse(defaultErrorHTML))

type errorPageKey struct{}

// LoadErrorPage parses the optional custom template before the server starts.
func LoadErrorPage(path string) (*template.Template, error) {
	if path == "" {
		return nil, nil
	}
	body, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	return template.New("error.html").Parse(string(body))
}

// WithErrorPage makes the custom error template available to handlers.
func WithErrorPage(r *http.Request, page *template.Template) *http.Request {
	if page == nil {
		return r
	}
	return r.WithContext(context.WithValue(r.Context(), errorPageKey{}, page))
}

// Error sends a Pages-generated HTTP error without exposing internal error details.
func Error(w http.ResponseWriter, r *http.Request, message string, status int) {
	header := w.Header()
	setErrorHeaders(header)
	data := struct {
		Status                          int
		Title, Message, Path, RequestID string
	}{
		Status: status, Title: http.StatusText(status), Message: message,
		Path: r.URL.Path, RequestID: header.Get("X-Request-ID"),
	}
	var body bytes.Buffer
	if page, _ := r.Context().Value(errorPageKey{}).(*template.Template); page != nil {
		if err := page.Execute(&body, data); err != nil {
			slog.Error("error page template failed", "status", status, "request_id", data.RequestID, "error", err)
			body.Reset()
		}
	}
	if body.Len() == 0 {
		if err := defaultErrorPage.Execute(&body, data); err != nil {
			http.Error(w, data.Title, status)
			return
		}
	}

	header.Set("Content-Type", "text/html; charset=utf-8")
	header.Set("Content-Length", strconv.Itoa(body.Len()))
	w.WriteHeader(status)
	if r.Method != http.MethodHead {
		_, _ = w.Write(body.Bytes())
	}
}

func setErrorHeaders(header http.Header) {
	header.Del("ETag")
	header.Del("Last-Modified")
	header.Del("Expires")
	header.Del("Content-Encoding")
	header.Set("Cache-Control", "no-store")
	header.Set("X-Content-Type-Options", "nosniff")
}
