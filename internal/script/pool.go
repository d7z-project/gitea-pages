package script

import (
	"context"
	"errors"
	"net/http"
	"sync"
	"time"

	"github.com/spf13/afero"
)

const startTimeout = 10 * time.Second

type Pool struct {
	limits       Limits
	usage        usage
	engines      map[string]Engine
	mu           sync.Mutex
	maxInstances int
	idleTimeout  time.Duration
	instances    map[*instance]*Service
	pending      map[*Service]struct{}
	wake         chan struct{}
	validation   chan struct{}
}

// A script service describes one published route target. Its VM can be recreated
// without changing the route, release, or published configuration.
type Service struct {
	pool   *Pool
	ctx    context.Context
	host   Host
	engine Engine
	plan   Plan
	entry  string

	// These fields and the instance state use the pool lock.
	instance           *instance
	published, retired bool
	failures           int
	retryAt            time.Time
}

type instance struct {
	ctx                context.Context
	cancel             context.CancelFunc
	ready, done        chan struct{}
	engine             Instance
	background         bool
	stopBackground     context.CancelFunc
	resources          *Resources
	released           chan struct{}
	err                error
	users              int
	idleSince, started time.Time
}

func NewPool(engines map[string]Engine, limits Limits, maxInstances int, idleTimeout time.Duration) *Pool {
	return &Pool{
		engines: engines, limits: limits, maxInstances: maxInstances, idleTimeout: idleTimeout,
		instances: make(map[*instance]*Service), pending: make(map[*Service]struct{}),
		wake: make(chan struct{}, 1), validation: make(chan struct{}, 1),
	}
}

func (p *Pool) Resources() *Resources {
	return &Resources{Limits: p.limits, total: &p.usage}
}

