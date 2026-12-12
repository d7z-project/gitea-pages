package app

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"gopkg.d7z.net/gitea-pages/internal/giteasync"
)

func TestSyncFullThenCatchUp(t *testing.T) {
	sha, blob := makeArtifact(t, "A")
	g := &fakeGitea{sites: map[int64]giteasync.Site{1: desired(1, 1, sha), 2: desired(2, 1, sha)}, blobs: map[string][]byte{sha: blob}, upper: 1}
	g.updates = func() { g.sites[3] = desired(3, 2, sha); g.upper = 2 }
	a, _ := remoteApp(t, g)
	if err := a.syncSites(t.Context(), false); err != nil {
		t.Fatal(err)
	}
	if a.syncState.Cursor != 2 || len(a.sites) != 3 || g.registered != 1 {
		t.Fatalf("incorrect snapshot: %+v %v", a.syncState, a.sites)
	}
	for _, id := range []int64{1, 2, 3} {
		if err := a.publish(t.Context(), id); err != nil {
			t.Fatal(err)
		}
	}
	visit(t, a, "http://docs.pages.example.net/repo3/", http.StatusOK, "A")
	routes := a.routes.Load()
	if err := a.syncSites(t.Context(), false); err != nil {
		t.Fatal(err)
	}
	a.maintain()
	if a.routes.Load() != routes {
		t.Fatal("empty poll replaced the route table")
	}
	before := a.syncState.Generation
	g.mu.Lock()
	g.failPage = true
	g.mu.Unlock()
	if err := a.syncSites(t.Context(), true); err == nil {
		t.Fatal("expected second page failure")
	}
	if a.syncState.Generation != before || a.syncState.Cursor != 2 {
		t.Fatal("partial listing replaced snapshot")
	}
	visit(t, a, "http://docs.pages.example.net/repo3/", http.StatusOK, "A")
	visit(t, a, "http://localhost/repo3/", http.StatusNotFound, "")
	visit(t, a, "http://unregistered.example.net/repo3/", http.StatusNotFound, "")
}

func TestWithdrawHostDuringFailedUpdate(t *testing.T) {
	sha, blob := makeArtifact(t, "A")
	shaB, blobB := makeArtifact(t, "B")
	shaC, blobC := makeArtifact(t, "C")
	s := desired(1, 1, sha)
	s.CustomDomain = &giteasync.Domain{ID: 1, Host: testCustom}
	g := &fakeGitea{sites: map[int64]giteasync.Site{1: s}, blobs: map[string][]byte{sha: blob, shaB: blobB, shaC: blobC}, upper: 1}
	a, _ := remoteApp(t, g)
	ctx := t.Context()
	syncAndPublish(t, a)
	if err := a.reportPublication(ctx, 1); err != nil {
		t.Fatal(err)
	}
	visit(t, a, "http://"+testCustom+"/", http.StatusOK, "A")
	s = desired(1, 2, shaB)
	s.CustomDomain = &giteasync.Domain{ID: 1, Host: testCustom}
	g.mu.Lock()
	g.sites[1] = s
	g.upper = 2
	g.delayDigest = shaB
	g.delayStart, g.delayRelease = make(chan struct{}), make(chan struct{})
	g.mu.Unlock()
	if err := a.syncSites(ctx, false); err != nil {
		t.Fatal(err)
	}
	result := make(chan error, 1)
	go func() { result <- a.publish(ctx, 1) }()
	select {
	case <-g.delayStart:
	case <-time.After(5 * time.Second):
		t.Fatal("B download not started")
	}
	defer func() {
		select {
		case <-g.delayRelease:
		default:
			close(g.delayRelease)
		}
	}()
	g.mu.Lock()
	g.sites[1] = desired(1, 3, shaC)
	g.upper = 3
	g.mu.Unlock()
	if err := a.syncSites(ctx, false); err != nil {
		t.Fatal(err)
	}
	visit(t, a, "http://"+testCustom+"/", http.StatusNotFound, "")
	visit(t, a, testRepoURL+"/", http.StatusOK, "A")
	close(g.delayRelease)
	if err := <-result; err != errObsolete {
		t.Fatalf("late B publication: %v", err)
	}
	if err := a.publish(ctx, 1); err != nil {
		t.Fatal(err)
	}
	visit(t, a, testRepoURL+"/", http.StatusOK, "C")
	visit(t, a, "http://"+testCustom+"/", http.StatusNotFound, "")
	if err := a.reportPublication(ctx, 1); err != nil {
		t.Fatal(err)
	}
	if len(g.reported) != 2 || g.reported[1].ActualTarGzSHA256 != shaC || g.reported[1].CustomPublished {
		t.Fatalf("unexpected result %+v", g.reported)
	}
}

