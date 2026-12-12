package app

import (
	"context"
	"testing"
	"time"

	"gopkg.d7z.net/gitea-pages/internal/giteasync"
)

func TestRouteSnapshotMatchesRepositoryAndCancelsChangedDomain(t *testing.T) {
	const defaultHost = "docs.pages.example.net"
	const customHost = "docs.example.net"
	root := desired(2, 1, "digest")
	root.RepoName = ".pages"
	repo := desired(1, 1, "digest")
	repo.CustomDomain = &giteasync.Domain{ID: 1, Host: customHost}
	a := App{
		ctx: t.Context(), started: true, syncState: snapshot{Root: "https://pages.example.net"},
		sites: map[int64]giteasync.Site{1: repo, 2: root},
	}
	a.rebuildLocked()
	snapshot := a.routes.Load()
	matches := []struct {
		host, path, mount string
		repo              int64
	}{
		{defaultHost, "/repo1", "/repo1", 1},
		{defaultHost, "/repo1/index.html", "/repo1", 1},
		{defaultHost, "/repo10", "", 2},
		{defaultHost, "/", "", 2},
		{customHost, "/repo1/index.html", "", 1},
	}
	for _, want := range matches {
		entry, mount, ok := snapshot.match(want.host, want.path)
		if !ok || entry.repo != want.repo || mount != want.mount {
			t.Fatalf("route %s%s = repo %d, mount %q, found %t", want.host, want.path, entry.repo, mount, ok)
		}
	}
	original, _, _ := snapshot.match(customHost, "/")
	unchanged, _, _ := snapshot.match(defaultHost, "/repo1")
	repo.CustomDomain = &giteasync.Domain{ID: 2, Host: customHost}
	a.sites[1] = repo
	a.rebuildLocked()
	updated, _, _ := a.routes.Load().match(customHost, "/")
	if original.ctx.Err() != context.Canceled || updated.ctx.Err() != nil {
		t.Fatal("changing the domain authorization did not replace its request context")
	}
	entry, _, _ := a.routes.Load().match(defaultHost, "/repo1")
	if entry.ctx != unchanged.ctx || entry.ctx.Err() != nil {
		t.Fatal("domain change interrupted the default address")
	}

	root.CustomDomain = &giteasync.Domain{ID: 3, Host: customHost}
	a.sites[2] = root
	a.rebuildLocked()
	conflict, _, ok := a.routes.Load().match(customHost, "/")
	if !ok || conflict.repo != 0 || updated.ctx.Err() != context.Canceled {
		t.Fatal("domain collision did not block the address and cancel its requests")
	}
}

func TestDomainAuthorizationRefresh(t *testing.T) {
	now := time.Now()
	site := desired(1, 1, "digest")
	site.CustomDomain = &giteasync.Domain{ID: 1, Host: testCustom, TXTLastSuccessUnixNano: now.UnixNano()}
	pages := App{ctx: t.Context(), started: true, syncState: snapshot{Root: rootURL, RequireTXT: true}, sites: map[int64]giteasync.Site{1: site}}
	pages.refreshRoutesLocked(now)
	initial := pages.routes.Load()
	original, _, ok := initial.match(testCustom, "/")
	if !ok {
		t.Fatal("missing authorized domain")
	}
	pages.refreshRoutesLocked(now.Add(23 * time.Hour))
	if pages.routes.Load() != initial {
		t.Fatal("refreshed unchanged routes")
	}
	pages.refreshRoutesLocked(now.Add(24 * time.Hour))
	if _, _, ok := pages.routes.Load().match(testCustom, "/"); ok || original.ctx.Err() == nil {
		t.Fatal("expired custom domain still active")
	}
	if _, _, ok := pages.routes.Load().match("docs.pages.example.net", "/repo1/"); !ok {
		t.Fatal("default route lost")
	}
}
