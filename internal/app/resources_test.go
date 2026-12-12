package app

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/spf13/afero"
	"gopkg.d7z.net/gitea-pages/internal/giteasync"
	"gopkg.d7z.net/middleware/storage"
)

func TestReleaseQuotaPreservesCurrentAndReusesVerifiedContent(t *testing.T) {
	sha, archived := makeArtifact(t, "current")
	nextSHA, nextArchive := makeArtifact(t, strings.Repeat("X", 4096))
	g := &fakeGitea{sites: map[int64]giteasync.Site{1: desired(1, 1, sha)}, blobs: map[string][]byte{sha: archived, nextSHA: nextArchive}, upper: 1}
	initial, cfg := remoteApp(t, g)
	initial.Close()
	cfg.Data.MaxReleaseStorageBytes = 2048
	a := openRemote(t, cfg)
	syncAndPublish(t, a)
	current := a.release(1, sha)
	if filepath.Dir(current) != filepath.Join(cfg.Data.Directory, "releases", "1") {
		t.Fatalf("release location %q", current)
	}
	if _, _, unpin, err := a.install(t.Context(), 1, sha, archiveLimits, func(io.Writer) (string, error) {
		return "", errors.New("already verified release downloaded again")
	}); err != nil {
		t.Fatal(err)
	} else {
		unpin()
	}

	g.mu.Lock()
	g.sites[1], g.upper = desired(1, 2, nextSHA), 2
	g.mu.Unlock()
	if err := a.syncSites(t.Context(), false); err != nil {
		t.Fatal(err)
	}
	if err := a.publish(t.Context(), 1); !errors.Is(err, errReleaseStorageLimit) {
		t.Fatalf("publish over budget: %v", err)
	}
	visit(t, a, testRepoURL+"/index.html", http.StatusOK, "current")
	if err := a.reportPublication(t.Context(), 1); err != nil {
		t.Fatal(err)
	}
	result := g.reported[len(g.reported)-1]
	if result.ActualTarGzSHA256 != sha || result.ConfigApplied || result.ErrorCode != giteasync.ErrorContentInstallFailed {
		t.Fatalf("unexpected failure report: %+v", result)
	}
	if a.releases.bytes != a.releases.entries[current].bytes || len(a.releases.pins) != 0 {
		t.Fatalf("leaked budget or pins after failure: %d bytes, %v", a.releases.bytes, a.releases.pins)
	}
	a.cfg.Data.MaxReleaseStorageBytes = 1 << 20
	if err := a.publish(t.Context(), 1); err != nil {
		t.Fatal(err)
	}
	visit(t, a, testRepoURL+"/index.html", http.StatusOK, strings.Repeat("X", 4096))
}

