package app

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"os"
	"strconv"
	"time"

	"gopkg.d7z.net/gitea-pages/internal/giteasync"
	"gopkg.d7z.net/gitea-pages/internal/script"
)

func (a *App) needsPublicationLocked(site giteasync.Site, target targetVersion) bool {
	record := a.records[site.RepoID]
	if record.Applied != target {
		return true
	}
	if !hasPublishableContent(site) || record.Failure == giteasync.ErrorContentInvalid {
		return false
	}
	current := a.active[site.RepoID]
	if current == nil || current.version.Site.TarGzSHA256 != target.Digest || current.version.Site.PagesUpdatedUnixNano != target.Revision {
		return true
	}
	result := record.Pending
	if result == nil {
		result = record.Reported
	}
	if result != nil && !result.ConfigApplied {
		return true
	}
	expected := a.routes.Load().byRepo[site.RepoID].authorized
	return current.version.Default != expected.standard || current.version.Custom != (target.CustomAllowed && expected.custom)
}

func (a *App) publicationTarget(site giteasync.Site) targetVersion {
	s := a.syncState
	return targetVersion{
		Epoch: s.Epoch, Revision: site.PagesUpdatedUnixNano, RootRevision: s.RootRevision,
		RequireTXT: s.RequireTXT, CustomAllowed: customAllowed(site, s.RequireTXT, time.Now()),
		Digest: site.TarGzSHA256, Limits: s.Limits,
	}
}

func (a *App) restorableLocked(id int64) *activeVersion {
	version := a.records[id].Active
	if version == nil || a.active[id] != nil {
		return nil
	}
	site := a.effectiveSiteLocked(id)
	if !hasPublishableContent(site) {
		return nil
	}
	allowed := *version
	if table := a.routes.Load(); table != nil && table.ready {
		allowed = table.authorized(allowed)
	}
	routes := allowed.matchingRoutes(site, a.syncState.Root)
	if routes.standard && !a.rootRestricted || routes.custom && customAllowed(site, a.syncState.RequireTXT || a.txtRestricted, time.Now()) {
		return version
	}
	return nil
}

func (a *App) restore(ctx context.Context) {
	a.syncMu.Lock()
	defer a.syncMu.Unlock()
	a.mu.RLock()
	if a.started || a.interrupted || a.blocked || a.fault || a.resetPending || a.cfg.Gitea.PagesURL != a.syncState.Root || !a.fresh(time.Now()) {
		a.mu.RUnlock()
		return
	}
	var versions []*activeVersion
	for id := range a.records {
		if previous := a.restorableLocked(id); previous != nil {
			versions = append(versions, previous)
		}
	}
	a.mu.RUnlock()

	releases := make([]*activeRelease, 0, len(versions))
	for _, version := range versions {
		if ctx.Err() != nil {
			break
		}
		release, err := a.loadPublished(ctx, version)
		if err != nil {
			slog.Warn("restore release", "repo_id", version.Site.RepoID, "error", err)
			continue
		}
		releases = append(releases, release)
	}

	a.mu.Lock()
	defer a.mu.Unlock()
	now := time.Now()
	a.started = ctx.Err() == nil && a.fresh(now)
	table := a.routeIndexLocked(now)
	for _, release := range releases {
		if err := a.activateRestoredLocked(release, table); err != nil {
			release.close()
			slog.Warn("activate restored release", "repo_id", release.version.Site.RepoID, "error", err)
		}
	}
	a.storeRoutesLocked(table)
}

func (a *App) loadPublished(ctx context.Context, version *activeVersion) (*activeRelease, error) {
	site := version.Site
	unpin := a.pinContent(site.RepoID, site.TarGzSHA256)
	defer unpin()
	dir := a.release(site.RepoID, site.TarGzSHA256)
	tree, err := a.localRelease(ctx, dir, site.TarGzSHA256, archiveLimits)
	if err != nil {
		return nil, err
	}
	release, err := a.prepareRelease(ctx, site, version.Root, tree)
	if err != nil {
		return nil, err
	}
	release.version = *version
	return release, nil
}

func (a *App) activateRestoredLocked(release *activeRelease, table *routeTable) error {
	id := release.version.Site.RepoID
	current := a.restorableLocked(id)
	if !a.readyLocked() || current == nil || *current != release.version {
		return errObsolete
	}
	release.version = table.authorized(release.version)
	if !release.version.Default && !release.version.Custom {
		return errObsolete
	}

	a.active[id] = release
	return nil
}