// Prepare validates in a separate, serialized instance. Only the plan survives.
func (p *Pool) Prepare(ctx, life context.Context, host Host, entry string) (*Service, error) {
	engine := p.engines[host.Runtime]
	if engine == nil {
		return nil, errors.New("unregistered script runtime: " + host.Runtime)
	}
	ctx, cancel := context.WithTimeout(ctx, startTimeout)
	defer cancel()
	select {
	case p.validation <- struct{}{}:
		defer func() { <-p.validation }()
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	if p.usage.pressure.Load() {
		p.usage.rejected.Add(1)
		return nil, ErrBusy
	}
	if host.Files != nil {
		host.Files = afero.NewReadOnlyFs(host.Files)
	}
	check := host
	check.Resources = p.Resources()
	check.Background = ctx
	check.Fetch.Enabled = false
	check.Proxy = nil
	if host.Storage != nil {
		check.Storage = readOnlyStorage{afero.NewReadOnlyFs(host.Storage), host.Storage}
		if host.AtomicFileReplace {
			host.Storage = atomicStorage{host.Storage}
		}
	}
	check.RepoDB.readOnly, check.OrgDB.readOnly = true, true
	check.Event, check.VersionEvent = nil, nil
	plan, err := engine.Validate(ctx, check, entry)
	if err != nil {
		return nil, err
	}
	if err = ctx.Err(); err != nil {
		return nil, err
	}
	return &Service{pool: p, ctx: life, host: host, engine: engine, plan: plan, entry: entry}, nil
}

func (p *Pool) signal() {
	select {
	case p.wake <- struct{}{}:
	default:
	}
}

func (p *Pool) Run(ctx context.Context) {
	var sample <-chan time.Time
	var mem pressureMonitor
	if mem.enabled() {
		ticker := time.NewTicker(time.Second)
		defer ticker.Stop()
		sample = ticker.C
	}
	for {
		next := p.maintain(time.Now())
		var timer *time.Timer
		var expired <-chan time.Time
		if !next.IsZero() {
			timer = time.NewTimer(time.Until(next))
			expired = timer.C
		}
		select {
		case <-ctx.Done():
		case <-p.wake:
		case <-expired:
		case <-sample:
			mem.observe(&p.usage, mem.read())
		}
		if timer != nil {
			timer.Stop()
		}
		if ctx.Err() != nil {
			return
		}
	}
}

func (p *Pool) maintain(now time.Time) time.Time {
	p.mu.Lock()
	defer p.mu.Unlock()
	var next time.Time
	for inst, service := range p.instances {
		if inst.ctx.Err() != nil || !service.evictableLocked(inst) {
			continue
		}
		expires := inst.idleSince.Add(p.idleTimeout)
		if inst.idleSince.IsZero() || p.usage.pressure.Load() || !now.Before(expires) {
			inst.cancel()
		} else if next.IsZero() || expires.Before(next) {
			next = expires
		}
	}
	if p.usage.pressure.Load() {
		return next
	}
	for service := range p.pending {
		if service.instance != nil || service.ctx.Err() != nil {
			continue
		}
		if now.Before(service.retryAt) {
			if next.IsZero() || service.retryAt.Before(next) {
				next = service.retryAt
			}
			continue
		}
		if len(p.instances) == p.maxInstances {
			// Closing or releasing a busy instance wakes the scheduler.
			p.reclaimLocked()
			break
		}
		service.startLocked()
	}
	return next
}

func (s *Service) evictableLocked(inst *instance) bool {
	return !s.retired && inst.engine != nil && !inst.background && inst.users == 0
}

// reclaimLocked returns the next slot being freed, starting an eviction
// only if no shutdown is already in progress. A nil channel means all slots are busy.
func (p *Pool) reclaimLocked() <-chan struct{} {
	var oldest *instance
	for inst, service := range p.instances {
		if inst.ctx.Err() != nil {
			return inst.done
		}
		if service.evictableLocked(inst) && (oldest == nil || inst.idleSince.Before(oldest.idleSince)) {
			oldest = inst
		}
	}
	if oldest == nil {
		return nil
	}
	oldest.cancel()
	return oldest.done
}

func (s *Service) startLocked() *instance {
	ctx, cancel := context.WithCancel(s.ctx)
	inst := &instance{ctx: ctx, cancel: cancel, ready: make(chan struct{}), done: make(chan struct{})}
	p := s.pool
	bg, stopBackground := context.WithCancel(ctx)
	inst.background, inst.stopBackground = s.plan.ActivateOnPublish, stopBackground
	inst.resources = p.Resources()
	// The first request can arrive just after the route is stored and
	// before Publish has scheduled the activation.
	s.published = true
	delete(p.pending, s)
	p.instances[inst] = s
	s.instance = inst
	go s.runInstance(bg, inst)
	return inst
}

// Engine startup, callbacks and shutdown always run outside the pool lock.
func (s *Service) runInstance(bg context.Context, inst *instance) {
	p := s.pool
	ctx, cancel := inst.ctx, inst.cancel

	host := s.host
	host.Resources = inst.resources
	host.Background = bg
	host.BackgroundDone = func() {
		p.mu.Lock()
		if s.instance == inst && inst.background {
			inst.background = false
			if inst.users == 0 && (inst.idleSince.IsZero() || time.Since(inst.idleSince) >= p.idleTimeout) {
				inst.cancel()
			}
			p.signal()
		}
		p.mu.Unlock()
	}
	host.OnFailure = func() {
		p.mu.Lock()
		if ctx.Err() == nil {
			s.recordFailureLocked(inst, time.Now())
			cancel()
		}
		p.mu.Unlock()
	}
	startup, stop := context.WithTimeout(ctx, startTimeout)
	vm, err := s.engine.Start(startup, host, s.entry)
	stop()
	if err == nil && vm == nil {
		err = errors.New("engine returned an empty instance")
	}
	if err == nil && ctx.Err() == nil {
		vm.Activate()
	}

	p.mu.Lock()
	inst.engine, inst.err = vm, err
	if ctx.Err() == nil {
		if err != nil {
			s.recordFailureLocked(inst, time.Now())
			cancel()
		} else {
			inst.started = time.Now()
		}
	}
	close(inst.ready)
	p.signal()
	p.mu.Unlock()

	if err != nil && !errors.Is(err, context.Canceled) {
		Warn("script startup failed", "repo", host.Repo, "entry", s.entry, "error", err)
	}
	if vm != nil {
		<-ctx.Done()
		vm.Close()
		vm.Wait()
	}
	cancel()
	p.mu.Lock()
	if inst.users > 0 {
		inst.released = make(chan struct{})
		p.mu.Unlock()
		<-inst.released
		p.mu.Lock()
	}
	delete(p.instances, inst)
	s.instance = nil
	close(inst.done)
	p.signal()
	p.mu.Unlock()
}

func (s *Service) recordFailureLocked(inst *instance, now time.Time) {
	if !inst.started.IsZero() && now.Sub(inst.started) > time.Minute {
		s.failures = 0
	}
	s.failures++
	s.retryAt = now.Add(time.Second << min(s.failures-1, 6))
	if inst.background && !s.retired {
		s.pool.pending[s] = struct{}{}
	}
}

// reserve joins a startup or pins a running instance. When an instance is
// shutting down, wait for its slot outside the pool lock before retrying.
func (s *Service) reserve() (*instance, <-chan struct{}, error) {
	p := s.pool
	p.mu.Lock()
	defer p.mu.Unlock()
	if s.retired || s.ctx.Err() != nil {
		return nil, nil, ErrStopped
	}
	if time.Now().Before(s.retryAt) {
		return nil, nil, ErrBusy
	}
	inst := s.instance
	if inst != nil && inst.ctx.Err() != nil {
		return nil, inst.done, nil
	}
	if inst == nil {
		if p.usage.pressure.Load() {
			return nil, nil, ErrBusy
		}
		if len(p.instances) == p.maxInstances {
			if wait := p.reclaimLocked(); wait != nil {
				return nil, wait, nil
			}
			return nil, nil, ErrBusy
		}
		inst = s.startLocked()
	}
	inst.users++
	inst.idleSince = time.Time{}
	return inst, inst.ready, nil
}

func (s *Service) acquire(ctx context.Context) (*instance, error) {
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		inst, wait, err := s.reserve()
		if err != nil {
			return nil, err
		}
		select {
		case <-wait:
			if inst == nil {
				continue
			}
			err = inst.err
			if err == nil && inst.ctx.Err() != nil {
				err = ErrStopped
			}
			if err == nil {
				err = ctx.Err()
			}
		case <-ctx.Done():
			err = ctx.Err()
		}
		if err != nil && inst != nil {
			s.release(inst)
			return nil, err
		}
		return inst, err
	}
}

