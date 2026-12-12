package app

import (
	"context"
	"io"
	"mime"
	"net/http"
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
	err := c.content.Put(ctx, key, nil, &contextReader{ctx: ctx, ReadSeeker: file}, c.ttl)
	c.mu.Lock()
	delete(c.loading, key)
	close(pending)
	<-c.fills
	c.mu.Unlock()
	if err == nil {
		if entry, err := c.content.Get(ctx, key); err == nil {
			return entry
		}
	}
	_, _ = file.Seek(0, io.SeekStart)
	return nil
}

func (a *App) serveStatic(w http.ResponseWriter, r *http.Request, release *activeRelease, cfg staticConfig, name string) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		httpserver.Error(w, r, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if a.preview {
		cfg.CacheControl = "no-cache"
	}
	mount := staticMount{
		cache: &a.staticFiles, files: release.static[cfg.Root], config: cfg,
		cachePrefix: release.cachePrefix + cfg.Root + "\x00",
	}
	rel := strings.TrimPrefix(name, "/")
	if rel == "" {
		rel = "."
	}
	trailingSlash := strings.HasSuffix(name, "/")
	if trailingSlash {
		rel = path.Join(rel, cfg.Index)
	}
	if mount.serve(w, r, rel, !trailingSlash, http.StatusOK) {
		return
	}
	if cfg.SPA != "" && path.Ext(name) == "" {
		httpserver.AddVaryHeader(w.Header(), "Accept")
		if acceptsHTML(r.Header) && mount.serve(w, r, cfg.SPA, false, http.StatusOK) {
			return
		}
	}
	if cfg.NotFound != "" && mount.serve(w, r, cfg.NotFound, false, http.StatusNotFound) {
		return
	}
	httpserver.Error(w, r, "Page not found.", http.StatusNotFound)
}

// SPA fallback requires an explicit HTML media range so API and asset requests keep their 404.
func acceptsHTML(headers http.Header) bool {
	for _, line := range headers.Values("Accept") {
		for item := range strings.SplitSeq(line, ",") {
			media, params, err := mime.ParseMediaType(item)
			if err != nil || media != "text/html" {
				continue
			}
			raw, ok := params["q"]
			if !ok {
				return true
			}
			if q, err := strconv.ParseFloat(raw, 64); err == nil && q > 0 && q <= 1 {
				return true
			}
		}
	}
	return false
}

type staticMount struct {
	cache       *staticCache
	files       storage.Storage
	config      staticConfig
	cachePrefix string
}

func (m staticMount) serve(w http.ResponseWriter, r *http.Request, name string, redirectDirectory bool, status int) bool {
	key := m.cachePrefix + name
	if entry, err := m.cache.content.Get(r.Context(), key); err == nil {
		defer func() { _ = entry.Close() }()
		m.write(w, r, entry, name, key, status)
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
	if info.IsDir() && redirectDirectory {
		redirectDir(w, r)
		return true
	}
	if !info.Mode().IsRegular() {
		return false
	}
	var content io.ReadSeeker = f
	if info.Size() <= m.cache.maxFileBytes && r.Method == http.MethodGet && r.Header.Get("Range") == "" {
		if entry := m.cache.populate(r.Context(), key, f); entry != nil {
			defer func() { _ = entry.Close() }()
			content = entry
		}
	}
	m.write(w, r, content, name, key, status)
	return true
}

func (m staticMount) write(w http.ResponseWriter, r *http.Request, content io.ReadSeeker, name, key string, status int) {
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
	reader := &contextReader{ctx: r.Context(), ReadSeeker: content}
	if status == http.StatusNotFound {
		w.Header().Set("Cache-Control", "no-store")
		size, err := content.Seek(0, io.SeekEnd)
		if err == nil {
			_, err = content.Seek(0, io.SeekStart)
		}
		if err != nil {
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
	policy := m.config.CacheControl
	if policy == "" {
		ext := strings.ToLower(path.Ext(name))
		if name == m.config.SPA || path.Base(name) == m.config.Index || ext == ".html" || ext == ".htm" {
			policy = "public, no-cache"
		} else {
			policy = "public, max-age=300, must-revalidate"
		}
	}
	w.Header().Set("Cache-Control", policy)
	httpserver.ServeSiteFile(w, r, path.Base(name), key, reader)
}

type contextReader struct {
	io.ReadSeeker
	ctx context.Context
}

func (r *contextReader) Read(b []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.ReadSeeker.Read(b)
}
