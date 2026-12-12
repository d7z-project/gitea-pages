package goja

import (
	"context"
	"errors"
	"net/http"
	"time"

	"github.com/dop251/goja"
	"gopkg.d7z.net/gitea-pages/internal/script"
)

func (s *instance) Serve(w *script.Writer, r *http.Request) {
	if !s.active.Load() {
		script.WriteError(w, r, script.ErrStopped)
		return
	}
	ctx, cancel := context.WithCancel(r.Context())
	stopService := context.AfterFunc(s.ctx, cancel)
	defer stopService()
	scope := &executionScope{Context: ctx, req: r.WithContext(ctx), writer: w, ready: make(chan handlerResult, 1)}
	defer func() {
		cancel()
		scope.closers.closeAll()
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
		script.Warn("script request failed", "request", r.Header.Get("X-Request-ID"), "code", script.Code(err))
		if w.IsWritten() {
			panic(http.ErrAbortHandler)
		}
		script.WriteError(w, r, err)
	case <-ctx.Done():
		// The watchdog may have delivered the execution error just before
		// closing this instance. Prefer it over the generic shutdown status.
		select {
		case result := <-scope.ready:
			if result.err != nil {
				script.WriteError(w, r, result.err)
				return
			}
		default:
		}
		script.WriteError(w, r, script.ErrStopped)
	case <-timer.C:
		script.WriteError(w, r, script.ErrTimeout)
	}
}

// dispatch runs on the VM thread. Only the HTTP goroutine writes the result.
func (s *instance) dispatch(vm *goja.Runtime, scope *executionScope) {
	request := s.newIncomingRequestObject(vm, scope)
	result, err := s.handler(s.receiver, request)
	if err != nil {
		scope.reject(scriptError(vm, err))
		return
	}
	complete := func(value goja.Value) {
		var state *webResponseState
		if ex := vm.Try(func() { state, _ = hostState[webResponseState](vm, value, internalResponseKey) }); ex != nil {
			scope.reject(scriptError(vm, ex))
			return
		}
		if state == nil {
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
				_ = stream.discard()
			}
		}
		scope.streams = nil
		if len(state.body.data) > 0 {
			b := s.host.Resources.Buffer()
			if err := b.Grow(int64(len(state.body.data))); err != nil {
				scope.reject(err)
				return
			}
			scope.closers.AddCloser(func() error { b.Release(); return nil })
		}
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

func (r *executionScope) reject(err error) {
	r.capture(err.Error())
	select {
	case r.ready <- handlerResult{err: err}:
	default:
	}
}
