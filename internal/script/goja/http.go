package goja

import (
	"context"
	_ "embed"
	"net/http"

	"github.com/dop251/goja"
	"gopkg.d7z.net/gitea-pages/internal/script"
)

//go:embed http.js
var httpSource string

// Share the compiled program. Each runtime creates its own HTTP helpers.
var httpProgram = goja.MustCompile("http.js", httpSource, false)

func (s *instance) installHTTP(vm *goja.Runtime) error {
	if _, err := vm.RunProgram(httpProgram); err != nil {
		return err
	}
	if err := vm.Get("http").ToObject(vm).Set("proxy", func(request goja.Value, target string) goja.Value {
		scope := s.scopes.current
		state, ok := hostState[webRequestState](vm, request, internalRequestKey)
		if !ok || scope == nil || scope.req == nil || state.incoming != scope.req || s.host.Proxy == nil {
			panic(argumentError(vm, "proxy requires a live incoming request"))
		}
		return s.newResponseObject(vm, &webResponseState{
			owner: scope, status: http.StatusOK, headers: make(http.Header),
			send: func(headers http.Header) error {
				s.host.Proxy(scope.writer, scope.req, target, headers)
				return nil
			},
		})
	}); err != nil {
		return err
	}
	client := s.host.Fetch.Client(s.ctx)
	return vm.Set("fetch", func(resource, init goja.Value) *goja.Promise {
		scope := s.scopes.current
		if scope == nil || scope.Err() != nil || !s.active.Load() {
			return rejectedPromise(vm, script.ErrStopped)
		}
		buf := s.host.Resources.Buffer()
		state, err := requestStateFromInput(vm, resource, init, buf)
		if err != nil {
			return rejectedPromise(vm, err)
		}
		var signal context.Context
		if state.abort != nil {
			signal = state.abort.ctx
		}
		return asyncValuePromise(vm, s, buf, func() (*http.Response, error) {
			return client.Do(scope, signal, state.method, state.url, state.headers, state.body.data)
		}, func(vm *goja.Runtime, resp *http.Response) (goja.Value, error) {
			return s.newResponseObject(vm, &webResponseState{
				owner: scope, status: resp.StatusCode, headers: resp.Header.Clone(), body: webBody{stream: resp.Body, length: resp.ContentLength},
			}), nil
		})
	})
}