func TestReportAfterLostAckAndRestart(t *testing.T) {
	sha, blob := makeArtifact(t, "durable")
	g := &fakeGitea{sites: map[int64]giteasync.Site{1: desired(1, 1, sha)}, blobs: map[string][]byte{sha: blob}, upper: 1, lostACK: true}
	a, cfg := remoteApp(t, g)
	syncAndPublish(t, a)
	if err := a.reportPublication(t.Context(), 1); err == nil {
		t.Fatal("expected lost ACK")
	}
	if a.records[1].Pending == nil {
		t.Fatal("pending result lost")
	}
	a.Close()
	b := openRemote(t, cfg)
	b.restore(t.Context())
	visit(t, b, testRepoURL+"/", http.StatusOK, "durable")
	prior := b.records[1].Sequence
	if err := b.reportPublication(t.Context(), 1); err != nil {
		t.Fatal(err)
	}
	if b.records[1].Pending != nil || b.records[1].Sequence != prior || len(g.reported) != 2 || g.reported[0] != g.reported[1] {
		t.Fatalf("report lost on restart: %+v %+v", b.records[1], g.reported)
	}
}

func TestServerQueuePublishesAndReports(t *testing.T) {
	sha, blob := makeArtifact(t, "queue")
	g := &fakeGitea{sites: map[int64]giteasync.Site{1: desired(1, 1, sha)}, blobs: map[string][]byte{sha: blob}, upper: 1}
	a, _ := remoteApp(t, g)
	if err := a.StartSync(t.Context(), true); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	for {
		g.mu.Lock()
		ready := len(g.reported) > 0
		g.mu.Unlock()
		if ready {
			break
		}
		select {
		case <-ctx.Done():
			t.Fatal("background synchronization or deployment did not finish")
		case <-time.After(10 * time.Millisecond):
		}
	}
	visit(t, a, testRepoURL+"/", http.StatusOK, "queue")
}

func TestFailedStartupPreservesOfflineRelease(t *testing.T) {
	sha, blob := makeArtifact(t, "published")
	g := &fakeGitea{sites: map[int64]giteasync.Site{1: desired(1, 1, sha)}, blobs: map[string][]byte{sha: blob}, upper: 1}
	pages, cfg := remoteApp(t, g)
	syncAndPublish(t, pages)
	pages.Close()

	broken := cfg
	broken.Scripts.StorageURL = "unsupported://"
	if failed, err := Open(broken, Options{}); err == nil {
		failed.Close()
		t.Fatal("expected script storage startup failure")
	}

	restored := openRemote(t, cfg)
	restored.restore(t.Context())
	visit(t, restored, testRepoURL+"/", http.StatusOK, "published")
}

func TestCorruptReleaseIsRecovered(t *testing.T) {
	sha, blob := makeArtifact(t, "valid")
	g := &fakeGitea{sites: map[int64]giteasync.Site{1: desired(1, 1, sha)}, blobs: map[string][]byte{sha: blob}, upper: 1}
	a, cfg := remoteApp(t, g)
	syncAndPublish(t, a)
	a.Close()
	if err := os.WriteFile(filepath.Join(a.release(1, sha), "tree", "index.html"), []byte("wrong"), 0o600); err != nil {
		t.Fatal(err)
	}
	b := openRemote(t, cfg)
	b.restore(t.Context())
	visit(t, b, testRepoURL+"/", http.StatusServiceUnavailable, "")
	syncAndPublish(t, b)
	visit(t, b, testRepoURL+"/", http.StatusOK, "valid")
}

