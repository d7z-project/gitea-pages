package app

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"gopkg.d7z.net/gitea-pages/internal/giteasync"
	engine "gopkg.d7z.net/gitea-pages/internal/script/goja"
	"gopkg.d7z.net/middleware/storage"
)

type activeRelease struct {
	version  activeVersion
	plan     sitePlan
	dir      string
	files    storage.CloserStorage
	static   map[string]storage.CloserStorage
	services map[string]*scriptService
	ctx      context.Context
	cancel   context.CancelFunc
	mu       sync.Mutex
	open     bool
	refs     sync.WaitGroup
	once     sync.Once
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
			s.stopInstance()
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
	var running []*engine.Service
	for _, s := range v.services {
		if vm := s.retire(); vm != nil {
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
		version: activeVersion{Site: s, Root: root},
		dir:     tree, static: map[string]storage.CloserStorage{}, services: map[string]*scriptService{},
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
	fetch := engine.FetchConfig{
		Enabled: true, MaxResponseBodyBytes: 16 << 20,
		AllowedHosts: a.cfg.Scripts.AllowedHosts, BlockPrivateNetwork: !a.cfg.Scripts.AllowPrivateNetwork,
	}
	host := engine.Host{
		Owner: s.OwnerName, Repo: s.RepoName, Version: s.TarGzSHA256, Files: v.files, Storage: userFiles,
		RepoDB: a.user.Child("repo", ns, repoID), OrgDB: a.user.Child("org", ns, s.OwnerName),
		Event: a.events.Child("repo", ns, repoID), VersionEvent: a.events.Child("version", ns, repoID, s.TarGzSHA256),
		MaxBody: a.cfg.Server.MaxRequestBodyBytes, AtomicFileReplace: a.atomicFiles, Fetch: fetch, Proxy: engine.NewProxy(fetch),
	}
	if a.debug != nil {
		host.Diagnostic = func(ctx context.Context, id, trace string) {
			if id != "" && trace != "" {
				_ = a.debug.Child("script").Put(ctx, id, nil, strings.NewReader(trace), diagnosticTTL)
			}
		}
	}
	for name, sc := range v.plan.Services {
		service := &scriptService{pool: &a.scripts, ctx: life, host: host, entry: sc.Entry, alwaysOn: sc.Lifecycle == "always_on"}
		v.services[name] = service
		startup, cancel := context.WithTimeout(ctx, scriptStartTimeout)
		err := service.validate(startup)
		cancel()
		if err != nil {
			var fileError *os.PathError
			if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) || errors.As(err, &fileError) {
				return nil, err
			}
			return nil, fmt.Errorf("%w: service %s: %w", errInvalid, name, err)
		}
	}
	ok = true
	return v, nil
}

// fitsResidentsLocked checks permanent demand while the application lock is held.
func (a *App) fitsResidentsLocked(id int64, candidate *activeRelease) bool {
	pool := &a.scripts
	pool.mu.Lock()
	defer pool.mu.Unlock()
	count := len(pool.residents)
	if current := a.active[id]; current != nil {
		for _, service := range current.services {
			if _, ok := pool.residents[service]; ok {
				count--
			}
		}
	}
	if candidate.version.Default || candidate.version.Custom {
		for _, service := range candidate.services {
			if service.alwaysOn {
				count++
			}
		}
	}
	return count <= pool.maxInstances
}
