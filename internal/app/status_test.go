package app

import (
	"net/http"
	"sync"
	"testing"
	"time"

	"gopkg.d7z.net/gitea-pages/internal/giteasync"
	"gopkg.d7z.net/gitea-pages/internal/script"
)

func TestStatusDuringPublicationAndRevocation(t *testing.T) {
	dir := scriptFixture(t, `serve(request => {
		const s = page.status()
		return http.json([page.meta.repoId, request.domainType, request.sitePath, request.mountPath,
			s.state, s.current, s.published.default, s.published.custom])
	})`)
	hash, blob := packFixture(t, dir)
	invalid, bad := packFixture(t, scriptFixture(t, "invalid +"))
	site := desired(1, 1, hash)
	site.CustomDomain = &giteasync.Domain{ID: 1, Host: testCustom}
	remote := &fakeGitea{sites: map[int64]giteasync.Site{1: site}, blobs: map[string][]byte{hash: blob, invalid: bad}, upper: 1}
	a, _ := remoteApp(t, remote)
	syncAndPublish(t, a)
	caller := a.active[1]
	read := func() script.SiteStatus { return a.scriptStatus(1, caller) }
	if s := read(); s.State != "ready" || !s.Current || !s.Custom || s.LastSuccessfulSync.IsZero() || s.Version != hash || s.DesiredVersion != hash {
		t.Fatalf("pending report: %+v", s)
	}
	if a.scripts.Stats().Instances != 0 {
		t.Fatal("status started an on-demand service")
	}
	visit(t, a, testRepoURL+"/api", http.StatusOK, `["1","default","/repo1/","/repo1/api","ready",true,true,true]`)
	visit(t, a, "http://"+testCustom+"/api", http.StatusOK, `["1","custom","/","/api","ready",true,true,true]`)

	var wg sync.WaitGroup
	stop := make(chan struct{})
	defer func() { close(stop); wg.Wait() }()
	wg.Go(func() {
		ticker := time.NewTicker(100 * time.Microsecond)
		defer ticker.Stop()
		for {
			select {
			case <-stop:
				return
			case <-ticker.C:
				s := read()
				if (s.Version != "") != (s.Default || s.Custom) || s.Current && s.Version != hash || s.Failure != "" && s.DesiredVersion != invalid {
					t.Errorf("inconsistent status during swap: %+v", s)
					return
				}
			}
		}
	})
	change := func(next giteasync.Site) {
		t.Helper()
		remote.mu.Lock()
		remote.sites[1], remote.upper = next, next.PagesUpdatedUnixNano
		remote.mu.Unlock()
		if err := a.syncSites(t.Context(), false); err != nil {
			t.Fatal(err)
		}
	}
	change(desired(1, 2, invalid))
	if s := read(); s.State != "updating" || s.Custom || !s.Current || s.DesiredVersion != invalid {
		t.Fatalf("new target: %+v", s)
	}
	if err := a.publish(t.Context(), 1); err != nil {
		t.Fatal(err)
	}
	if s := read(); s.State != "degraded" || s.Failure != "content_invalid" || !s.Current || s.Version != hash {
		t.Fatalf("failed target: %+v", s)
	}

	// Changing a domain keeps the current service on the other address.
	for rev := int64(3); rev <= 8; rev++ {
		site.PagesUpdatedUnixNano = rev
		if rev%2 == 0 {
			site.CustomDomain = nil
		} else {
			site.CustomDomain = &giteasync.Domain{ID: rev, Host: testCustom}
		}
		change(site)
		if err := a.publish(t.Context(), 1); err != nil {
			t.Fatal(err)
		}
		if s := read(); !s.Current || s.Version != hash || s.State != "ready" || s.Custom != (site.CustomDomain != nil) || s.Failure != "" {
			t.Fatalf("domain change: %+v", s)
		}
	}
	site.PagesUpdatedUnixNano++
	site.Enabled = false
	change(site)
	if s := read(); s.State != "unavailable" || s.Version != "" || s.Default || s.Current {
		t.Fatalf("revoked: %+v", s)
	}
}
