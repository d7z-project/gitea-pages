package app

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"path"
	"strconv"
	"strings"
	"sync"
	"time"

	"gopkg.d7z.net/gitea-pages/internal/httpserver"
	"gopkg.d7z.net/middleware/cache"
	"gopkg.d7z.net/middleware/storage"
)

type staticCache struct {
	content      cache.Cache
	maxFileBytes int64
	ttl          time.Duration
	fills        chan struct{}
	mu           sync.Mutex
	loading      map[string]chan struct{}
}

// populate coordinates cache fills only. A busy cache can always serve directly
// from the local file the caller already opened.
func (c *staticCache) populate(ctx context.Context, key string, file io.ReadSeeker) *cache.Content {
	c.mu.Lock()
	if pending := c.loading[key]; pending != nil {
		c.mu.Unlock()
		select {
		case <-pending:
			entry, _ := c.content.Get(ctx, key)
			return entry
		case <-ctx.Done():
			return nil
		}
	}
	// A fill may have completed while this request was opening the file.
	if entry, err := c.content.Get(ctx, key); err == nil {
		c.mu.Unlock()
		return entry
	}
	select {
	case c.fills <- struct{}{}:
	default:
		c.mu.Unlock()
		return nil
	}
	pending := make(chan struct{})
	if c.loading == nil {
		c.loading = make(map[string]chan struct{})
	}
	c.loading[key] = pending
	c.mu.Unlock()
	err := c.content.Put(ctx, key, nil, &cancelReader{context: ctx, from: file}, c.ttl)
	c.mu.Lock()
	delete(c.loading, key)
	close(pending)
	<-c.fills
	c.mu.Unlock()
	if err != nil {
		_, _ = file.Seek(0, io.SeekStart)
		return nil
	}
	entry, _ := c.content.Get(ctx, key)
	if entry == nil {
		_, _ = file.Seek(0, io.SeekStart)
	}
	return entry
}

func (a *App) serveStatic(w http.ResponseWriter, r *http.Request, release *activeRelease, cfg staticConfig, name string) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		httpserver.Error(w, r, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	site := release.version.Site
	mount := staticMount{
		cache: &a.staticFiles, files: release.static[cfg.Root], digest: site.TarGzSHA256,
		cachePrefix: strconv.FormatInt(site.RepoID, 10) + "/" + site.TarGzSHA256 + "/" + cfg.Root + "\x00",
	}
	rel := strings.TrimPrefix(name, "/")
	if rel == "" {
		rel = "."
	}
	if mount.serve(w, r, rel, cfg.Index, strings.HasSuffix(name, "/"), http.StatusOK) {
		return
	}
	if cfg.SPA != "" && path.Ext(name) == "" && strings.Contains(r.Header.Get("Accept"), "text/html") && mount.serve(w, r, cfg.SPA, "", false, http.StatusOK) {
		return
	}
	if cfg.NotFound != "" && mount.serve(w, r, cfg.NotFound, "", false, http.StatusNotFound) {
		return
	}
	httpserver.Error(w, r, "Page not found.", http.StatusNotFound)
}

type staticMount struct {
	cache               *staticCache
	files               storage.Storage
	digest, cachePrefix string
}

func (m staticMount) serve(w http.ResponseWriter, r *http.Request, name, index string, trailingSlash bool, status int) bool {
	if reserved(name) {
		return false
	}
	lookup := name
	if index != "" && trailingSlash {
		lookup = path.Join(name, index)
	}
	if entry, err := m.cache.content.Get(r.Context(), m.cachePrefix+lookup); err == nil {
		defer func() { _ = entry.Close() }()
		m.write(w, r, entry, lookup, status)
		return true
	}

	f, err := m.files.Open(name)
	if err != nil {
		return false
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil {
		return false
	}
	if info.IsDir() && index != "" {
		if !trailingSlash {
			redirectDir(w, r)
			return true
		}
		return m.serve(w, r, lookup, "", false, status)
	}
	if !info.Mode().IsRegular() {
		return false
	}
	var content io.ReadSeeker = f
	if info.Size() <= m.cache.maxFileBytes && r.Method == http.MethodGet && r.Header.Get("Range") == "" {
		if entry := m.cache.populate(r.Context(), m.cachePrefix+name, f); entry != nil {
			defer func() { _ = entry.Close() }()
			content = entry
		}
	}
	m.write(w, r, content, name, status)
	return true
}

func (m staticMount) write(w http.ResponseWriter, r *http.Request, content io.ReadSeeker, name string, status int) {
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	controller := http.NewResponseController(w)
	deadlineSet := make(chan struct{})
	stop := context.AfterFunc(r.Context(), func() {
		// A canceled release must also unblock an ongoing socket write.
		_ = controller.SetWriteDeadline(time.Now())
		close(deadlineSet)
	})
	defer func() {
		if !stop() {
			<-deadlineSet
			_ = controller.SetWriteDeadline(time.Time{})
		}
	}()
	reader := &cancelReader{context: r.Context(), from: content}
	if status == http.StatusNotFound {
		size, err := content.Seek(0, io.SeekEnd)
		if err != nil {
			httpserver.Error(w, r, "static page unavailable", http.StatusInternalServerError)
			return
		}
		if _, err = content.Seek(0, io.SeekStart); err != nil {
			httpserver.Error(w, r, "static page unavailable", http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Content-Length", strconv.FormatInt(size, 10))
		w.WriteHeader(http.StatusNotFound)
		if r.Method != http.MethodHead {
			_, _ = io.Copy(w, reader)
		}
		return
	}
	w.Header().Set("ETag", fmt.Sprintf("%q", m.digest+"/"+url.PathEscape(name)))
	http.ServeContent(&staticFileWriter{ResponseWriter: w, request: r}, r, path.Base(name), time.Time{}, reader)
}

type staticFileWriter struct {
	http.ResponseWriter
	request   *http.Request
	errorSent bool
}

func (w *staticFileWriter) WriteHeader(status int) {
	if status < 400 {
		w.ResponseWriter.WriteHeader(status)
		return
	}
	w.errorSent = true
	httpserver.Error(w.ResponseWriter, w.request, http.StatusText(status), status)
}

func (w *staticFileWriter) Write(p []byte) (int, error) {
	if w.errorSent {
		// ServeContent can write its plain-text error body after WriteHeader.
		return len(p), nil
	}
	return w.ResponseWriter.Write(p)
}

type cancelReader struct {
	context context.Context
	from    io.ReadSeeker
}

func (r *cancelReader) Read(b []byte) (int, error) {
	if err := r.context.Err(); err != nil {
		return 0, err
	}
	return r.from.Read(b)
}
func (r *cancelReader) Seek(o int64, w int) (int64, error) { return r.from.Seek(o, w) }
