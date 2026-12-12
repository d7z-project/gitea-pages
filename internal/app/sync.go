package app

import (
	"context"
	"errors"
	"log/slog"
	"maps"
	"net"
	"time"

	"github.com/google/uuid"
	"gopkg.d7z.net/gitea-pages/internal/artifact"
	"gopkg.d7z.net/gitea-pages/internal/giteasync"
	"gopkg.d7z.net/middleware/kv"
)

func hasPublishableContent(s giteasync.Site) bool {
	return s.Enabled && !s.Deleted && s.TarGzSHA256 != ""
}

func customAllowed(site giteasync.Site, require bool, now time.Time) bool {
	allowed, _ := domainAccess(site, require, now)
	return allowed
}

func domainAccess(site giteasync.Site, require bool, now time.Time) (bool, time.Time) {
	domain := site.CustomDomain
	if domain == nil || !require {
		return domain != nil, time.Time{}
	}
	if domain.TXTLastSuccessUnixNano <= 0 {
		return false, time.Time{}
	}
	last := time.Unix(0, domain.TXTLastSuccessUnixNano)
	if now.Before(last) {
		return false, last
	}
	if domain.TXTResult == giteasync.DomainTXTValid {
		return true, time.Time{}
	}
	expires := last.Add(24 * time.Hour)
	if now.Before(expires) {
		return true, expires
	}
	return false, time.Time{}
}

func (a *App) syncSites(ctx context.Context, force bool) error {
	a.syncMu.Lock()
	defer a.syncMu.Unlock()
	a.mu.Lock()
	old := a.syncState
	blocked, registered, resetPending := a.blocked, a.registered, a.resetPending
	if resetPending && a.fault {
		if err := a.markCursorResetLocked(); err != nil {
			a.mu.Unlock()
			return err
		}
	}
	a.mu.Unlock()
	root := a.cfg.Gitea.PagesURL
	if !registered || blocked {
		rr, err := a.client.RegisterInstance(ctx, root)
		if err != nil {
			return a.apiError(ctx, err)
		}
		if rr.RootURL != root || rr.RootUpdatedUnixNano <= 0 {
			return errors.New("invalid registration response")
		}
		a.mu.Lock()
		a.registered = true
		a.mu.Unlock()
	}
	full := force || blocked || resetPending || old.Generation == "" || old.Root != root || old.Full.Before(time.Now().Add(-24*time.Hour))
	reconciled := old.Full
	sites := make(map[int64]giteasync.Site)
	since := old.Cursor
	if full {
		since = 0
	}
	head, err := a.listSites(ctx, full, since, sites)
	rootChanged := err == nil && !full && (head.RootURL != old.Root || head.RootUpdatedUnixNano != old.RootRevision)
	if rootChanged || errors.Is(err, errObsolete) || giteasync.IsCode(err, giteasync.APIErrorCursorAhead) {
		clear(sites)
		full = true
		head, err = a.listSites(ctx, true, 0, sites)
	}
	if err != nil {
		return a.apiError(ctx, err)
	}
	if full {
		reconciled = time.Now()
		increment, err := a.listSites(ctx, false, head.Until, sites)
		if err != nil {
			return a.apiError(ctx, err)
		}
		if !sameSyncSettings(increment, head) {
			return errObsolete
		}
		head = increment
	}
	if head.RootURL != root {
		a.mu.Lock()
		a.registered = false
		a.mu.Unlock()
		return errors.New("remote root differs from local registration")
	}
	next := snapshot{
		Generation: old.Generation, Full: reconciled, Epoch: old.Epoch,
		Root: head.RootURL, RootRevision: head.RootUpdatedUnixNano, Cursor: head.Until,
		RequireTXT: head.RequireGiteaTXTRecord, Limits: intersectLimits(head.ArchiveLimits, archiveLimits), Checked: time.Now(),
	}
	if err := a.commitSync(ctx, next, sites, full); err != nil {
		return err
	}
	a.maintain()
	return nil
}

