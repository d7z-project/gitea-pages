package goja

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	"github.com/dop251/goja"
	"github.com/dop251/goja_nodejs/buffer"
	"github.com/dop251/goja_nodejs/console"
	"github.com/dop251/goja_nodejs/eventloop"
	"github.com/dop251/goja_nodejs/require"
	"github.com/dop251/goja_nodejs/url"
	"gopkg.d7z.net/gitea-pages/internal/script"
)

type executionScope struct {
	context.Context
	closers             closerGroup
	req                 *http.Request
	writer              *script.Writer
	event, versionEvent script.Subscriptions
	ready               chan handlerResult
	streams             []*responseStreamState
	upgraded            bool
	logs                bytes.Buffer
	logMu               sync.Mutex
	pending             int
	timers              map[*goja.Object]func()
}

func (r *executionScope) idle() bool {
	return r.Err() == nil && r.pending == 0 && len(r.timers) == 0
}

type instance struct {
	host           script.Host
	loop           *eventloop.EventLoop
	active         atomic.Bool
	scopes         asyncScopes
	vm             atomic.Pointer[goja.Runtime]
	ctx            context.Context
	cancel         context.CancelFunc
	stopBackground context.CancelFunc
	activation     *executionScope
	closeOnce      sync.Once
	stopped        chan struct{}
	// Accessed only by the event loop.
	initialized     bool
	watchBackground bool
	handler         goja.Callable
	receiver        goja.Value
	onActivate      goja.Callable
}

type Engine struct{}

const (
	maxModuleBytes = 4 << 20
	maxSourceBytes = 64 << 20
)

func (Engine) Validate(ctx context.Context, host script.Host, entry string) (script.Plan, error) {
	s, err := loadEntry(ctx, host, entry)
	if err != nil {
		return script.Plan{}, err
	}
	s.Close()
	s.Wait()
	return script.Plan{ActivateOnPublish: s.onActivate != nil}, nil
}

func (Engine) Start(ctx context.Context, host script.Host, entry string) (script.Instance, error) {
	s, err := loadEntry(ctx, host, entry)
	if err != nil {
		return nil, err
	}
	return s, nil
}

func loadEntry(ctx context.Context, host script.Host, entry string) (*instance, error) {
	b := host.Resources.SourceBuffer(maxModuleBytes)
	defer b.Release()
	source, err := b.ReadFile(host.Files, entry)
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", entry, err)
	}
	return startInstance(ctx, host, entry, string(source))
}

func startInstance(ctx context.Context, host script.Host, filename, source string) (*instance, error) {
	program, err := goja.Compile(filename, source, false)
	if err != nil {
		return nil, err
	}
	life, cancel := context.WithCancel(context.Background())
	bg, stop := context.WithCancel(host.Background)
	remaining := int64(maxSourceBytes - len(source))
	registry := require.NewRegistry(require.WithLoader(func(name string) ([]byte, error) {
		b := host.Resources.SourceBuffer(min(maxModuleBytes, remaining))
		defer b.Release()
		data, err := b.ReadFile(host.Files, name)
		if errors.Is(err, fs.ErrNotExist) || errors.Is(err, fs.ErrInvalid) {
			return nil, require.ModuleFileDoesNotExistError
		}
		if err != nil {
			return nil, err
		}
		remaining -= int64(len(data))
		return data, nil
	}))
	s := &instance{
		host: host,
		ctx:  life, cancel: cancel, stopBackground: stop, stopped: make(chan struct{}),
	}
	registry.RegisterNativeModule("console", console.RequireWithPrinter(scriptConsole{s: s}))
	s.loop = eventloop.NewEventLoop(eventloop.EnableConsole(true), eventloop.WithRegistry(registry))
	s.activation = &executionScope{Context: bg}
	s.loop.Start()
	done := make(chan error, 1)
	s.loop.RunOnLoop(func(vm *goja.Runtime) {
		s.vm.Store(vm)
		vm.SetMaxCallStackSize(1024)
		vm.SetAsyncContextTracker(&s.scopes)
		s.run(s.activation, func() {
			defer func() {
				if fault := recover(); fault != nil {
					done <- fmt.Errorf("script initialization panic: %v", fault)
				}
			}()
			err := s.initialize(vm, program)
			s.initialized = true
			done <- err
		})
	})
	select {
	case err = <-done:
	case <-ctx.Done():
		err = ctx.Err()
	}
	if err != nil {
		s.Close()
		s.Wait()
		return nil, err
	}
	return s, nil
}

type scriptConsole struct{ s *instance }

func (c scriptConsole) Log(text string)   { c.emit("log", text) }
func (c scriptConsole) Warn(text string)  { c.emit("warn", text) }
func (c scriptConsole) Error(text string) { c.emit("error", text) }
func (c scriptConsole) emit(level, text string) {
	if c.s.host.Diagnostic == nil {
		return
	}
	scope := c.s.scopes.current
	if scope == nil || scope.req == nil {
		slog.Debug("script console", "repo", c.s.host.Repo, "level", level, "message", text[:min(len(text), 1024)])
		return
	}
	scope.capture(level + ": " + text)
}

