package app

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"path"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"gopkg.d7z.net/gitea-pages/internal/giteasync"
	"gopkg.d7z.net/gitea-pages/internal/httpserver"
)

type routeKey struct{ host, mount string }

type routeTable struct {
	// byRepo includes unserved routes so maintenance can detect resolved conflicts.
	byRepo         map[int64]routeAccess
	entries        map[routeKey]routeEntry
	refreshAt      time.Time
	previewMount   string
	previewRelease *activeRelease
	ready          bool
}

type routeAccess struct{ standard, custom bool }

type routeEntry struct {
	repo           int64
	customDomainID int64
	release        *activeRelease
	ctx            context.Context
	cancel         context.CancelFunc
}

func (table *routeTable) match(host, requestPath string) (routeEntry, string, bool) {
	if table.previewRelease != nil {
		return routeEntry{release: table.previewRelease}, table.previewMount, boundary(requestPath, table.previewMount)
	}
	// Repository paths occupy the first segment. Owner sites and custom
	// domains occupy the root, so a request needs at most two lookups.
	end := len(requestPath)
	if i := strings.IndexByte(requestPath[1:], '/'); i >= 0 {
		end = i + 1
	}
	if end > 1 {
		mount := requestPath[:end]
		if entry, ok := table.entries[routeKey{host, mount}]; ok {
			return entry, mount, true
		}
	}
	entry, ok := table.entries[routeKey{host, ""}]
	return entry, "", ok
}

func siteRoutes(site giteasync.Site, root string, custom bool) (standard, domain routeKey) {
	// validateRoot canonicalizes the sync root to scheme://host.
	_, rootHost, _ := strings.Cut(root, "://")
	if host, mount, ok := giteasync.DefaultSiteRoute(site, rootHost); ok && !reserved(mount) {
		standard = routeKey{host, mount}
	}
	if custom && site.CustomDomain != nil {
		domain.host = normalizeHost(site.CustomDomain.Host)
	}
	return standard, domain
}

func (table *routeTable) authorized(version activeVersion) activeVersion {
	site := version.Site
	standard, domain := siteRoutes(site, version.Root, version.Custom)
	entry := table.entries[standard]
	version.Default = version.Default && entry.repo == site.RepoID && entry.customDomainID == 0
	entry = table.entries[domain]
	version.Custom = domain.host != "" && entry.repo == site.RepoID && entry.customDomainID == site.CustomDomain.ID
	return version
}

func (table *routeTable) add(key routeKey, entry routeEntry) {
	if previous, ok := table.entries[key]; ok {
		if previous.repo != entry.repo {
			table.entries[key] = routeEntry{}
		}
		return
	}
	table.entries[key] = entry
}

func (a *App) rebuildLocked() {
	a.storeRoutesLocked(a.routeIndexLocked(time.Now()))
}

func (a *App) routeIndexLocked(now time.Time) *routeTable {
	next := &routeTable{ready: a.readyLocked()}
	if !next.ready {
		return next
	}
	next.byRepo = make(map[int64]routeAccess, len(a.sites))
	next.entries = make(map[routeKey]routeEntry, len(a.sites))
	requireTXT := a.syncState.RequireTXT || a.txtRestricted
	for id := range a.sites {
		site := a.effectiveSiteLocked(id)
		if !hasPublishableContent(site) {
			continue
		}
		allowed, change := domainAccess(site, requireTXT, now)
		if !change.IsZero() && (next.refreshAt.IsZero() || change.Before(next.refreshAt)) {
			next.refreshAt = change
		}
		standard, domain := siteRoutes(site, a.syncState.Root, allowed)
		if !a.rootRestricted && standard.host != "" {
			next.add(standard, routeEntry{repo: id})
		}
		if domain.host != "" {
			next.add(domain, routeEntry{repo: id, customDomainID: site.CustomDomain.ID})
		}
	}
	return next
}