func (a *App) commitSync(ctx context.Context, next snapshot, sites map[int64]giteasync.Site, full bool) error {
	a.mu.RLock()
	resetPending := a.resetPending
	previousSites := a.sites
	a.mu.RUnlock()
	if next.Epoch == "" || resetPending {
		next.Epoch = uuid.NewString()
	}
	// Reuse the desired generation whenever the site inventory is unchanged.
	committed := false
	if full || len(sites) > 0 {
		if !full {
			merged := maps.Clone(previousSites)
			maps.Copy(merged, sites)
			sites = merged
		}
		oldGeneration := next.Generation
		next.Generation = uuid.NewString()
		generation := a.state.Child("desired", next.Generation)
		defer func() {
			obsolete := next.Generation
			if committed {
				obsolete = oldGeneration
			}
			if obsolete != "" {
				if err := a.state.Child("desired", obsolete).DeleteAll(a.ctx); err != nil {
					slog.Warn("remove obsolete site inventory", "generation", obsolete, "error", err)
				}
			}
		}()
		if err := stageSites(ctx, generation, sites); err != nil {
			return err
		}
	} else {
		sites = previousSites
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if !a.registered || a.ctx.Err() != nil {
		return errObsolete
	}
	if resetPending {
		// Invalidate old revisions and results before the new cursor can be restored.
		for id, r := range a.records {
			if err := a.saveLocked(ctx, record{ID: id, Sequence: r.Sequence + 1}); err != nil {
				return err
			}
		}
	}
	if err := a.storeSnapshot(ctx, next); err != nil {
		return err
	}
	committed = true
	changed := next.Generation != a.syncState.Generation || next.RequireTXT != a.syncState.RequireTXT || a.rootRestricted || a.txtRestricted != next.RequireTXT
	defer func() {
		if changed {
			a.rebuildLocked()
		} else {
			a.refreshRoutesLocked(time.Now())
		}
	}()
	a.syncState = next
	a.sites = sites
	a.resetPending = false
	a.started = true
	a.interrupted = false
	a.fault = false
	a.rootRestricted = false
	a.txtRestricted = next.RequireTXT
	if a.blocked {
		if _, err := a.state.Delete(ctx, "denied"); err != nil {
			return err
		}
		a.blocked = false
	}
	for id, r := range a.records {
		if _, ok := sites[id]; ok {
			continue
		}
		a.withdrawLocked(id)
		if r.Active == nil && r.Pending == nil && r.Reported == nil && r.Revoked == nil {
			continue
		}
		r = record{ID: id, Sequence: r.Sequence + 1}
		if err := a.saveLocked(ctx, r); err != nil {
			return err
		}
	}
	for id, site := range sites {
		r := a.records[id]
		if r.Revoked != nil && site.PagesUpdatedUnixNano >= r.Revoked.PagesUpdatedUnixNano {
			r.Revoked = nil
			if err := a.saveLocked(ctx, r); err != nil {
				return err
			}
		}
		if !hasPublishableContent(site) {
			a.withdrawLocked(id)
		}
	}
	return nil
}

func sameSyncSettings(first, second giteasync.SitesResponse) bool {
	return first.RootURL == second.RootURL && first.RootUpdatedUnixNano == second.RootUpdatedUnixNano &&
		first.RequireGiteaTXTRecord == second.RequireGiteaTXTRecord && first.ArchiveLimits == second.ArchiveLimits
}

func (a *App) listSites(ctx context.Context, full bool, since int64, into map[int64]giteasync.Site) (giteasync.SitesResponse, error) {
	var head giteasync.SitesResponse
	var at, repo, until int64
	for page := 0; ; page++ {
		res, err := a.client.ListSites(ctx, full, since, until, at, repo)
		if err != nil {
			if giteasync.IsCode(err, giteasync.APIErrorCursorAhead) {
				a.mu.Lock()
				markErr := a.markCursorResetLocked()
				a.mu.Unlock()
				if markErr != nil {
					return head, markErr
				}
			}
			return head, err
		}
		if _, err := validateRoot(res.RootURL); err != nil {
			return head, err
		}
		if res.RootUpdatedUnixNano <= 0 || res.Until < since || res.ArchiveLimits.Validate() != nil {
			return head, errors.New("invalid sync snapshot")
		}
		if page == 0 {
			head = res
			until = res.Until
			if err = a.observeSyncHead(res, full); err != nil {
				return head, err
			}
		} else if res.Until != until || !sameSyncSettings(res, head) {
			return head, errObsolete
		}
		for _, s := range res.Sites {
			revision := s.PagesUpdatedUnixNano
			if s.RepoID <= 0 || revision <= 0 || revision > until || !full && revision <= since || revision < at || revision == at && s.RepoID <= repo {
				return head, errors.New("invalid sync record order")
			}
			if !s.Deleted && (!identity(s.OwnerName) || !identity(s.RepoName)) || s.TarGzSHA256 != "" && !artifact.ValidDigest(s.TarGzSHA256) {
				return head, errors.New("invalid sync record")
			}
			if d := s.CustomDomain; d != nil && (d.ID <= 0 || normalizeHost(d.Host) == "" || net.ParseIP(d.Host) != nil) {
				return head, errors.New("invalid custom domain")
			}
			into[s.RepoID] = s
			if err := a.applyEarlyRevocation(s); err != nil {
				return head, err
			}
			at, repo = revision, s.RepoID
		}
		if res.NextCursor == nil {
			return head, nil
		}
		if len(res.Sites) == 0 || res.NextCursor.PagesUpdatedUnixNano != at || res.NextCursor.RepoID != repo || until == 0 {
			return head, errors.New("sync cursor did not advance")
		}
	}
}

func (a *App) observeSyncHead(res giteasync.SitesResponse, full bool) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	if full && res.Until < a.syncState.Cursor {
		return a.markCursorResetLocked()
	}
	rootRestricted := a.rootRestricted || a.syncState.Root != "" && (res.RootURL != a.syncState.Root || res.RootUpdatedUnixNano != a.syncState.RootRevision)
	txtRestricted := a.txtRestricted || res.RequireGiteaTXTRecord
	if rootRestricted != a.rootRestricted || txtRestricted != a.txtRestricted {
		a.rootRestricted = rootRestricted
		a.txtRestricted = txtRestricted
		a.rebuildLocked()
	}
	return nil
}

