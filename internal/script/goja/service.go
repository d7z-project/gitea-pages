package goja

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/dop251/goja"
	"github.com/dop251/goja_nodejs/buffer"
	"github.com/dop251/goja_nodejs/console"
	"github.com/dop251/goja_nodejs/eventloop"
	"github.com/dop251/goja_nodejs/require"
	"github.com/dop251/goja_nodejs/url"
	"github.com/spf13/afero"
	"gopkg.d7z.net/gitea-pages/internal/httpserver"
	"gopkg.d7z.net/middleware/kv"
	"gopkg.d7z.net/middleware/storage"
	"gopkg.d7z.net/middleware/subscribe"
)

var (
	errMissingHandler = errors.New("missing handler registration; call serve(handler)")
	errInvalidHandler = errors.New("handler must be a function or an object with fetch(request)")
)

type FetchConfig struct {
	Enabled              bool
	MaxResponseBodyBytes int64
	AllowedHosts         []string
	BlockPrivateNetwork  bool
}

type Host struct {
	Owner, Repo, Version string
	Files, Storage       storage.Storage
	RepoDB, OrgDB        kv.KV
	Event, VersionEvent  subscribe.Subscriber
	MaxBody              int64
	AtomicFileReplace    bool
	Fetch                FetchConfig
	Proxy                func(http.ResponseWriter, *http.Request, string)
	// OnFailure marks the service unavailable after an execution failure.
	OnFailure  func()
	Diagnostic func(context.Context, string, string)
}

type requestScope struct {
	context.Context
	closers             *closerGroup
	req                 *http.Request
	writer              *httpserver.WrittenResponseWriter
	event, versionEvent eventSubscriptions
	ready               chan handlerResult
	streams             []*responseStreamState
	upgraded            bool
	logs                bytes.Buffer
	logMu               sync.Mutex
	timers              map[*goja.Object]func()
}

type Service struct {
	host           Host
	loop           *eventloop.EventLoop
	runtime        *runtimeState
	vm             atomic.Pointer[goja.Runtime]
	ctx            context.Context
	cancel         context.CancelFunc
	background     context.Context
	stopBackground context.CancelFunc
	scope          *requestScope
	active         atomic.Bool
	closeOnce      sync.Once
	stopped        chan struct{}
	slots          chan struct{}
	handler        goja.Callable
	receiver       goja.Value
	onActivate     goja.Callable
}

type asyncScopes struct {
	runtime *runtimeState
	resumed *requestScope
}

func (s *asyncScopes) Grab() any { return s.runtime.current }
func (s *asyncScopes) Resumed(value any) {
	s.resumed = s.runtime.current
	s.runtime.current, _ = value.(*requestScope)
}
func (s *asyncScopes) Exited() { s.runtime.current = s.resumed; s.resumed = nil }

