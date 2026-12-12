package app

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strconv"
	"sync"
	"time"

	"gopkg.d7z.net/gitea-pages/internal/giteasync"
	"gopkg.d7z.net/gitea-pages/internal/script"
	"gopkg.d7z.net/middleware/storage"
)

type activeRelease struct {
	version     activeVersion // routing metadata, guarded by App.mu after publication
	cachePrefix string
	published   bool
	plan        sitePlan
	dir         string
	files       storage.CloserStorage
	static      map[string]storage.CloserStorage
	services    map[string]*script.Service
	ctx         context.Context
	cancel      context.CancelFunc
	mu          sync.Mutex
	open        bool
	refs        sync.WaitGroup
	once        sync.Once
}

// Publish only after installing the route table. A domain change can
// reuse this release while one or more services are idle.
func (v *activeRelease) publishServices() {
	if v.published {
		return
	}
	v.published = true
	for _, service := range v.services {
		service.Publish()
	}
}

func (v *activeRelease) retain() bool {
	v.mu.Lock()
	defer v.mu.Unlock()
	if !v.open {
		return false
	}
	v.refs.Add(1)
	return true
}

func (v *activeRelease) close() {
	v.once.Do(func() {
		v.cancel()
		for _, s := range v.services {
			s.Close()
		}
		for _, fs := range v.static {
			_ = fs.Close()
		}
		if v.files != nil {
			_ = v.files.Close()
		}
	})
}

func (a *App) retireLocked(v *activeRelease, immediate bool) {
	v.mu.Lock()
	v.open = false
	v.mu.Unlock()
	if immediate {
		v.cancel()
	}
	var running []script.Instance
	for _, s := range v.services {
		if vm := s.Retire(); vm != nil {
			running = append(running, vm)
		}
	}
	a.wg.Go(func() {
		timer := time.AfterFunc(a.cfg.Server.DrainTimeout, v.cancel)
		defer timer.Stop()
		for _, vm := range running {
			vm.Drain()
		}
		v.refs.Wait()
		v.close()
		a.mu.Lock()
		delete(a.retired, v)
		a.mu.Unlock()
		a.collect()
	})
	a.retired[v] = struct{}{}
}

func (a *App) withdrawLocked(id int64) {
	if v := a.active[id]; v != nil {
		delete(a.active, id)
		a.retireLocked(v, true)
	}
}

func (a *App) prepareRelease(ctx context.Context, s giteasync.Site, root, tree string) (*activeRelease, error) {
	life, stop := context.WithCancel(a.ctx)
	v := &activeRelease{
		version:     activeVersion{Site: s, Root: root},
		cachePrefix: strconv.FormatInt(s.RepoID, 10) + "/" + s.TarGzSHA256 + "/",
		dir:         tree, static: map[string]storage.CloserStorage{}, services: map[string]*script.Service{},
		ctx: life, cancel: stop, open: true,
	}
	ok := false
	defer func() {
		if !ok {
			v.close()
		}
	}()
	var err error
	v.files, err = openLocalStorage(tree)
	if err != nil {
		return nil, err
	}
	v.plan, err = readPlan(v.files)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", errInvalid, err)
	}
	if err = v.mountStatic(); err != nil {
		return nil, err
	}
	if len(v.plan.Services) == 0 {
		ok = true
		return v, nil
	}
	repoID := strconv.FormatInt(s.RepoID, 10)
	ns := a.cfg.Gitea.DataNamespace
	userFiles := a.files.Child(ns, repoID)
	if err = userFiles.MkdirAll(".", 0o700); err != nil {
		return nil, err
	}
	fetch := script.FetchConfig{
		Enabled: true, MaxResponseBodyBytes: a.cfg.Scripts.MaxBufferBytes,
		AllowedHosts: a.cfg.Scripts.AllowedHosts, BlockPrivateNetwork: !a.cfg.Scripts.AllowPrivateNetwork,
	}
	host := script.Host{
		Owner: s.OwnerName, Repo: s.RepoName, Version: s.TarGzSHA256,
		Files: v.files, Storage: userFiles, Preview: a.preview,
		Status: func() script.SiteStatus { return a.scriptStatus(s.RepoID, v) },
		RepoDB: script.NewDatabase(a.user.Child("repo", ns, repoID)), OrgDB: script.NewDatabase(a.user.Child("org", ns, s.OwnerName)),
		Event: a.events.Child("repo", ns, repoID), VersionEvent: a.events.Child("version", ns, repoID, s.TarGzSHA256),
		MaxBody: a.cfg.Server.MaxRequestBodyBytes, AtomicFileReplace: a.atomicFiles, Fetch: fetch, Proxy: script.NewProxy(life, fetch),
	}
	if !a.preview {
		host.RepoID = repoID
	}
	if a.debug != nil {
		host.Diagnostic = a.saveScriptTrace
	}
	for name, cfg := range v.plan.Services {
		host.ServiceName, host.Runtime = name, cfg.Runtime
		service, err := a.scripts.Prepare(ctx, life, host, cfg.Entry)
		if err != nil {
			var fileError *os.PathError
			if errors.Is(err, script.ErrBusy) || errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) || errors.As(err, &fileError) {
				return nil, err
			}
			return nil, fmt.Errorf("%w: service %s: %w", errInvalid, name, err)
		}
		v.services[name] = service
	}
	ok = true
	return v, nil
}
