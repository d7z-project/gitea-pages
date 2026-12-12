package app

import (
	"bufio"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"strings"
	"time"

	"gopkg.d7z.net/gitea-pages/internal/giteasync"
)

const diagnosticTTL = 10 * time.Minute

// Management serves readiness, publication status and optional preview diagnostics.
func (a *App) Management() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /live", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) })
	mux.HandleFunc("GET /ready", func(w http.ResponseWriter, _ *http.Request) {
		a.mu.RLock()
		defer a.mu.RUnlock()
		if !a.readyLocked() {
			http.Error(w, "not ready", http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("GET /status", func(w http.ResponseWriter, _ *http.Request) {
		type siteStatus struct {
			Desired, Actual          string
			Failure                  giteasync.ErrorCode
			Default, Custom, Pending bool
		}
		a.mu.RLock()
		ready := a.readyLocked()
		checked, cursor := a.syncState.Checked, a.syncState.Cursor
		sites := make(map[int64]siteStatus, len(a.sites))
		pending := 0
		oldest := time.Duration(0)
		for id, site := range a.sites {
			r := a.records[id]
			_, eligible := a.publicationSiteLocked(id)
			s := siteStatus{
				Desired: site.TarGzSHA256, Failure: r.Failure,
				Pending: eligible && r.Pending != nil && r.Applied == a.publicationTarget(site) && a.canReportLocked(r),
			}
			if s.Pending {
				pending++
				oldest = max(oldest, time.Since(r.Updated))
			}
			if release := a.active[id]; ready && release != nil {
				version := release.version
				if !a.preview {
					version = a.routes.Load().authorized(version)
				}
				s.Default, s.Custom = version.Default, version.Custom
				if s.Default || s.Custom {
					s.Actual = version.Site.TarGzSHA256
				}
			}
			sites[id] = s
		}
		draining := len(a.retired)
		a.mu.RUnlock()
		a.scripts.mu.Lock()
		running := len(a.scripts.instances)
		a.scripts.mu.Unlock()
		a.releases.mu.Lock()
		releaseBytes := a.releases.bytes
		a.releases.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"ready":                     ready,
			"cursor":                    cursor,
			"last_sync":                 checked,
			"pending_results":           pending,
			"oldest_pending_seconds":    oldest.Seconds(),
			"draining_releases":         draining,
			"sites":                     sites,
			"active_vms":                running,
			"release_storage_bytes":     releaseBytes,
			"max_release_storage_bytes": a.cfg.Data.MaxReleaseStorageBytes,
		})
	})

	if a.debug == nil {
		return mux
	}
	mux.HandleFunc("GET /debug/{id}", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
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
	})
	return mux
}

type observedWriter struct {
	http.ResponseWriter
	status    int
	bytes     int
	sample    []byte
	committed bool
}

func (w *observedWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }
func (w *observedWriter) WriteHeader(status int) {
	if w.committed {
		return
	}
	if status >= 200 || status == http.StatusSwitchingProtocols {
		w.status = status
		w.committed = true
	}
	w.ResponseWriter.WriteHeader(status)
}

func (w *observedWriter) Write(b []byte) (int, error) {
	if !w.committed {
		w.WriteHeader(http.StatusOK)
	}
	n, err := w.ResponseWriter.Write(b)
	w.bytes += n
	ct := w.Header().Get("Content-Type")
	if w.sample != nil && strings.HasPrefix(ct, "text/plain") && n > 0 {
		w.sample = append(w.sample, b[:min(n, cap(w.sample)-len(w.sample))]...)
	}
	return n, err
}

func (w *observedWriter) FlushError() error {
	if !w.committed {
		w.WriteHeader(http.StatusOK)
	}
	return http.NewResponseController(w.ResponseWriter).Flush()
}

func (w *observedWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	conn, rw, err := http.NewResponseController(w.ResponseWriter).Hijack()
	if err == nil {
		w.committed = true
		w.status = http.StatusSwitchingProtocols
	}
	return conn, rw, err
}