func TestCursorResetReplacesRevokedHistory(t *testing.T) {
	for _, test := range []struct {
		name          string
		full, catchUp bool
	}{
		{name: "incremental cursor rejection"},
		{name: "full snapshot with a lower upper bound", full: true, catchUp: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			oldHash, oldArchive := makeArtifact(t, "old")
			newHash, newArchive := makeArtifact(t, "new")
			old := desired(1, 10, oldHash)
			old.CustomDomain = &giteasync.Domain{ID: 1, Host: testCustom}
			remote := &fakeGitea{
				sites: map[int64]giteasync.Site{1: old}, upper: 10,
				blobs: map[string][]byte{oldHash: oldArchive, newHash: newArchive},
			}
			a, cfg := remoteApp(t, remote)
			syncAndPublish(t, a)
			visit(t, a, "http://"+testCustom+"/", http.StatusOK, "old")

			remote.mu.Lock()
			remote.sites[1] = desired(1, 11, oldHash)
			remote.sites[2] = desired(2, 12, oldHash)
			remote.upper = 12
			remote.failPage = true
			remote.mu.Unlock()
			if err := a.syncSites(t.Context(), false); err == nil {
				t.Fatal("expected interrupted reconciliation")
			}
			visit(t, a, "http://"+testCustom+"/", http.StatusNotFound, "")

			remote.mu.Lock()
			remote.sites = map[int64]giteasync.Site{1: desired(1, 1, newHash), 2: desired(2, 2, newHash)}
			remote.upper = 2
			remote.mu.Unlock()
			if err := a.syncSites(t.Context(), test.full); err == nil {
				t.Fatal("expected interrupted full reconciliation after reset")
			}
			visit(t, a, testRepoURL+"/", http.StatusServiceUnavailable, "")
			a.Close()

			b := openRemote(t, cfg)
			b.restore(t.Context())
			visit(t, b, testRepoURL+"/", http.StatusServiceUnavailable, "")
			remote.mu.Lock()
			remote.failPage = false
			if test.catchUp {
				// The new history may advance past the old cursor before recovery.
				remote.sites[2] = desired(2, 13, newHash)
				remote.upper = 13
			}
			remote.mu.Unlock()
			syncAndPublish(t, b)
			visit(t, b, testRepoURL+"/", http.StatusOK, "new")
			visit(t, b, "http://"+testCustom+"/", http.StatusNotFound, "")
			if err := b.reportPublication(t.Context(), 1); err != nil {
				t.Fatal(err)
			}
			remote.mu.Lock()
			defer remote.mu.Unlock()
			if len(remote.reported) != 1 || remote.reported[0].ActualTarGzSHA256 != newHash {
				t.Fatalf("unexpected result %+v", remote.reported)
			}
		})
	}
}

func TestInterruptedRevocationAcrossRestart(t *testing.T) {
	hash, blob := packFixture(t, scriptFixture(t, `page.onActivate(()=>setInterval(()=>{},60000));serve(() => http.text("hello"))`))
	for _, test := range []struct {
		name        string
		change      func(*giteasync.Site)
		keepDefault bool
	}{
		{"disabled", func(site *giteasync.Site) { site.Enabled = false }, false},
		{"deleted", func(site *giteasync.Site) { site.Deleted = true }, false},
		{"transferred", func(site *giteasync.Site) { site.OwnerName = "other" }, false},
		{"domain removed", func(site *giteasync.Site) { site.CustomDomain = nil }, true},
	} {
		t.Run(test.name, func(t *testing.T) {
			ctx := t.Context()
			site := desired(1, 1, hash)
			site.CustomDomain = &giteasync.Domain{ID: 1, Host: testCustom}
			remote := &fakeGitea{sites: map[int64]giteasync.Site{1: site}, upper: 1, blobs: map[string][]byte{hash: blob}}
			pages, cfg := remoteApp(t, remote)
			syncAndPublish(t, pages)
			visit(t, pages, "http://"+testCustom+"/api", http.StatusOK, "hello")
			site.PagesUpdatedUnixNano = 2
			test.change(&site)
			remote.mu.Lock()
			remote.sites[1] = site
			remote.sites[2] = desired(2, 3, hash)
			remote.upper, remote.failPage = 3, true
			remote.mu.Unlock()
			if err := pages.syncSites(ctx, false); err == nil {
				t.Fatal("expected interrupted listing")
			}
			visit(t, pages, "http://"+testCustom+"/api", http.StatusNotFound, "")
			pages.Close()
			next := openRemote(t, cfg)
			next.restore(ctx)
			visit(t, next, "http://"+testCustom+"/api", http.StatusNotFound, "")
			if test.keepDefault {
				visit(t, next, testRepoURL+"/api", http.StatusOK, "hello")
			} else {
				visit(t, next, testRepoURL+"/api", http.StatusNotFound, "")
			}
			background := next.scripts.Stats().Background
			status := httptest.NewRecorder()
			next.Management().ServeHTTP(status, httptest.NewRequest(http.MethodGet, "/status", nil))
			var view struct {
				Sites map[int64]struct {
					Actual                   string
					Default, Custom, Pending bool
				}
			}
			if err := json.Unmarshal(status.Body.Bytes(), &view); err != nil {
				t.Fatal(err)
			}
			current := view.Sites[1]
			if (background != 0) != test.keepDefault || (current.Actual != "") != test.keepDefault || current.Default != test.keepDefault || current.Custom || current.Pending {
				t.Fatalf("background=%d, status=%s", background, status.Body.String())
			}
			if err := next.reportPublication(ctx, 1); err != nil {
				t.Fatal(err)
			}
			remote.mu.Lock()
			attempts := remote.resultRequests
			remote.failPage = false
			remote.mu.Unlock()
			if attempts != 0 || next.needsJob(resultsTopic, 1) || next.needsJob(publishTopic, 1) {
				t.Fatal("stale revision was scheduled")
			}
			syncAndPublish(t, next)
			if err := next.reportPublication(ctx, 1); err != nil {
				t.Fatal(err)
			}
			remote.mu.Lock()
			defer remote.mu.Unlock()
			if len(remote.reported) != 1 || remote.reported[0].AppliedPagesUpdatedUnixNano != 2 {
				t.Fatalf("unexpected result %+v", remote.reported)
			}
		})
	}
}

