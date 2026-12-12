package app

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"time"

	"github.com/spf13/afero"
	engine "gopkg.d7z.net/gitea-pages/internal/script/goja"
)

const scriptStartTimeout = 10 * time.Second

var (
	errScriptCapacity = errors.New("script instance limit reached")
	errScriptBackoff  = errors.New("script startup is waiting to retry")
)

type scriptPool struct {
	mu           sync.Mutex
	maxInstances int
	idleTimeout  time.Duration
	instances    map[*scriptInstance]*scriptService
	residents    map[*scriptService]struct{}
	wake         chan struct{}
	validation   chan struct{}
}

// A script service describes one published route target. Its VM can be recreated
// without changing the route, release, or published configuration.
type scriptService struct {
	pool     *scriptPool
	ctx      context.Context
	host     engine.Host
	entry    string
	alwaysOn bool

	// These fields and the instance state use the pool lock.
	instance           *scriptInstance
	published, retired bool
	failures           int
	retryAt            time.Time
}

type scriptInstance struct {
	ctx                context.Context
	cancel             context.CancelFunc
	ready, done        chan struct{}
	engine             *engine.Service
	err                error
	users              int
	idleSince, started time.Time
}

func (s *scriptService) start(ctx context.Context, host engine.Host) (*engine.Service, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	source, err := afero.ReadFile(host.Files, s.entry)
	if err != nil {
		return nil, err
	}
	if err = ctx.Err(); err != nil {
		return nil, err
	}
	return engine.Start(ctx, host, s.entry, string(source))
}

func (s *scriptService) validate(ctx context.Context) error {
	select {
	case s.pool.validation <- struct{}{}:
		defer func() { <-s.pool.validation }()
	case <-ctx.Done():
		return ctx.Err()
	}
	vm, err := s.start(ctx, s.host)
	if err != nil {
		return err
	}
	vm.Close()
	vm.Wait()
	return ctx.Err()
}

func (p *scriptPool) signal() {
	select {
	case p.wake <- struct{}{}:
	default:
	}
}

func (p *scriptPool) run(ctx context.Context) {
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
		}
		if timer != nil {
			timer.Stop()
		}
		if ctx.Err() != nil {
			return
		}
	}
}

func (p *scriptPool) maintain(now time.Time) time.Time {
	p.mu.Lock()
	defer p.mu.Unlock()
	var next time.Time
	closing := 0
	for inst, service := range p.instances {
		if inst.ctx.Err() != nil {
			closing++
			continue
		}
		if inst.users != 0 || service.retired || service.alwaysOn || inst.idleSince.IsZero() {
			continue
		}
		expires := inst.idleSince.Add(p.idleTimeout)
		if !now.Before(expires) {
			inst.cancel()
			closing++
		} else if next.IsZero() || expires.Before(next) {
			next = expires
		}
	}
	for service := range p.residents {
		if service.instance != nil || service.ctx.Err() != nil {
			continue
		}
		if !now.Before(service.retryAt) {
			if len(p.instances) < p.maxInstances {
				service.startLocked()
			} else if closing == 0 {
				if victim := p.oldestIdleLocked(); victim != nil {
					victim.cancel()
					closing++
				}
			}
		} else if next.IsZero() || service.retryAt.Before(next) {
			next = service.retryAt
		}
	}
	return next
}

func (p *scriptPool) oldestIdleLocked() *scriptInstance {
	var oldest *scriptInstance
	for inst, service := range p.instances {
		if inst.ctx.Err() == nil && inst.users == 0 && !service.retired && !service.alwaysOn && !inst.idleSince.IsZero() &&
			(oldest == nil || inst.idleSince.Before(oldest.idleSince)) {
			oldest = inst
		}
	}
	return oldest
}