func Start(ctx context.Context, host Host, filename, source string) (*Service, error) {
	program, err := goja.Compile(filename, source, false)
	if err != nil {
		return nil, err
	}
	life, cancel := context.WithCancel(context.Background())
	bg, stop := context.WithCancel(life)
	registry := require.NewRegistry(require.WithLoader(func(name string) ([]byte, error) {
		data, err := afero.ReadFile(host.Files, name)
		if err != nil {
			return nil, require.ModuleFileDoesNotExistError
		}
		return data, nil
	}))
	s := &Service{host: host, runtime: &runtimeState{limit: make(chan struct{}, 256)}, ctx: life, cancel: cancel, background: bg, stopBackground: stop, slots: make(chan struct{}, 64), stopped: make(chan struct{})}
	registry.RegisterNativeModule("console", console.RequireWithPrinter(scriptConsole{s: s}))
	s.loop = eventloop.NewEventLoop(eventloop.EnableConsole(true), eventloop.WithRegistry(registry))
	s.scope = &requestScope{Context: bg, closers: &closerGroup{}}
	s.runtime.execute = s.run
	s.loop.Start()
	done := make(chan error, 1)
	s.loop.RunOnLoop(func(vm *goja.Runtime) {
		s.vm.Store(vm)
		vm.SetMaxCallStackSize(1024)
		vm.SetAsyncContextTracker(&asyncScopes{runtime: s.runtime})
		s.run(s.scope, func() {
			defer func() {
				if fault := recover(); fault != nil {
					done <- fmt.Errorf("script initialization panic: %v", fault)
				}
			}()
			done <- s.initialize(vm, program)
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

type scriptConsole struct{ s *Service }

func (c scriptConsole) Log(text string)   { c.emit("log", text) }
func (c scriptConsole) Warn(text string)  { c.emit("warn", text) }
func (c scriptConsole) Error(text string) { c.emit("error", text) }
func (c scriptConsole) emit(level, text string) {
	if c.s.host.Diagnostic == nil {
		return
	}
	scope := c.s.runtime.current
	if scope == nil || scope.req == nil {
		slog.Debug("script console", "repo", c.s.host.Repo, "level", level, "message", text[:min(len(text), 1024)])
		return
	}
	scope.capture(level + ": " + text)
}

func (r *requestScope) capture(text string) {
	r.logMu.Lock()
	defer r.logMu.Unlock()
	left := 4096 - r.logs.Len()
	if left > 1 {
		r.logs.WriteString(text[:min(len(text), left-1)])
		r.logs.WriteByte('\n')
	}
}

func (s *Service) initialize(vm *goja.Runtime, program *goja.Program) error {
	buffer.Enable(vm)
	url.Enable(vm)
	if err := errors.Join(
		installHeaders(vm),
		installRequest(vm, s.loop, s.runtime),
		installResponse(vm, s.loop, s.runtime),
		installTextCodecs(vm),
		installAbortPrimitives(vm),
		installFrameworkHelpers(vm),
		installResponseStream(vm, s.loop, s.runtime),
		installWebSocket(vm, s.loop, s.runtime),
		s.installFetch(vm),
		installHostGlobals(s, vm),
	); err != nil {
		return err
	}
	if err := vm.Set("serve", func(value goja.Value) error {
		if s.handler != nil || s.active.Load() {
			return errors.New("serve may be registered only once")
		}
		var err error
		s.handler, s.receiver, err = resolveHandler(vm, value)
		return err
	}); err != nil {
		return err
	}
	if err := s.installTimers(vm); err != nil {
		return err
	}
	if err := vm.Get("http").ToObject(vm).Set("proxy", func(request goja.Value, target string) (goja.Value, error) {
		scope := s.runtime.current
		state, ok := hostState[webRequestState](vm, request, internalRequestKey)
		if !ok || scope == nil || scope.req == nil || state.incoming != scope.req || s.host.Proxy == nil {
			return nil, errors.New("proxy requires a live incoming request")
		}
		return newResponseObject(vm, s.loop, s.runtime, &webResponseState{
			owner: scope, status: http.StatusOK, headers: make(http.Header),
			upgrade: func() error {
				s.host.Proxy(scope.writer, scope.req, target)
				return nil
			},
		}), nil
	}); err != nil {
		return err
	}
	_, err := vm.RunProgram(program)
	if err == nil && s.handler == nil {
		err = errMissingHandler
	}
	return err
}

func (s *Service) run(scope *requestScope, fn func()) {
	previous := s.runtime.current
	s.runtime.current = scope
	defer func() { s.runtime.current = previous }()
	defer func() {
		if fault := recover(); fault != nil {
			slog.Error("script VM failed", "repo", s.host.Repo, "error", fault)
			if scope != nil && scope.req != nil {
				scope.reject(errors.New("script VM failed"))
			}
			s.fail()
		}
	}()
	if vm := s.vm.Load(); vm != nil {
		interrupted := make(chan struct{})
		timer := time.AfterFunc(2*time.Second, func() { vm.Interrupt("script execution limit"); close(interrupted) })
		defer func() {
			if !timer.Stop() {
				<-interrupted
				vm.ClearInterrupt()
				if s.active.Load() {
					s.fail()
				}
			}
		}()
	}
	fn()
}

func (s *Service) Activate() {
	if !s.active.CompareAndSwap(false, true) {
		return
	}
	s.loop.RunOnLoop(func(vm *goja.Runtime) {
		if s.onActivate == nil {
			return
		}
		s.run(s.scope, func() {
			signal, signalState := newAbortSignal(vm)
			context.AfterFunc(s.background, signalState.abort)
			result, err := s.onActivate(goja.Undefined(), signal)
			if err != nil {
				slog.Error("activation failed", "error", err)
				s.fail()
				return
			}
			if isPromise(result) {
				settlePromise(vm, result, func(goja.Value) {}, func(err error) { slog.Error("activation failed", "error", err); s.fail() })
			}
		})
	})
}

func (s *Service) fail() {
	if s.host.OnFailure != nil {
		s.host.OnFailure()
	}
	s.Close()
}

func (s *Service) Drain() {
	s.stopBackground()
	if s.scope != nil {
		_ = s.scope.closers.Close()
	}
}

func (s *Service) Close() {
	s.closeOnce.Do(func() {
		s.active.Store(false)
		s.cancel()
		s.Drain()
		s.runtime.beginClosing()
		if vm := s.vm.Load(); vm != nil {
			vm.Interrupt("service stopped")
		}
		go func() {
			s.loop.Terminate()
			s.runtime.tasks.Wait()
			close(s.stopped)
		}()
	})
}

// Wait waits until the VM and its asynchronous host calls have stopped.
func (s *Service) Wait() { <-s.stopped }

func (s *Service) ServeHTTP(writer http.ResponseWriter, r *http.Request) {
	if !s.active.Load() {
		httpserver.Error(writer, r, "service unavailable", http.StatusServiceUnavailable)
		return
	}
	select {
	case s.slots <- struct{}{}:
		defer func() { <-s.slots }()
	default:
		writer.Header().Set("Retry-After", "1")
		httpserver.Error(writer, r, "service busy", http.StatusServiceUnavailable)
		return
	}
	ctx, cancel := context.WithCancel(r.Context())
	w := &httpserver.WrittenResponseWriter{ResponseWriter: writer}
	stopService := context.AfterFunc(s.ctx, cancel)
	defer stopService()
	scope := &requestScope{Context: ctx, closers: &closerGroup{}, req: r, writer: w, ready: make(chan handlerResult, 1)}
	defer func() {
		cancel()
		_ = scope.closers.Close()
		if s.host.Diagnostic != nil {
			scope.logMu.Lock()
			text := scope.logs.String()
			scope.logMu.Unlock()
			s.host.Diagnostic(context.WithoutCancel(r.Context()), r.Header.Get("X-Request-ID"), text)
		}
	}()
	s.loop.RunOnLoop(func(vm *goja.Runtime) {
		if ctx.Err() == nil {
			s.run(scope, func() { s.dispatch(vm, scope) })
		}
	})
	timer := time.NewTimer(15 * time.Second)
	defer timer.Stop()
	select {
	case result := <-scope.ready:
		err := result.err
		if err == nil {
			err = writeResponse(w, result.response)
		}
		if err == nil || r.Context().Err() != nil {
			return
		}
		slog.Warn("script request failed", "request", r.Header.Get("X-Request-ID"))
		if w.IsWritten() {
			panic(http.ErrAbortHandler)
		}
		status := http.StatusInternalServerError
		var tooLarge *http.MaxBytesError
		var interrupted *goja.InterruptedError
		switch {
		case errors.As(err, &tooLarge), strings.Contains(err.Error(), "http: request body too large"):
			status = http.StatusRequestEntityTooLarge
		case errors.As(err, &interrupted):
			status = http.StatusGatewayTimeout
		}
		httpserver.Error(w, r, http.StatusText(status), status)
	case <-ctx.Done():
		if r.Context().Err() == nil {
			httpserver.Error(w, r, "service unavailable", http.StatusServiceUnavailable)
		}
	case <-timer.C:
		httpserver.Error(w, r, "script timeout", http.StatusGatewayTimeout)
	}
}

// dispatch runs on the VM thread. Only the HTTP goroutine writes the result.
func (s *Service) dispatch(vm *goja.Runtime, scope *requestScope) {
	request := newIncomingRequestObject(vm, s.loop, s.runtime, scope)
	result, err := s.handler(s.receiver, request)
	if err != nil {
		scope.reject(err)
		return
	}
	complete := func(value goja.Value) {
		state, ok := hostState[webResponseState](vm, value, internalResponseKey)
		if !ok {
			scope.reject(errors.New("handler must return Response"))
			return
		}
		if state.owner != nil && state.owner != scope {
			scope.reject(errors.New("response belongs to another request"))
			return
		}
		if err := state.body.claim(); err != nil {
			scope.reject(err)
			return
		}
		for _, stream := range scope.streams {
			if stream == state.stream {
				stream.selected = true
			} else {
				stream.cancel()
			}
		}
		scope.streams = nil
		prepared := *state
		prepared.headers = state.headers.Clone()
		select {
		case scope.ready <- handlerResult{response: &prepared}:
		default:
		}
	}
	if isPromise(result) {
		settlePromise(vm, result, complete, scope.reject)
	} else {
		complete(result)
	}
}

type handlerResult struct {
	response *webResponseState
	err      error
}

func (r *requestScope) reject(err error) {
	r.capture(err.Error())
	select {
	case r.ready <- handlerResult{err: err}:
	default:
	}
}

var promiseType = reflect.TypeFor[*goja.Promise]()

func isPromise(value goja.Value) bool {
	return !isNilish(value) && value.ExportType() == promiseType
}

func settlePromise(vm *goja.Runtime, value goja.Value, resolve func(goja.Value), reject func(error)) {
	then, ok := goja.AssertFunction(value.ToObject(vm).Get("then"))
	if !ok {
		reject(errors.New("invalid promise"))
		return
	}
	_, err := then(value, vm.ToValue(resolve), vm.ToValue(func(reason goja.Value) { reject(errors.New(reason.String())) }))
	if err != nil {
		reject(err)
	}
}
