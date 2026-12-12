package app

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"html/template"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/dgraph-io/badger/v4"
	"gopkg.d7z.net/gitea-pages/internal/giteasync"
	"gopkg.d7z.net/gitea-pages/internal/httpserver"
	"gopkg.d7z.net/gitea-pages/internal/script"
	"gopkg.d7z.net/gitea-pages/internal/script/goja"
	"gopkg.d7z.net/middleware/cache"
	"gopkg.d7z.net/middleware/kv"
	"gopkg.d7z.net/middleware/lock"
	"gopkg.d7z.net/middleware/queue"
	"gopkg.d7z.net/middleware/storage"
	"gopkg.d7z.net/middleware/subscribe"
)

var (
	errInvalid             = errors.New("invalid content")
	errObsolete            = errors.New("publication superseded")
	errReleaseStorageLimit = errors.New("local release storage capacity exceeded")
)

type App struct {
	closeOnce sync.Once
	releases  releaseStore

	cfg         Config
	client      *giteasync.Client
	state       kv.KV
	user        kv.KV
	files       storage.Storage
	atomicFiles bool
	events      subscribe.Subscriber
	queue       queue.CloserNamespace
	locks       lock.Locker
	debug       cache.Cache
	proxies     *httpserver.TrustedProxyPolicy
	errorPage   *template.Template
	assets      *os.Root

	mu                            sync.RWMutex
	sites                         map[int64]giteasync.Site
	records                       map[int64]record
	active                        map[int64]*activeRelease
	retired                       map[*activeRelease]struct{}
	routes                        atomic.Pointer[routeTable]
	syncState                     snapshot
	syncMu                        sync.Mutex
	wake                          chan struct{}
	blocked                       bool
	started                       bool
	registered                    bool
	resetPending                  bool
	rootRestricted, txtRestricted bool
	interrupted                   bool
	fault                         bool

	closers       []func() error
	ctx           context.Context
	cancel        context.CancelFunc
	wg            sync.WaitGroup
	scripts       *script.Pool
	staticFiles   staticCache
	preview       bool
	previewFailed bool
}

type Options struct {
	Engines             map[string]script.Engine
	Preview             bool
	EphemeralScriptData bool
	Debug               bool
}

func Open(cfg Config, options Options) (*App, error) {
	if err := cfg.prepare(options.Preview); err != nil {
		return nil, err
	}
	if options.Preview {
		cfg.Server.TrustedProxies = []string{"127.0.0.1", "::1"}
		cfg.Scripts.AllowPrivateNetwork = true
	}
	data, err := filepath.Abs(cfg.Data.Directory)
	if err != nil {
		return nil, err
	}
	cfg.Data.Directory = data
	errorPage, err := httpserver.LoadErrorPage(cfg.Server.ErrorPage)
	if err != nil {
		return nil, fmt.Errorf("server.error_page: %w", err)
	}
	proxies, err := httpserver.NewTrustedProxyPolicy(cfg.Server.TrustedProxies)
	if err != nil {
		return nil, fmt.Errorf("server.trusted_proxies: %w", err)
	}
	engines := map[string]script.Engine{"goja": goja.Engine{}}
	for name, engine := range options.Engines {
		engines[name] = engine
	}
	a := &App{
		cfg: cfg, errorPage: errorPage, proxies: proxies, preview: options.Preview,
		sites:    make(map[int64]giteasync.Site),
		records:  make(map[int64]record),
		active:   make(map[int64]*activeRelease),
		retired:  make(map[*activeRelease]struct{}),
		releases: releaseStore{pins: make(map[string]int), entries: make(map[string]storedRelease)},
		wake:     make(chan struct{}, 1),
		scripts:  script.NewPool(engines, cfg.Scripts.Limits, cfg.Scripts.MaxInstances, *cfg.Scripts.IdleTimeout),
	}
	a.ctx, a.cancel = context.WithCancel(context.Background())
	if err = a.openResources(options); err != nil {
		a.cancel()
		a.closeResources()
		return nil, err
	}
	a.wg.Go(func() { a.scripts.Run(a.ctx) })
	return a, nil
}