func (a *App) markCursorResetLocked() error {
	if a.syncState.Epoch == "" || a.resetPending && !a.fault {
		return nil
	}
	a.resetPending = true
	a.started = false
	for id := range a.active {
		a.withdrawLocked(id)
	}
	a.rebuildLocked()
	// The marker only applies to the epoch that was invalidated.
	if err := a.state.Put(a.ctx, "reset_epoch", a.syncState.Epoch, kv.TTLKeep); err != nil {
		a.fault = true
		return err
	}
	return nil
}

func (a *App) applyEarlyRevocation(site giteasync.Site) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	old, ok := a.sites[site.RepoID]
	previous := a.records[site.RepoID]
	if a.resetPending || !ok || !hasPublishableContent(old) || site.PagesUpdatedUnixNano < old.PagesUpdatedUnixNano ||
		previous.Revoked != nil && previous.Revoked.PagesUpdatedUnixNano >= site.PagesUpdatedUnixNano {
		return nil
	}

	withdraw := !hasPublishableContent(site) || old.OwnerName != site.OwnerName
	now := time.Now()
	requireTXT := a.txtRestricted || a.syncState.RequireTXT
	if !withdraw && old.RepoName == site.RepoName && sameDomain(old, site) &&
		customAllowed(old, requireTXT, now) == customAllowed(site, requireTXT, now) {
		return nil
	}
	previous.ID = site.RepoID
	previous.Revoked = &site
	previous.Pending = nil
	previous.Sequence++
	err := a.saveLocked(a.ctx, previous)
	if err != nil {
		a.fault = true
		a.records[previous.ID] = previous
	}
	if withdraw {
		a.withdrawLocked(previous.ID)
	}
	a.rebuildLocked()
	return err
}

func sameDomain(a, b giteasync.Site) bool {
	if a.CustomDomain == nil || b.CustomDomain == nil {
		return a.CustomDomain == b.CustomDomain
	}
	return a.CustomDomain.ID == b.CustomDomain.ID && normalizeHost(a.CustomDomain.Host) == normalizeHost(b.CustomDomain.Host)
}

func intersectLimits(x, y artifact.Limits) artifact.Limits {
	return artifact.Limits{
		MaxTarGzBytes: min(x.MaxTarGzBytes, y.MaxTarGzBytes), MaxSiteBytes: min(x.MaxSiteBytes, y.MaxSiteBytes),
		MaxFileBytes: min(x.MaxFileBytes, y.MaxFileBytes), MaxEntries: min(x.MaxEntries, y.MaxEntries),
	}
}

func (a *App) apiError(ctx context.Context, err error) error {
	if giteasync.IsCode(err, giteasync.APIErrorInvalidToken) {
		a.mu.Lock()
		a.blocked = true
		a.registered = false
		for id := range a.active {
			a.withdrawLocked(id)
		}
		if save := a.state.Put(ctx, "denied", "true", kv.TTLKeep); save != nil {
			a.fault = true
			err = errors.Join(err, save)
		}
		a.rebuildLocked()
		a.mu.Unlock()
	}
	return err
}
