package app

import (
	"context"
	"errors"
	"io"
	"strconv"
	"strings"

	"gopkg.d7z.net/gitea-pages/internal/giteasync"
)

// PreviewPath is the public mount for the local repository.
func PreviewPath(repo string) string {
	if strings.EqualFold(repo, ".pages") {
		return "/"
	}
	return "/" + strings.ToLower(repo) + "/"
}

// Preview publishes a local directory after validating its configuration and scripts.
func (a *App) Preview(ctx context.Context, owner, repo, dir string, check bool) error {
	if !a.preview {
		return errors.New("local content requires preview mode")
	}
	mount := strings.TrimSuffix(PreviewPath(repo), "/")
	if !identity(owner) || !identity(repo) || reserved(mount) {
		return errors.New("invalid preview owner or repository")
	}
	const repoID = 1
	scope, err := a.locks.Lock(ctx, strconv.Itoa(repoID))
	if err != nil {
		return err
	}
	defer func() { _ = scope.Unlock() }()
	tree, digest, unpin, err := a.install(ctx, repoID, "", archiveLimits, func(dst io.Writer) (string, error) {
		return packDirectory(ctx, dir, dst)
	})
	if err != nil {
		return err
	}
	defer func() {
		unpin()
		a.collect()
	}()
	a.mu.RLock()
	current := a.active[repoID]
	a.mu.RUnlock()
	if !check && current != nil {
		site := current.version.Site
		if site.TarGzSHA256 == digest && site.OwnerName == owner && site.RepoName == repo {
			return nil
		}
	}
	site := giteasync.Site{RepoID: repoID, OwnerName: owner, RepoName: repo, Enabled: true, TarGzSHA256: digest}
	v, err := a.prepareRelease(ctx, site, "", tree)
	if err != nil {
		return err
	}
	v.version.Default = true
	a.mu.Lock()
	fits := a.fitsResidentsLocked(repoID, v)
	err = ctx.Err()
	if err == nil {
		err = a.ctx.Err()
	}
	if !fits || check || err != nil {
		a.mu.Unlock()
		v.close()
		if !fits {
			return errScriptCapacity
		}
		return err
	}
	defer a.mu.Unlock()
	if old := a.active[repoID]; old != nil {
		a.retireLocked(old, false)
	}
	a.started = true
	a.sites[repoID] = site
	a.active[repoID] = v
	for _, service := range v.services {
		service.publish()
	}
	a.routes.Store(&routeTable{ready: true, previewMount: mount, previewRelease: v})
	return nil
}
