package app

import (
	"context"
	"strings"
	"time"

	"gopkg.d7z.net/gitea-pages/internal/giteasync"
)

const pagesPrefix = "/@gitea-pages"

type routeKey struct{ host, mount string }

type routeTable struct {
	byRepo         map[int64]repoRoutes
	entries        map[routeKey]routeEntry
	refreshAt      time.Time
	previewMount   string
	previewRelease *activeRelease
	ready          bool
}

// An address can be authorized before a matching release is ready.
type repoRoutes struct{ authorized, published routeAccess }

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

// Routes are sorted by descending path length when the release is prepared.
func (p *sitePlan) matchRoute(name string) (route, string) {
	for _, rule := range p.Routes {
		if rule.Path == "/" {
			return rule, name
		}
		if boundary(name, rule.Path) {
			return rule, strings.TrimPrefix(name, rule.Path)
		}
	}
	return route{}, ""
}

func siteRoutes(site giteasync.Site, root string, custom bool) (standard, domain routeKey) {
	// validateRoot canonicalizes the sync root to scheme://host.
	_, rootHost, _ := strings.Cut(root, "://")
	if host, mount, ok := giteasync.DefaultSiteRoute(site, rootHost); ok && mount != pagesPrefix && !reserved(mount) {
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
	next.byRepo = make(map[int64]repoRoutes, len(a.sites))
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

// A release may keep serving an unchanged address during an update.
func (v activeVersion) matchingRoutes(site giteasync.Site, root string) routeAccess {
	if v.Site.OwnerName != site.OwnerName {
		return routeAccess{}
	}
	return routeAccess{
		standard: v.Default && v.Root == root && v.Site.RepoName == site.RepoName,
		custom:   v.Custom && sameDomain(v.Site, site),
	}
}

func (a *App) storeRoutesLocked(next *routeTable) {
	old := a.routes.Load()
	for key, entry := range next.entries {
		if entry.repo == 0 {
			continue
		}
		if old != nil {
			if previous := old.entries[key]; previous.repo == entry.repo && previous.customDomainID == entry.customDomainID {
				entry.ctx, entry.cancel = previous.ctx, previous.cancel
			}
		}
		if entry.ctx == nil {
			entry.ctx, entry.cancel = context.WithCancel(a.ctx)
		}
		release := a.active[entry.repo]
		var available routeAccess
		if release != nil {
			available = release.version.matchingRoutes(a.effectiveSiteLocked(entry.repo), a.syncState.Root)
		}
		routes := next.byRepo[entry.repo]
		published := available.standard
		if entry.customDomainID == 0 {
			routes.authorized.standard = true
			routes.published.standard = published
		} else {
			published = available.custom
			routes.authorized.custom = true
			routes.published.custom = published
		}
		if published {
			entry.release = release
		}
		next.byRepo[entry.repo] = routes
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
	if !next.ready {
		return
	}
	for id, v := range a.active {
		routes := next.byRepo[id].published
		if routes.standard || routes.custom {
			v.publishServices()
		} else if v.published {
			a.withdrawLocked(id)
		}
	}
}

func (a *App) refreshRoutesLocked(now time.Time) {
	current := a.routes.Load()
	if current == nil || current.ready != a.readyLocked() || !current.refreshAt.IsZero() && !now.Before(current.refreshAt) {
		a.storeRoutesLocked(a.routeIndexLocked(now))
	}
}