func (a *App) openResources(options Options) error {
	if dir := a.cfg.Server.Assets.Directory; dir != "" {
		root, err := os.OpenRoot(dir)
		if err != nil {
			return fmt.Errorf("server.assets.directory: %w", err)
		}
		a.assets = root
		a.closers = append(a.closers, root.Close)
	}
	if !a.preview {
		data, err := os.ReadFile(a.cfg.Gitea.InstanceTokenFile)
		if err != nil {
			return fmt.Errorf("gitea.instance_token_file: %w", err)
		}
		token := strings.TrimSpace(string(data))
		if token == "" {
			return errors.New("gitea.instance_token_file is empty")
		}
		a.client, err = giteasync.NewClient(a.cfg.Gitea.URL, token)
		if err != nil {
			return fmt.Errorf("gitea.url: %w", err)
		}
	}
	if err := os.MkdirAll(filepath.Join(a.cfg.Data.Directory, "releases"), 0o700); err != nil {
		return err
	}
	var err error
	state := badger.DefaultOptions(filepath.Join(a.cfg.Data.Directory, "state")).WithSyncWrites(true)
	a.state, err = a.openBadger(state, "pages-v2")
	if err != nil {
		return fmt.Errorf("open publication state: %w", err)
	}
	_, err = os.Stat(filepath.Join(a.cfg.Data.Directory, "running"))
	a.interrupted = err == nil
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	// The database lock covers all other data directories for this volume.
	staging := filepath.Join(a.cfg.Data.Directory, "staging")
	if err = os.RemoveAll(staging); err != nil {
		return err
	}
	if err = os.Mkdir(staging, 0o700); err != nil {
		return err
	}
	if err = a.loadReleaseInventory(); err != nil {
		return err
	}
	cacheConfig := a.cfg.Server.StaticCache
	content, err := cache.NewMemoryCache(cache.MemoryCacheConfig{
		MaxCapacity: cacheConfig.MaxEntries, MaxBytes: cacheConfig.MaxBytes,
		CleanupInt: max(time.Millisecond, min(cacheConfig.TTL/4, time.Minute)),
	})
	if err != nil {
		return err
	}
	a.staticFiles = staticCache{content: content, maxFileBytes: cacheConfig.MaxFileBytes, ttl: cacheConfig.TTL, fills: make(chan struct{}, 8)}
	a.closers = append(a.closers, content.Close)
	if err := a.openScriptData(options.EphemeralScriptData); err != nil {
		return err
	}
	a.locks, err = lock.NewLocker("memory://")
	if err != nil {
		return err
	}
	a.closers = append(a.closers, a.locks.Close)
	if options.Debug {
		samples, err := cache.NewMemoryCache(cache.MemoryCacheConfig{MaxCapacity: 2048, MaxBytes: 8 << 20, CleanupInt: time.Minute})
		if err != nil {
			return err
		}
		a.debug = samples
		a.closers = append(a.closers, samples.Close)
	}
	if !a.preview {
		a.queue, err = queue.NewQueueFromURL("memory://")
		if err != nil {
			return err
		}
		a.closers = append(a.closers, a.queue.Close)
		if err = a.loadState(); err != nil {
			return err
		}
	}
	// Mark the volume only after all resources have opened successfully.
	if err = writeSync(filepath.Join(a.cfg.Data.Directory, "running"), []byte("running")); err != nil {
		return err
	}
	return syncPath(a.cfg.Data.Directory)
}

func (a *App) openBadger(options badger.Options, prefix string) (kv.KV, error) {
	db, err := badger.Open(options.WithLogger(nil))
	if err != nil {
		return nil, err
	}
	a.closers = append(a.closers, db.Close)
	return kv.NewBadgerFromDB(db, prefix), nil
}

// Keep native paths intact, including Windows drive letters and URL delimiters.
func openLocalStorage(dir string) (storage.CloserStorage, error) {
	files, err := storage.NewLocalStorage(dir)
	if err != nil {
		return nil, err
	}
	local, ok := files.(storage.CloserStorage)
	if !ok {
		return nil, errors.New("local storage does not support Close")
	}
	return local, nil
}

func (a *App) openScriptData(ephemeral bool) error {
	scripts := a.cfg.Scripts
	if ephemeral {
		scripts.KVURL = cmp.Or(scripts.KVURL, "memory://")
		scripts.StorageURL = cmp.Or(scripts.StorageURL, "memory://")
	}
	root := filepath.Join(a.cfg.Data.Directory, "user")
	if scripts.KVURL == "" {
		user, err := a.openBadger(badger.DefaultOptions(filepath.Join(root, "kv")), "")
		if err != nil {
			return fmt.Errorf("open script KV: %w", err)
		}
		a.user = user
	} else {
		user, err := kv.NewKVFromURL(scripts.KVURL)
		if err != nil {
			return fmt.Errorf("scripts.kv_url: %w", err)
		}
		a.user = user
		a.closers = append(a.closers, user.Close)
	}
	var files storage.CloserStorage
	var err error
	if scripts.StorageURL == "" {
		files, err = openLocalStorage(filepath.Join(root, "files"))
		a.atomicFiles = true
	} else {
		files, err = storage.NewStorageFromURL(scripts.StorageURL)
		scheme, _, _ := strings.Cut(strings.ToLower(scripts.StorageURL), ":")
		a.atomicFiles = scheme == "local" || scheme == "storage" || scheme == "memory" || scheme == "mem"
	}
	if err != nil {
		return fmt.Errorf("scripts.storage_url: %w", err)
	}
	a.files = files
	a.closers = append(a.closers, files.Close)
	events, err := subscribe.NewSubscriberFromURL(cmp.Or(scripts.EventsURL, "memory://"))
	if err != nil {
		return fmt.Errorf("scripts.events_url: %w", err)
	}
	a.events = events
	a.closers = append(a.closers, events.Close)
	return nil
}

func (a *App) closeResources() {
	for i := len(a.closers) - 1; i >= 0; i-- {
		if err := a.closers[i](); err != nil {
			slog.Error("close resource", "error", err)
		}
	}
}

func (a *App) Close() { a.closeOnce.Do(a.close) }

func (a *App) close() {
	a.cancel()
	a.mu.Lock()
	a.started = false
	a.rebuildLocked()
	for id := range a.active {
		a.withdrawLocked(id)
	}
	a.mu.Unlock()
	a.wg.Wait()
	a.mu.RLock()
	fault := a.interrupted || a.fault || a.rootRestricted || a.txtRestricted != a.syncState.RequireTXT
	a.mu.RUnlock()
	if !fault {
		if err := os.Remove(filepath.Join(a.cfg.Data.Directory, "running")); err != nil {
			slog.Error("remove running marker", "error", err)
		} else if err := syncPath(a.cfg.Data.Directory); err != nil {
			slog.Error("sync data directory", "error", err)
		}
	}
	a.closeResources()
}