func (r *executionScope) capture(text string) {
	r.logMu.Lock()
	defer r.logMu.Unlock()
	left := 4096 - r.logs.Len()
	if left > 1 {
		r.logs.WriteString(text[:min(len(text), left-1)])
		r.logs.WriteByte('\n')
	}
}

func (s *instance) initialize(vm *goja.Runtime, program *goja.Program) error {
	buffer.Enable(vm)
	url.Enable(vm)
	if err := errors.Join(
		installHeaders(vm),
		s.installRequest(vm),
		s.installResponse(vm),
		s.installTextCodecs(vm),
		installAbortPrimitives(vm),
		s.installResponseStream(vm),
		s.installWebSocket(vm),
		s.installHTTP(vm),
		s.installTimers(vm),
		s.installPage(vm),
		s.installFiles(vm),
		s.installKV(vm),
		s.installEvents(vm),
	); err != nil {
		return err
	}
	if err := vm.Set("serve", func(value goja.Value) error {
		if s.handler != nil || s.initialized {
			return errors.New("serve may be registered only once")
		}
		if handler, ok := goja.AssertFunction(value); ok {
			s.handler, s.receiver = handler, goja.Undefined()
			return nil
		}
		if obj, ok := value.(*goja.Object); ok {
			if handler, ok := goja.AssertFunction(obj.Get("fetch")); ok {
				s.handler, s.receiver = handler, obj
				return nil
			}
		}
		panic(argumentError(vm, "handler must be a function or an object with fetch(request)"))
	}); err != nil {
		return err
	}
	_, err := vm.RunProgram(program)
	if err == nil && s.handler == nil {
		err = errors.New("missing handler registration: call serve(handler)")
	}
	return scriptError(vm, err)
}

func (s *instance) run(scope *executionScope, fn func()) {
	previous := s.scopes.current
	s.scopes.current = scope
	defer func() {
		s.scopes.current = previous
		// Check after this turn's Promise reactions have run, including those
		// queued by a timer or another scope clearing the last timer.
		if !s.watchBackground || !s.activation.idle() {
			return
		}
		s.watchBackground = false
		s.loop.RunOnLoop(func(*goja.Runtime) {
			if !s.activation.idle() {
				s.watchBackground = true
				return
			}
			s.Drain()
			if s.host.BackgroundDone != nil {
				s.host.BackgroundDone()
			}
		})
	}()
	defer func() {
		if fault := recover(); fault != nil {
			script.Warn("script VM failed", "repo", s.host.Repo, "error", fault)
			if scope != nil && scope.req != nil {
				scope.reject(errors.New("script VM failed"))
			}
			s.fail()
		}
	}()
	if vm := s.vm.Load(); vm != nil {
		interrupted := make(chan struct{})
		timer := time.AfterFunc(2*time.Second, func() { vm.Interrupt(script.ErrTimeout); close(interrupted) })
		defer func() {
			if !timer.Stop() {
				<-interrupted
				vm.ClearInterrupt()
				if s.active.Load() {
					if scope != nil && scope.req != nil {
						scope.reject(script.ErrTimeout)
					}
					s.fail()
				}
			}
		}()
	}
	fn()
}

func (s *instance) Activate() {
	if !s.active.CompareAndSwap(false, true) {
		return
	}
	s.loop.RunOnLoop(func(vm *goja.Runtime) {
		if s.activation.Err() != nil {
			return
		}
		s.watchBackground = true
		s.run(s.activation, func() {
			if s.onActivate == nil {
				return
			}
			signal, signalState := newAbortSignal(vm)
			context.AfterFunc(s.activation, signalState.abort)
			failed := func(err error) {
				if s.activation.Err() == nil {
					script.Warn("activation failed", "repo", s.host.Repo, "error", err)
					s.fail()
				}
			}
			result, err := s.onActivate(goja.Undefined(), signal)
			if err != nil {
				failed(scriptError(vm, err))
			} else if isPromise(result) {
				settlePromise(vm, result, func(goja.Value) {}, failed)
			}
		})
	})
}

func (s *instance) fail() {
	if s.host.OnFailure != nil {
		s.host.OnFailure()
	}
	s.Close()
}

func (s *instance) Drain() {
	s.stopBackground()
	s.activation.closers.closeAll()
}

func (s *instance) Close() {
	s.closeOnce.Do(func() {
		s.active.Store(false)
		s.cancel()
		s.Drain()
		s.host.Resources.Stop()
		if vm := s.vm.Load(); vm != nil {
			vm.Interrupt(script.ErrStopped)
		}
		go func() {
			s.loop.Terminate()
			s.host.Resources.Wait()
			close(s.stopped)
		}()
	})
}

// Wait waits until the VM and its asynchronous host calls have stopped.
func (s *instance) Wait() { <-s.stopped }

func (r *executionScope) invokeCallback(vm *goja.Runtime, name string, fn goja.Callable, this goja.Value, args ...goja.Value) {
	report := func(err error) {
		if r.Err() != nil {
			return
		}
		r.capture(name + ": " + err.Error())
		script.Warn("script callback failed", "callback", name)
	}
	result, err := fn(this, args...)
	if err != nil {
		report(scriptError(vm, err))
	} else if isPromise(result) {
		settlePromise(vm, result, func(goja.Value) {}, report)
	}
}