func (a *App) restorePrevious(ctx context.Context, previous *activeVersion, target targetVersion) error {
	release, err := a.loadPublished(ctx, previous)
	if err != nil {
		return err
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	current, eligible := a.publicationSiteLocked(previous.Site.RepoID)
	if !eligible || a.publicationTarget(current) != target {
		release.close()
		return errObsolete
	}
	a.refreshRoutesLocked(time.Now())
	if err := a.activateRestoredLocked(release, a.routes.Load()); err != nil {
		release.close()
		return err
	}
	a.rebuildLocked()
	return nil
}

func (a *App) publish(ctx context.Context, id int64) error {
	scope, err := a.locks.Lock(ctx, strconv.FormatInt(id, 10))
	if err != nil {
		return err
	}
	defer func() { _ = scope.Unlock() }()
	a.mu.RLock()
	site, ok := a.publicationSiteLocked(id)
	if !ok {
		a.mu.RUnlock()
		return nil
	}
	root := a.syncState.Root
	target := a.publicationTarget(site)
	previous := a.restorableLocked(id)
	publish := a.needsPublicationLocked(site, target)
	a.mu.RUnlock()
	if previous != nil && (!publish || previous.Site.TarGzSHA256 != target.Digest) {
		if err := a.restorePrevious(ctx, previous, target); err != nil {
			if !publish || errors.Is(err, errObsolete) {
				return err
			}
			slog.Warn("restore previously published version", "repo_id", id, "error", err)
		}
	}
	if !publish {
		return nil
	}
	if !hasPublishableContent(site) {
		return a.applyPublication(ctx, site, target, nil, nil, "")
	}
	dir, _, unpin, err := a.install(ctx, id, site.TarGzSHA256, target.Limits, func(file io.Writer) (string, error) {
		return site.TarGzSHA256, a.client.DownloadContent(ctx, id, site.TarGzSHA256, target.Limits.MaxTarGzBytes, file)
	})
	if err != nil {
		if giteasync.IsCode(err, giteasync.APIErrorPagesStateChanged) || giteasync.IsCode(err, giteasync.APIErrorContentNotFound) {
			a.trigger()
		}
		if giteasync.IsCode(err, giteasync.APIErrorPagesStateChanged) {
			return err
		}
		if giteasync.IsCode(err, giteasync.APIErrorInvalidToken) {
			return a.apiError(ctx, err)
		}
		code := giteasync.ErrorContentDownloadFailed
		var pe *os.PathError
		if errors.Is(err, errInvalid) || errors.Is(err, giteasync.ErrInvalidContent) {
			code = giteasync.ErrorContentInvalid
		} else if errors.As(err, &pe) || errors.Is(err, errReleaseStorageLimit) {
			code = giteasync.ErrorContentInstallFailed
		}
		return a.applyPublication(ctx, site, target, nil, err, code)
	}
	defer unpin()
	// A domain-only change keeps the same service identity, background
	// work and open connections on the addresses that remain authorized.
	a.mu.RLock()
	existing := a.active[id]
	if existing != nil {
		prior := existing.version.Site
		if prior.OwnerName != site.OwnerName || prior.RepoName != site.RepoName || prior.TarGzSHA256 != site.TarGzSHA256 {
			existing = nil
		}
	}
	a.mu.RUnlock()
	if existing != nil {
		return a.applyPublication(ctx, site, target, existing, nil, "")
	}
	v, err := a.prepareRelease(ctx, site, root, dir)
	if err != nil {
		if errors.Is(err, script.ErrBusy) || errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
			return err
		}
		code := giteasync.ErrorRouteApplyFailed
		if errors.Is(err, errInvalid) {
			code = giteasync.ErrorContentInvalid
		}
		return a.applyPublication(ctx, site, target, nil, err, code)
	}
	if err = a.applyPublication(ctx, site, target, v, nil, ""); err != nil {
		v.close()
	}
	return err
}

