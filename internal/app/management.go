package app

import (
	"encoding/json"
	"net/http"
	"time"
)

// Management serves readiness, publication status and optional preview diagnostics.
func (a *App) Management() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /live", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) })
	mux.HandleFunc("GET /ready", func(w http.ResponseWriter, _ *http.Request) {
		a.mu.RLock()
		ready := a.readyLocked()
		a.mu.RUnlock()
		if !ready {
			http.Error(w, "not ready", http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("GET /status", func(w http.ResponseWriter, _ *http.Request) {
		a.mu.RLock()
		ready := a.readyLocked()
		checked, cursor := a.syncState.Checked, a.syncState.Cursor
		sites := make(map[int64]siteStatus, len(a.sites))
		pending := 0
		oldest := time.Duration(0)
		for id := range a.sites {
			s := a.siteStatusLocked(id)
			if s.Pending {
				pending++
				oldest = max(oldest, time.Since(a.records[id].Updated))
			}
			sites[id] = s
		}
		draining := len(a.retired)
		a.mu.RUnlock()
		scripts := a.scripts.Stats()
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
			"scripts":                   scripts,
			"release_storage_bytes":     releaseBytes,
			"max_release_storage_bytes": a.cfg.Data.MaxReleaseStorageBytes,
		})
	})

	if a.debug != nil {
		mux.HandleFunc("GET /debug/{id}", a.serveDiagnostic)
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		mux.ServeHTTP(w, r)
	})
}