func (a *App) storeRoutesLocked(next *routeTable) {
	old := a.routes.Load()
	for key, entry := range next.entries {
		if entry.repo == 0 {
			continue
		}
		access := next.byRepo[entry.repo]
		if entry.customDomainID == 0 {
			access.standard = true
		} else {
			access.custom = true
		}
		next.byRepo[entry.repo] = access
		if old != nil {
			if previous := old.entries[key]; previous.repo == entry.repo && previous.customDomainID == entry.customDomainID {
				entry.ctx, entry.cancel = previous.ctx, previous.cancel
			}
		}
		if entry.ctx == nil {
			entry.ctx, entry.cancel = context.WithCancel(a.ctx)
		}
		site := a.effectiveSiteLocked(entry.repo)
		if release := a.active[entry.repo]; release != nil && release.version.Site.OwnerName == site.OwnerName {
			version := release.version
			if entry.customDomainID != 0 && version.Custom && sameDomain(version.Site, site) ||
				entry.customDomainID == 0 && version.Default && version.Root == a.syncState.Root && version.Site.RepoName == site.RepoName {
				entry.release = release
			}
		}
		next.entries[key] = entry
	}
	a.routes.Store(next)
	if old != nil {
		for key, entry := range old.entries {
			if entry.cancel != nil && next.entries[key].ctx != entry.ctx {
				entry.cancel()
			}
		}
	}
}

func (a *App) refreshRoutesLocked(now time.Time) {
	current := a.routes.Load()
	if current == nil || current.ready != a.readyLocked() || !current.refreshAt.IsZero() && !now.Before(current.refreshAt) {
		a.storeRoutesLocked(a.routeIndexLocked(now))
	}
}

func validatePath(r *http.Request) (string, error) {
	raw := r.URL.EscapedPath()
	low := strings.ToLower(raw)
	if raw == "" || raw[0] != '/' || strings.Contains(low, "%2f") || strings.Contains(low, "%5c") {
		return "", errors.New("invalid request path")
	}
	value, err := url.PathUnescape(raw)
	if err != nil || strings.ContainsAny(value, "\\\x00") || strings.Contains(value, "//") {
		return "", errors.New("invalid request path")
	}
	for piece := range strings.SplitSeq(value, "/") {
		if piece == "." || piece == ".." {
			return "", errors.New("invalid request path")
		}
	}
	return value, nil
}

func requestHostname(authority string) string {
	if strings.HasPrefix(authority, "[") {
		return ""
	}
	host := authority
	if h, p, err := net.SplitHostPort(host); err == nil {
		if port, err := strconv.ParseUint(p, 10, 16); err != nil || port == 0 {
			return ""
		}
		host = h
	}
	return normalizeHost(host)
}

