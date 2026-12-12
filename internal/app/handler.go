package app

import (
	"cmp"
	"context"
	"net"
	"net/http"
	"net/url"
	"path"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"gopkg.d7z.net/gitea-pages/internal/httpserver"
)

// net/url has already decoded Path. Encoded separators can only be distinguished in RawPath.
func validRequestPath(u *url.URL) bool {
	if !strings.HasPrefix(u.Path, "/") || strings.ContainsAny(u.Path, "\\\x00") || strings.Contains(u.Path, "//") ||
		strings.Contains(u.RawPath, "%2f") || strings.Contains(u.RawPath, "%2F") {
		return false
	}
	for segment := range strings.SplitSeq(u.Path, "/") {
		if segment == "." || segment == ".." {
			return false
		}
	}
	return true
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
	info := httpserver.ResolveRequestInfo(r, a.proxies)
	info.RequestID = uuid.NewString()
	w.Header().Set("X-Request-ID", info.RequestID)
	host := ""
	if !a.preview {
		host = requestHostname(info.Host)
	}
	name := r.URL.Path
	valid := validRequestPath(r.URL) && (a.preview || host != "")
	if boundary(name, pagesPrefix) {
		// The error template can itself reference these files, even before sync.
		w.Header().Set("Cache-Control", "no-store")
		if !valid {
			http.Error(w, "invalid host or path", http.StatusBadRequest)
			return
		}
		rel, ok := strings.CutPrefix(name, pagesPrefix+"/assets/")
		if !ok || reserved(rel) {
			http.NotFound(w, r)
			return
		}
		httpserver.ServeAsset(w, r, a.assets, rel, a.cfg.Server.Assets.CacheControl)
		return
	}
	r = httpserver.WithErrorPage(r, a.errorPage)
	if !valid {
		httpserver.Error(w, r, "invalid host or path", http.StatusBadRequest)
		return
	}
	if reserved(name) {
		httpserver.Error(w, r, "Page not found.", http.StatusNotFound)
		return
	}
	if a.debug != nil {
		observed := &observedWriter{ResponseWriter: w, sample: make([]byte, 0, 4096)}
		defer a.saveDiagnostic(observed, r, info.RequestID, time.Now())
		w = observed
	}
	for {
		routes := a.routes.Load()
		if routes == nil || !routes.ready {
			httpserver.Error(w, r, "site synchronization unavailable", http.StatusServiceUnavailable)
			return
		}
		entry, prefix, ok := routes.match(host, name)
		if !ok || entry.release == nil && entry.repo == 0 {
			httpserver.Error(w, r, "Page not found.", http.StatusNotFound)
			return
		}
		if entry.release == nil {
			httpserver.Error(w, r, "site unavailable", http.StatusServiceUnavailable)
			return
		}
		if entry.release.retain() {
			defer entry.release.refs.Done()
			a.serveRoute(w, r, entry, prefix, info)
			return
		}
	}
}

func (a *App) serveRoute(w http.ResponseWriter, r *http.Request, entry routeEntry, prefix string, info httpserver.RequestInfo) {
	v := entry.release
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	if entry.ctx != nil {
		stopEntry := context.AfterFunc(entry.ctx, cancel)
		defer stopEntry()
	}
	stopRelease := context.AfterFunc(v.ctx, cancel)
	defer stopRelease()
	if entry.ctx != nil && entry.ctx.Err() != nil || v.ctx.Err() != nil {
		httpserver.Error(w, r, "site unavailable", http.StatusServiceUnavailable)
		return
	}
	if prefix != "" && r.URL.Path == prefix {
		redirectDir(w, r)
		return
	}
	rule, target := v.plan.matchRoute(strings.TrimPrefix(r.URL.Path, prefix))
	headers := r.Header.Clone()
	if rule.Service != "" {
		headers.Set("X-Request-ID", info.RequestID)
		headers.Del("X-Pages-Mount")
		headers.Del("X-Pages-Route")
		info.SitePath = prefix + "/"
		info.MountPath = prefix + strings.TrimSuffix(rule.Path, "/")
		info.RoutePath = cmp.Or(target, "/")
		switch {
		case a.preview:
			info.DomainType = "preview"
		case entry.customDomainID != 0:
			info.DomainType = "custom"
		default:
			info.DomainType = "default"
		}
	}
	r = r.WithContext(httpserver.ContextWithRequestInfo(ctx, info))
	r.Header = headers
	r.Host = info.Host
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
	if rule.Path == "" {
		httpserver.Error(sw, r, "Page not found.", http.StatusNotFound)
		return
	}
	if rule.Static != nil {
		a.serveStatic(sw, r, v, *rule.Static, target)
		return
	}
	svc := v.services[rule.Service]
	if svc == nil {
		httpserver.Error(sw, r, "script service unavailable", http.StatusServiceUnavailable)
		return
	}
	svc.ServeHTTP(sw, r)
}

func redirectDir(w http.ResponseWriter, r *http.Request) {
	relative := "./" + path.Base(r.URL.EscapedPath()) + "/"
	if r.URL.RawQuery != "" {
		relative += "?" + r.URL.RawQuery
	}
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Location", relative)
	w.WriteHeader(http.StatusPermanentRedirect)
}