func (s *Service) release(inst *instance) {
	p := s.pool
	p.mu.Lock()
	defer p.mu.Unlock()
	inst.users--
	if inst.users != 0 {
		return
	}
	if inst.released != nil {
		close(inst.released)
		return
	}
	if inst.engine == nil {
		return
	}
	inst.idleSince = time.Now()
	if s.retired || !inst.background && p.idleTimeout == 0 {
		inst.cancel()
	}
	p.signal()
}

func (s *Service) Publish() {
	p := s.pool
	p.mu.Lock()
	defer p.mu.Unlock()
	if s.published || s.retired {
		return
	}
	s.published = true
	if s.plan.ActivateOnPublish {
		p.pending[s] = struct{}{}
	}
	p.signal()
}

func (s *Service) Retire() Instance {
	p := s.pool
	p.mu.Lock()
	s.retired = true
	delete(p.pending, s)
	var vm Instance
	if inst := s.instance; inst != nil {
		inst.stopBackground()
		if inst.engine == nil || inst.users == 0 {
			inst.cancel()
		} else {
			vm = inst.engine
		}
	}
	p.signal()
	p.mu.Unlock()
	return vm
}

func (s *Service) Close() {
	p := s.pool
	p.mu.Lock()
	s.retired = true
	delete(p.pending, s)
	inst := s.instance
	if inst != nil {
		inst.cancel()
	}
	p.mu.Unlock()
	if inst != nil {
		<-inst.done
	}
}

func (s *Service) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.ContentLength > s.host.MaxBody {
		WriteError(w, r, &http.MaxBytesError{Limit: s.host.MaxBody})
		return
	}
	if r.Body != nil && r.Body != http.NoBody {
		r.Body = http.MaxBytesReader(w, r.Body, s.host.MaxBody)
	}
	ctx, cancel := context.WithTimeout(r.Context(), startTimeout)
	inst, err := s.acquire(ctx)
	cancel()
	if err != nil {
		s.pool.usage.rejected.Add(1)
		if Code(err) != "TIMEOUT" {
			err = ErrBusy
		}
		WriteError(w, r, err)
		return
	}
	defer s.release(inst)
	if r.Context().Err() == nil {
		inst.resources.ServeHTTP(inst.engine, w, r)
	}
}