func (a *App) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	r = httpserver.WithErrorPage(r, a.errorPage)
	id := uuid.NewString()
	w.Header().Set("X-Request-ID", id)
	info := httpserver.ResolveRequestInfo(r, a.proxies)
	host := ""
	if !a.preview {
		host = requestHostname(info.Host)
	}
	name, err := validatePath(r)
	if err != nil || !a.preview && host == "" {
		httpserver.Error(w, r, "invalid host or path", http.StatusBadRequest)
		return
	}
	if reserved(name) {
		httpserver.Error(w, r, "Page not found.", http.StatusNotFound)
		return
	}
	if a.debug != nil {
		started := time.Now()
		observed := &observedWriter{ResponseWriter: w, sample: make([]byte, 0, 4096)}
		defer func() {
			payload := fmt.Sprintf("%s %s\nstatus=%d duration=%s bytes=%d\n%s", r.Method, name, observed.status, time.Since(started), observed.bytes, observed.sample)
			if err := a.debug.Put(a.ctx, id, nil, strings.NewReader(payload), diagnosticTTL); err != nil {
				slog.Debug("debug sample unavailable", "request_id", id)
			}
		}()
		w = observed
	}
	for {
		routes := a.routes.Load()
		if routes == nil || !routes.ready {
			httpserver.Error(w, r, "site synchronization unavailable", http.StatusServiceUnavailable)
			return
		}
		e, prefix, ok := routes.match(host, name)
		if !ok || e.release == nil && e.repo == 0 {
			httpserver.Error(w, r, "Page not found.", http.StatusNotFound)
			return
		}
		if e.release == nil {
			httpserver.Error(w, r, "site unavailable", http.StatusServiceUnavailable)
			return
		}
		if !e.release.retain() {
			continue
		}
		defer e.release.refs.Done()
		ctx, cancel := context.WithCancel(r.Context())
		defer cancel()
		if e.ctx != nil {
			stopEntry := context.AfterFunc(e.ctx, cancel)
			defer stopEntry()
		}
		stopRelease := context.AfterFunc(e.release.ctx, cancel)
		defer stopRelease()
		if e.ctx != nil && e.ctx.Err() != nil || e.release.ctx.Err() != nil {
			cancel()
			httpserver.Error(w, r, "site unavailable", http.StatusServiceUnavailable)
			return
		}
		r = r.Clone(httpserver.ContextWithRequestInfo(ctx, info))
		r.Header.Set("X-Request-ID", id)
		r.Host = info.Host
		if prefix != "" && name == prefix {
			redirectDir(w, r)
			return
		}
		a.serveSite(w, r, e.release, prefix, strings.TrimPrefix(name, prefix))
		return
	}
}

func (a *App) serveSite(w http.ResponseWriter, r *http.Request, v *activeRelease, base, name string) {
	if name == "" {
		name = "/"
	}
	var sw http.ResponseWriter
	var allowed bool
	if a.preview {
		sw, allowed = httpserver.ApplyPreviewSecurity(w, r)
	} else {
		sw, allowed = httpserver.ApplySecurity(w, r, v.plan.Security)
	}
	if !allowed {
		return
	}
	for _, route := range v.plan.Routes {
		if route.Path != "/" && !boundary(name, route.Path) {
			continue
		}
		target := name
		mount := base
		if route.Path != "/" {
			target = strings.TrimPrefix(name, route.Path)
			mount += route.Path
		}
		if route.Static != nil {
			a.serveStatic(sw, r, v, *route.Static, target)
			return
		}
		if target == "" {
			target = "/"
		}
		svc := v.services[route.Service]
		if svc == nil {
			httpserver.Error(sw, r, "script service unavailable", http.StatusServiceUnavailable)
			return
		}
		if r.ContentLength > a.cfg.Server.MaxRequestBodyBytes {
			httpserver.Error(sw, r, "request too large", http.StatusRequestEntityTooLarge)
			return
		}
		// Replace client-supplied values with route metadata owned by this handler.
		r.Header.Set("X-Pages-Route", target)
		r.Header.Set("X-Pages-Mount", mount)
		if r.Body == nil {
			r.Body = http.NoBody
		}
		r.Body = http.MaxBytesReader(sw, r.Body, a.cfg.Server.MaxRequestBodyBytes)
		startup, cancel := context.WithTimeout(r.Context(), scriptStartTimeout)
		inst, err := svc.acquire(startup)
		cancel()
		if err != nil {
			if r.Context().Err() == nil {
				sw.Header().Set("Retry-After", "1")
				httpserver.Error(sw, r, "script service unavailable", http.StatusServiceUnavailable)
			}
			return
		}
		defer svc.release(inst)
		if r.Context().Err() == nil {
			inst.engine.ServeHTTP(sw, r)
		}
		return
	}
	httpserver.Error(sw, r, "Page not found.", http.StatusNotFound)
}

func redirectDir(w http.ResponseWriter, r *http.Request) {
	relative := "./" + path.Base(r.URL.EscapedPath()) + "/"
	if r.URL.RawQuery != "" {
		relative += "?" + r.URL.RawQuery
	}
	w.Header().Set("Location", relative)
	w.WriteHeader(http.StatusPermanentRedirect)
}