func (s *scriptService) startLocked() *scriptInstance {
	ctx, cancel := context.WithCancel(s.ctx)
	inst := &scriptInstance{ctx: ctx, cancel: cancel, ready: make(chan struct{}), done: make(chan struct{})}
	p := s.pool
	p.instances[inst] = s
	s.instance = inst
	go func() {
		host := s.host
		host.OnFailure = func() {
			p.mu.Lock()
			if ctx.Err() == nil {
				s.recordFailureLocked(inst, time.Now())
				cancel()
			}
			p.mu.Unlock()
		}
		startup, stop := context.WithTimeout(ctx, scriptStartTimeout)
		vm, err := s.start(startup, host)
		stop()

		p.mu.Lock()
		inst.engine, inst.err = vm, err
		if err != nil && ctx.Err() == nil {
			s.recordFailureLocked(inst, time.Now())
			slog.Warn("script startup failed", "repo", host.Repo, "entry", s.entry, "error", err)
		}
		if err == nil && ctx.Err() == nil {
			inst.started = time.Now()
			vm.Activate()
			if inst.users == 0 {
				inst.idleSince = inst.started
			}
		}
		close(inst.ready)
		p.signal()
		p.mu.Unlock()

		if vm != nil {
			<-ctx.Done()
			vm.Close()
			vm.Wait()
		}
		cancel()
		p.mu.Lock()
		delete(p.instances, inst)
		s.instance = nil
		close(inst.done)
		p.signal()
		p.mu.Unlock()
	}()
	return inst
}

func (s *scriptService) recordFailureLocked(inst *scriptInstance, now time.Time) {
	if !inst.started.IsZero() && now.Sub(inst.started) > time.Minute {
		s.failures = 0
	}
	s.failures++
	s.retryAt = now.Add(time.Second << min(s.failures-1, 6))
}

func (s *scriptService) acquire(ctx context.Context) (*scriptInstance, error) {
	p := s.pool
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		p.mu.Lock()
		if !s.published || s.retired || s.ctx.Err() != nil {
			p.mu.Unlock()
			return nil, errObsolete
		}
		if time.Now().Before(s.retryAt) {
			p.mu.Unlock()
			return nil, errScriptBackoff
		}
		inst := s.instance
		var wait <-chan struct{}
		switch {
		case inst != nil && inst.ctx.Err() != nil:
			wait = inst.done
		case inst == nil && len(p.instances) == p.maxInstances:
			for closing := range p.instances {
				if closing.ctx.Err() != nil {
					wait = closing.done
					break
				}
			}
			if wait == nil {
				idle := p.oldestIdleLocked()
				if idle == nil {
					p.mu.Unlock()
					return nil, errScriptCapacity
				}
				idle.cancel()
				wait = idle.done
			}
		default:
			if inst == nil {
				inst = s.startLocked()
			}
			inst.users++
			inst.idleSince = time.Time{}
		}
		p.mu.Unlock()
		if wait != nil {
			select {
			case <-wait:
				continue
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
		select {
		case <-inst.ready:
			if inst.err != nil {
				s.release(inst)
				return nil, inst.err
			}
			if inst.ctx.Err() != nil {
				s.release(inst)
				return nil, errObsolete
			}
			if err := ctx.Err(); err != nil {
				s.release(inst)
				return nil, err
			}
			return inst, nil
		case <-ctx.Done():
			s.release(inst)
			return nil, ctx.Err()
		}
	}
}

func (s *scriptService) release(inst *scriptInstance) {
	p := s.pool
	p.mu.Lock()
	inst.users--
	if inst.users == 0 && inst.engine != nil {
		inst.idleSince = time.Now()
		p.signal()
	}
	p.mu.Unlock()
}

func (s *scriptService) publish() {
	p := s.pool
	p.mu.Lock()
	defer p.mu.Unlock()
	s.published = true
	if s.alwaysOn {
		p.residents[s] = struct{}{}
	}
	p.signal()
}

func (s *scriptService) retire() *engine.Service {
	p := s.pool
	p.mu.Lock()
	s.retired = true
	delete(p.residents, s)
	var vm *engine.Service
	if inst := s.instance; inst != nil {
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

func (s *scriptService) stopInstance() {
	p := s.pool
	p.mu.Lock()
	inst := s.instance
	if inst != nil {
		inst.cancel()
	}
	p.mu.Unlock()
	if inst != nil {
		<-inst.done
	}
}
