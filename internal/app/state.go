package app

import (
	"context"
	"encoding/json"
	"errors"
	"strconv"
	"time"

	"gopkg.d7z.net/gitea-pages/internal/artifact"
	"gopkg.d7z.net/gitea-pages/internal/giteasync"
	"gopkg.d7z.net/middleware/kv"
)

type snapshot struct {
	Full                    time.Time
	Generation, Epoch, Root string
	RootRevision, Cursor    int64
	RequireTXT              bool
	Limits                  artifact.Limits
	Checked                 time.Time
}

type targetVersion struct {
	Epoch                     string
	Revision, RootRevision    int64
	RequireTXT, CustomAllowed bool
	Digest                    string
	Limits                    artifact.Limits
}

type activeVersion struct {
	Site            giteasync.Site
	Root            string
	Default, Custom bool
}

type record struct {
	ReportedAt time.Time
	ID         int64
	Applied    targetVersion
	Active     *activeVersion
	Pending    *giteasync.DeploymentResult
	Reported   *giteasync.DeploymentResult
	Sequence   uint64
	Failure    giteasync.ErrorCode
	Updated    time.Time
	Revoked    *giteasync.Site
}

func (a *App) readyLocked() bool {
	return a.started && !a.blocked && !a.fault && !a.resetPending && a.ctx.Err() == nil
}

func (a *App) effectiveSiteLocked(id int64) giteasync.Site {
	site := a.sites[id]
	revoked := a.records[id].Revoked
	if revoked == nil || revoked.PagesUpdatedUnixNano < site.PagesUpdatedUnixNano {
		return site
	}
	if !hasPublishableContent(*revoked) || revoked.OwnerName != site.OwnerName {
		site.Enabled = false
	}
	if revoked.RepoName != site.RepoName {
		site.RepoName = ""
	}
	if !sameDomain(site, *revoked) {
		site.CustomDomain = nil
	} else if site.CustomDomain != nil && !customAllowed(*revoked, a.syncState.RequireTXT || a.txtRestricted, time.Now()) {
		site.CustomDomain = revoked.CustomDomain
	}
	return site
}

func (a *App) publicationSiteLocked(id int64) (giteasync.Site, bool) {
	site, ok := a.sites[id]
	return site, ok && a.readyLocked() && a.records[id].Revoked == nil && !a.rootRestricted && (!a.txtRestricted || a.syncState.RequireTXT)
}

func (a *App) loadState() error {
	ctx := a.ctx
	get, err := a.state.Get(ctx, "snapshot")
	if err == nil {
		if err = json.Unmarshal([]byte(get), &a.syncState); err != nil {
			return err
		}
		if err = a.scan(a.state.Child("desired", a.syncState.Generation), func(v string) error {
			var site giteasync.Site
			if err := json.Unmarshal([]byte(v), &site); err != nil {
				return err
			}
			a.sites[site.RepoID] = site
			return nil
		}); err != nil {
			return err
		}
	} else if !errors.Is(err, kv.ErrKeyNotFound) {
		return err
	}
	if err = a.scan(a.state.Child("repo"), func(v string) error {
		var r record
		if err := json.Unmarshal([]byte(v), &r); err != nil {
			return err
		}
		a.records[r.ID] = r
		return nil
	}); err != nil {
		return err
	}
	if _, err = a.state.Get(ctx, "denied"); err == nil {
		a.blocked = true
	} else if !errors.Is(err, kv.ErrKeyNotFound) {
		return err
	}
	epoch, err := a.state.Get(ctx, "reset_epoch")
	if err != nil && !errors.Is(err, kv.ErrKeyNotFound) {
		return err
	}
	a.resetPending = err == nil && epoch == a.syncState.Epoch
	a.txtRestricted = a.syncState.RequireTXT
	return nil
}

func (a *App) scan(db kv.KV, visit func(string) error) error {
	cursor := ""
	for {
		p, err := db.Scan(a.ctx, kv.ScanOptions{Limit: 256, Cursor: cursor})
		if err != nil {
			return err
		}
		for _, pair := range p.Pairs {
			if err = visit(pair.Value); err != nil {
				return err
			}
		}
		if !p.HasMore {
			return nil
		}
		cursor = p.NextCursor
	}
}

func stageSites(ctx context.Context, generation kv.KV, sites map[int64]giteasync.Site) error {
	batch := make([]kv.Pair, 0, 100)
	for id, site := range sites {
		value, err := json.Marshal(site)
		if err != nil {
			return err
		}
		batch = append(batch, kv.Pair{Key: strconv.FormatInt(id, 10), Value: string(value)})
		if len(batch) == cap(batch) {
			if err = generation.PutBatch(ctx, batch, kv.TTLKeep); err != nil {
				return err
			}
			batch = batch[:0]
		}
	}
	if len(batch) == 0 {
		return nil
	}
	return generation.PutBatch(ctx, batch, kv.TTLKeep)
}

func (a *App) storeSnapshot(ctx context.Context, n snapshot) error {
	encoded, err := json.Marshal(n)
	if err != nil {
		return err
	}
	var ok bool
	if a.syncState.Generation == "" {
		ok, err = a.state.PutIfNotExists(ctx, "snapshot", string(encoded), kv.TTLKeep)
	} else {
		old, encodeErr := json.Marshal(a.syncState)
		if encodeErr != nil {
			return encodeErr
		}
		ok, err = a.state.CompareAndSwap(ctx, "snapshot", string(old), string(encoded))
	}
	if err == nil && !ok {
		err = errObsolete
	}
	return err
}

func (a *App) saveLocked(ctx context.Context, r record) error {
	data, err := json.Marshal(r)
	if err != nil {
		return err
	}
	key := strconv.FormatInt(r.ID, 10)
	db := a.state.Child("repo")
	prior, err := db.Get(ctx, key)
	var ok bool
	if errors.Is(err, kv.ErrKeyNotFound) {
		ok, err = db.PutIfNotExists(ctx, key, string(data), kv.TTLKeep)
	} else if err == nil {
		ok, err = db.CompareAndSwap(ctx, key, prior, string(data))
	}
	if err == nil && !ok {
		return errObsolete
	}
	if err == nil {
		a.records[r.ID] = r
	}
	return err
}