func (a *App) applyPublication(ctx context.Context, site giteasync.Site, target targetVersion, v *activeRelease, cause error, code giteasync.ErrorCode) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	id := site.RepoID
	current, eligible := a.publicationSiteLocked(id)
	if !eligible || a.publicationTarget(current) != target {
		return errObsolete
	}
	if v != nil {
		a.refreshRoutesLocked(time.Now())
		if v.ctx.Err() != nil {
			return errObsolete
		}
	}
	r := a.records[id]
	r.ID = id
	r.Applied = target
	r.Sequence++
	r.Updated = time.Now()
	old := a.active[id]

	if cause != nil {
		if old == nil {
			r.Active = nil
		}
		slog.Warn("site publication failed", "repo_id", id, "version", site.TarGzSHA256, "code", code, "error", cause)
	} else if v == nil {
		r.Active = nil
	} else {
		standard, domain := siteRoutes(site, a.syncState.Root, target.CustomAllowed)
		version := a.routes.Load().authorized(activeVersion{Site: site, Root: a.syncState.Root, Default: standard.host != "", Custom: domain.host != ""})
		switch {
		case standard.host == "" || target.CustomAllowed && domain.host == "":
			code = giteasync.ErrorEntryProbeFailed
		case site.CustomDomain != nil && !target.CustomAllowed:
			code = giteasync.ErrorTXTInvalid
		case !version.Default || target.CustomAllowed && !version.Custom:
			code = giteasync.ErrorRouteApplyFailed
		}
		r.Active = &version
	}
	r.Failure = code
	r.Pending = &giteasync.DeploymentResult{
		RepoID: id, AppliedPagesUpdatedUnixNano: target.Revision, AppliedRootUpdatedUnixNano: target.RootRevision,
		AppliedRequireGiteaTXTRecord: target.RequireTXT, ConfigApplied: cause == nil, ErrorCode: code,
	}
	if r.Active != nil {
		r.Pending.ActualTarGzSHA256 = r.Active.Site.TarGzSHA256
		r.Pending.DefaultPublished = v != nil && r.Active.Default
		r.Pending.CustomPublished = v != nil && r.Active.Custom
	}
	if r.Reported != nil && *r.Reported == *r.Pending {
		r.Pending = nil
	} else {
		r.Reported = nil
	}
	if err := a.saveLocked(ctx, r); err != nil {
		return err
	}
	if cause == nil {
		if old != nil && old != v {
			a.retireLocked(old, v == nil)
		}
		if v != nil {
			v.version = *r.Active
			a.active[id] = v
		} else {
			delete(a.active, id)
		}
		a.rebuildLocked()
	}
	if r.Pending != nil && a.client != nil {
		a.enqueue(resultsTopic, id)
	}
	if cause != nil && code != giteasync.ErrorContentInvalid {
		return cause
	}
	return nil
}

func (a *App) canReportLocked(record record) bool {
	result := record.Pending
	if result == nil {
		return false
	}
	if !result.DefaultPublished && !result.CustomPublished {
		return true
	}
	active := a.active[record.ID]
	if active == nil || active.version.Site.TarGzSHA256 != result.ActualTarGzSHA256 {
		return false
	}
	published := a.routes.Load().byRepo[record.ID].published
	return (!result.DefaultPublished || published.standard) && (!result.CustomPublished || published.custom)
}

func (a *App) reportPublication(ctx context.Context, id int64) error {
	a.mu.RLock()
	r := a.records[id]
	site, present := a.publicationSiteLocked(id)
	reportable := a.canReportLocked(r)
	revision := a.publicationTarget(site)
	a.mu.RUnlock()
	if r.Pending == nil || !present || r.Applied != revision {
		return nil
	}
	if !reportable {
		a.enqueue(publishTopic, id)
		return errObsolete
	}

	err := a.client.ReportResult(ctx, *r.Pending)
	if err != nil && !giteasync.IsCode(err, giteasync.APIErrorStateChanged) && !giteasync.IsCode(err, giteasync.APIErrorInvalidResult) {
		return a.apiError(ctx, err)
	}
	if err != nil {
		defer a.trigger()
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	now := a.records[id]
	current, eligible := a.publicationSiteLocked(id)
	if !eligible || a.publicationTarget(current) != revision || now.Sequence != r.Sequence || now.Pending == nil {
		return nil
	}
	if err != nil {
		slog.Warn("deployment result rejected", "repo_id", id, "error", err)
		now.Reported = nil
		if giteasync.IsCode(err, giteasync.APIErrorStateChanged) {
			now.Applied = targetVersion{}
		}
	} else {
		now.Reported = now.Pending
		now.ReportedAt = time.Now()
	}
	now.Pending = nil
	return a.saveLocked(ctx, now)
}