func TestConcurrentReleaseQuotaRecoversAfterCancellation(t *testing.T) {
	cfg := Config{Data: DataConfig{Directory: t.TempDir(), MaxReleaseStorageBytes: 1024}, Gitea: GiteaConfig{DataNamespace: "test"}}
	a, err := Open(cfg, Options{Preview: true, EphemeralScriptData: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(a.Close)
	first, _ := makeArtifact(t, "first")
	second, archived := makeArtifact(t, strings.Repeat("B", 640))
	waiting := make(chan struct{})
	done := make(chan error, 1)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	go func() {
		_, _, _, err := a.install(ctx, 1, first, archiveLimits, func(dst io.Writer) (string, error) {
			if _, err := dst.Write(make([]byte, 700)); err != nil {
				return "", err
			}
			close(waiting)
			<-ctx.Done()
			return "", ctx.Err()
		})
		done <- err
	}()
	select {
	case <-waiting:
	case err = <-done:
		t.Fatalf("first writer failed: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("first writer did not reserve storage")
	}
	writeSecond := func(dst io.Writer) (string, error) {
		_, err := dst.Write(archived)
		return second, err
	}
	if _, _, _, err = a.install(t.Context(), 2, second, archiveLimits, writeSecond); !errors.Is(err, errReleaseStorageLimit) {
		t.Fatalf("concurrent budget: %v", err)
	}
	cancel()
	if err = <-done; !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	tree, _, unpin, err := a.install(t.Context(), 2, second, archiveLimits, writeSecond)
	if err != nil {
		t.Fatal(err)
	}
	a.collect()
	if _, err = os.Stat(tree); err != nil {
		t.Fatalf("collection removed a pinned release: %v", err)
	}
	unpin()
	a.collect()
	if a.releases.bytes != 0 || len(a.releases.entries) != 0 {
		t.Fatalf("leaked release capacity: %d %v", a.releases.bytes, a.releases.entries)
	}
}

type countedFiles struct {
	storage.CloserStorage
	opens int
}

func (s *countedFiles) Open(name string) (afero.File, error) {
	s.opens++
	return s.CloserStorage.Open(name)
}

func TestStaticCacheLimitsAndVersionIsolation(t *testing.T) {
	cfg := Config{
		Data: DataConfig{Directory: t.TempDir()}, Gitea: GiteaConfig{DataNamespace: "test"},
		Server: ServerConfig{StaticCache: StaticCacheConfig{MaxEntries: 2, MaxBytes: 17, MaxFileBytes: 6, TTL: time.Minute}},
	}
	a, err := Open(cfg, Options{Preview: true, EphemeralScriptData: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(a.Close)
	source := t.TempDir()
	for name, body := range map[string]string{"index.html": "home", "b.txt": "beta", "c.txt": "cello", "large.txt": "1234567", "heavy.txt": "123456"} {
		if err = os.WriteFile(filepath.Join(source, name), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err = a.Preview(t.Context(), "docs", "repo1", source, false); err != nil {
		t.Fatal(err)
	}
	files := &countedFiles{CloserStorage: a.active[1].static["."]}
	a.active[1].static["."] = files
	const host = testRepoURL + "/"
	visit(t, a, host, http.StatusOK, "home")
	w := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodGet, host, nil)
	r.Header.Set("Range", "bytes=1-2")
	opens := files.opens
	a.ServeHTTP(w, r)
	if w.Code != http.StatusPartialContent || w.Body.String() != "om" || files.opens != opens {
		t.Fatalf("cached range: status %d, body %q, reads %d", w.Code, w.Body.String(), files.opens-opens)
	}
	visit(t, a, host+"b.txt", http.StatusOK, "beta")
	visit(t, a, host+"c.txt", http.StatusOK, "cello")
	opens = files.opens
	visit(t, a, host+"b.txt", http.StatusOK, "beta")
	if files.opens != opens {
		t.Fatal("expected most recently used files to fit within both limits")
	}
	visit(t, a, host+"heavy.txt", http.StatusOK, "123456")
	opens = files.opens
	visit(t, a, host+"b.txt", http.StatusOK, "beta")
	if files.opens != opens+1 {
		t.Fatal("total byte limit did not evict an otherwise fitting entry")
	}
	opens = files.opens
	visit(t, a, host, http.StatusOK, "home")
	if files.opens <= opens {
		t.Fatal("evicted file did not return to disk")
	}
	visit(t, a, host+"large.txt", http.StatusOK, "1234567")
	opens = files.opens
	visit(t, a, host+"large.txt", http.StatusOK, "1234567")
	if files.opens != opens+1 {
		t.Fatal("oversize file was cached")
	}
	if err = os.WriteFile(filepath.Join(source, "index.html"), []byte("next"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err = a.Preview(t.Context(), "docs", "repo1", source, false); err != nil {
		t.Fatal(err)
	}
	visit(t, a, host, http.StatusOK, "next")
}

func TestStaticCacheCoalescesConcurrentReadsAndExpires(t *testing.T) {
	cfg := Config{
		Data: DataConfig{Directory: t.TempDir()}, Gitea: GiteaConfig{DataNamespace: "test"},
		Server: ServerConfig{StaticCache: StaticCacheConfig{TTL: 500 * time.Millisecond}},
	}
	a, err := Open(cfg, Options{Preview: true, EphemeralScriptData: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(a.Close)
	const key = "test"
	ready, resume := make(chan struct{}), make(chan struct{})
	first := &delayedStaticRead{Reader: strings.NewReader("cached"), ready: ready, resume: resume, ctx: t.Context()}
	leader := make(chan bool, 1)
	go func() {
		entry := a.staticFiles.populate(t.Context(), key, first)
		leader <- entry != nil
		if entry != nil {
			_ = entry.Close()
		}
	}()
	select {
	case <-ready:
	case <-time.After(5 * time.Second):
		t.Fatal("static fill did not start")
	}
	var readers sync.WaitGroup
	for range 16 {
		readers.Go(func() {
			entry := a.staticFiles.populate(t.Context(), key, strings.NewReader("incorrect duplicate"))
			if entry == nil {
				t.Error("shared fill unavailable")
				return
			}
			defer func() { _ = entry.Close() }()
			body, err := io.ReadAll(entry)
			if err != nil || string(body) != "cached" {
				t.Errorf("shared fill returned %q, %v", body, err)
			}
		})
	}
	close(resume)
	readers.Wait()
	if !<-leader {
		t.Fatal("leader did not populate cache")
	}
	time.Sleep(cfg.Server.StaticCache.TTL)
	if _, err = a.staticFiles.content.Get(t.Context(), key); err == nil {
		t.Fatal("cache entry did not expire")
	}
}

func TestRetiringStaticReleaseUnblocksSlowResponse(t *testing.T) {
	cfg := Config{
		Data: DataConfig{Directory: t.TempDir()}, Gitea: GiteaConfig{DataNamespace: "test"},
		Server: ServerConfig{DrainTimeout: 25 * time.Millisecond},
	}
	a, err := Open(cfg, Options{Preview: true, EphemeralScriptData: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(a.Close)
	source := t.TempDir()
	file := filepath.Join(source, "index.html")
	if err = os.WriteFile(file, []byte("before"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err = a.Preview(t.Context(), "docs", "repo1", source, false); err != nil {
		t.Fatal(err)
	}
	const host = testRepoURL + "/"
	visit(t, a, host, http.StatusOK, "before")
	w := &blockedStaticResponse{ResponseRecorder: httptest.NewRecorder(), started: make(chan struct{}), unblock: make(chan struct{})}
	done := make(chan struct{})
	defer w.once.Do(func() { close(w.unblock) })
	go func() {
		a.ServeHTTP(w, httptest.NewRequest(http.MethodGet, host, nil))
		close(done)
	}()
	select {
	case <-w.started:
	case <-time.After(5 * time.Second):
		t.Fatal("static writer did not start")
	}
	if err = os.WriteFile(file, []byte("after"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err = a.Preview(t.Context(), "docs", "repo1", source, false); err != nil {
		t.Fatal(err)
	}
	visit(t, a, host, http.StatusOK, "after")
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("blocked static writer outlived the release drain timeout")
	}
}

type blockedStaticResponse struct {
	*httptest.ResponseRecorder
	started, unblock chan struct{}
	once             sync.Once
}

func (w *blockedStaticResponse) Write([]byte) (int, error) {
	close(w.started)
	<-w.unblock
	return 0, os.ErrDeadlineExceeded
}

func (w *blockedStaticResponse) SetWriteDeadline(deadline time.Time) error {
	if !deadline.IsZero() {
		w.once.Do(func() { close(w.unblock) })
	}
	return nil
}

type delayedStaticRead struct {
	*strings.Reader
	ready, resume chan struct{}
	ctx           context.Context
}

func (r *delayedStaticRead) Read(p []byte) (int, error) {
	if r.ready != nil {
		close(r.ready)
		r.ready = nil
		select {
		case <-r.resume:
		case <-r.ctx.Done():
			return 0, r.ctx.Err()
		}
	}
	return r.Reader.Read(p)
}

func TestStaticMountValidatorsAndPolicies(t *testing.T) {
	dir := filepath.Join("..", "..", "examples", "static", "routing")
	sha, archive := packFixture(t, dir)
	remote := &fakeGitea{sites: map[int64]giteasync.Site{1: desired(1, 1, sha)}, blobs: map[string][]byte{sha: archive}, upper: 1}
	a, _ := remoteApp(t, remote)
	syncAndPublish(t, a)
	request := func(path, tag string) *httptest.ResponseRecorder {
		t.Helper()
		w := httptest.NewRecorder()
		r := httptest.NewRequest(http.MethodGet, testRepoURL+path, nil)
		r.Header.Set("Accept", "text/html")
		if tag != "" {
			r.Header.Set("If-None-Match", tag)
		}
		a.ServeHTTP(w, r)
		return w
	}
	index := request("/", "")
	rootTag := index.Header().Get("ETag")
	appIndex := request("/app/", rootTag)
	appTag := appIndex.Header().Get("ETag")
	if rootTag == "" || appTag == "" || rootTag == appTag || appIndex.Code != 200 || index.Body.String() == appIndex.Body.String() {
		t.Fatalf("index collision: root %v, app %d %v", index.Header(), appIndex.Code, appIndex.Header())
	}
	for _, tc := range []struct {
		path, tag, policy string
		code              int
	}{
		{"/", rootTag, "public, no-cache", 304},
		{"/app/", "", "public, no-cache", 200},
		{"/app/settings", appTag, "public, no-cache", 304},
		{"/app/main.js", "", "public, max-age=300, must-revalidate", 200},
		{"/downloads/readme.txt", "", "public, max-age=60", 200},
		{"/missing", "", "no-store", 404},
	} {
		w := request(tc.path, tc.tag)
		if w.Code != tc.code || w.Header().Get("Cache-Control") != tc.policy || tc.tag != "" && w.Header().Get("ETag") != tc.tag || !strings.Contains(strings.Join(w.Header().Values("Vary"), ","), "Origin") {
			t.Errorf("%s: %d %v", tc.path, w.Code, w.Header())
		}
	}
}