func TestInvalidCandidateRestoresLastReleaseAfterInterruption(t *testing.T) {
	ctx := t.Context()
	hash, blob := makeArtifact(t, "working")
	invalid, bad := packFixture(t, scriptFixture(t, "invalid +"))
	remote := &fakeGitea{sites: map[int64]giteasync.Site{1: desired(1, 1, hash)}, upper: 1, blobs: map[string][]byte{hash: blob, invalid: bad}}
	pages, cfg := remoteApp(t, remote)
	syncAndPublish(t, pages)
	remote.mu.Lock()
	remote.sites[1], remote.upper = desired(1, 2, invalid), 2
	remote.mu.Unlock()
	syncAndPublish(t, pages)
	if err := pages.reportPublication(ctx, 1); err != nil {
		t.Fatal(err)
	}
	visit(t, pages, testRepoURL+"/", http.StatusOK, "working")
	sequence := pages.records[1].Sequence
	pages.Close()
	if err := os.WriteFile(filepath.Join(cfg.Data.Directory, "running"), []byte("running"), 0o600); err != nil {
		t.Fatal(err)
	}
	next := openRemote(t, cfg)
	next.restore(ctx)
	visit(t, next, testRepoURL+"/", http.StatusServiceUnavailable, "")
	if err := next.StartSync(ctx, false); err != nil {
		t.Fatal(err)
	}
	timeout := time.After(5 * time.Second)
	for {
		next.mu.RLock()
		active := next.active[1] != nil
		record := next.records[1]
		next.mu.RUnlock()
		if active {
			if record.Sequence != sequence || record.Failure != "content_invalid" || record.Reported == nil || record.Reported.ConfigApplied || record.Reported.ActualTarGzSHA256 != hash || next.needsJob(publishTopic, 1) {
				t.Fatalf("unexpected recovery state: %+v", record)
			}
			break
		}
		select {
		case <-timeout:
			t.Fatal("previous release was not restored after successful sync")
		case <-time.After(10 * time.Millisecond):
		}
	}
	visit(t, next, testRepoURL+"/", http.StatusOK, "working")
}

func TestDomainConflictReconcilesPendingResult(t *testing.T) {
	ctx := t.Context()
	hash, blob := makeArtifact(t, "site")
	first := desired(1, 1, hash)
	first.CustomDomain = &giteasync.Domain{ID: 1, Host: testCustom}
	remote := &fakeGitea{sites: map[int64]giteasync.Site{1: first}, upper: 1, blobs: map[string][]byte{hash: blob}}
	pages, _ := remoteApp(t, remote)
	syncAndPublish(t, pages)
	other := desired(2, 2, hash)
	other.CustomDomain = &giteasync.Domain{ID: 2, Host: testCustom}
	remote.mu.Lock()
	remote.sites[2], remote.upper = other, 2
	remote.mu.Unlock()
	if err := pages.syncSites(ctx, false); err != nil {
		t.Fatal(err)
	}
	visit(t, pages, "http://"+testCustom+"/", http.StatusNotFound, "")
	if s := pages.scriptStatus(1, pages.active[1]); s.State != "degraded" || !s.Default || s.Custom || !s.Current {
		t.Fatalf("conflicting domain: %+v", s)
	}
	if err := pages.reportPublication(ctx, 1); err != errObsolete {
		t.Fatalf("stale report: %v", err)
	}
	if err := pages.publish(ctx, 1); err != nil {
		t.Fatal(err)
	}
	if err := pages.reportPublication(ctx, 1); err != nil {
		t.Fatal(err)
	}
	visit(t, pages, testRepoURL+"/", http.StatusOK, "site")
	remote.mu.Lock()
	requests, reported := remote.resultRequests, remote.reported
	other.CustomDomain = nil
	other.PagesUpdatedUnixNano = 3
	remote.sites[2], remote.upper = other, 3
	remote.mu.Unlock()
	if requests != 1 || len(reported) != 1 || reported[0].CustomPublished || !reported[0].DefaultPublished {
		t.Fatalf("unexpected results: %+v", reported)
	}
	syncAndPublish(t, pages)
	visit(t, pages, "http://"+testCustom+"/", http.StatusOK, "site")
	if pending := pages.records[1].Pending; pending == nil || !pending.CustomPublished || !pending.DefaultPublished {
		t.Fatalf("domain conflict resolved: %+v", pending)
	}
}
