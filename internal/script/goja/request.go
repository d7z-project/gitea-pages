package goja

import (
	"context"
	"errors"
	"net/http"
	"strings"

	"github.com/dop251/goja"
	"github.com/dop251/goja_nodejs/eventloop"
	"gopkg.d7z.net/gitea-pages/internal/httpserver"
)

const internalRequestKey = "__page_internal_request__"

type webRequestState struct {
	incoming *http.Request
	method   string
	url      string
	remoteIP string
	headers  http.Header
	body     webBody
	signal   *goja.Object
	abort    *abortSignalState
}

func installRequest(vm *goja.Runtime, loop *eventloop.EventLoop, runtime *runtimeState) error {
	ctor := func(call goja.ConstructorCall) *goja.Object {
		state, err := requestStateFromInput(vm, call.Argument(0), call.Argument(1))
		if err != nil {
			panic(vm.NewTypeError("%s", err))
		}
		return newRequestObject(vm, loop, runtime, state)
	}
	return vm.Set("Request", vm.ToValue(ctor))
}

func newRequestObject(vm *goja.Runtime, loop *eventloop.EventLoop, runtime *runtimeState, state *webRequestState) *goja.Object {
	if state.signal == nil {
		state.signal, state.abort = newAbortSignal(vm)
	}
	obj := vm.NewObject()
	_ = obj.Set(internalRequestKey, state)
	_ = obj.Set("method", state.method)
	_ = obj.Set("url", state.url)
	_ = obj.Set("headers", newHeadersObject(vm, state.headers))
	_ = obj.Set("signal", state.signal)
	_ = obj.Set("ip", state.remoteIP)
	_ = obj.Set("RemoteIP", state.remoteIP)
	if state.incoming != nil {
		_ = obj.DefineDataProperty("routePath", vm.ToValue(state.incoming.Header.Get("X-Pages-Route")), goja.FLAG_FALSE, goja.FLAG_FALSE, goja.FLAG_TRUE)
		_ = obj.DefineDataProperty("mountPath", vm.ToValue(state.incoming.Header.Get("X-Pages-Mount")), goja.FLAG_FALSE, goja.FLAG_FALSE, goja.FLAG_TRUE)
	}
	state.body.attach(vm, obj, state.headers, loop, runtime)
	_ = obj.Set("clone", func() (*goja.Object, error) {
		cloned, err := cloneRequestState(state)
		if err != nil {
			return nil, err
		}
		return newRequestObject(vm, loop, runtime, cloned), nil
	})
	return obj
}

func cloneRequestState(current *webRequestState) (*webRequestState, error) {
	if err := current.body.checkClone(); err != nil {
		return nil, err
	}
	cloned := *current
	cloned.headers = current.headers.Clone()
	return &cloned, nil
}

func requestStateFromInput(vm *goja.Runtime, input, init goja.Value) (*webRequestState, error) {
	if isNilish(input) {
		return nil, errors.New("request requires input")
	}
	var state *webRequestState
	if current, ok := hostState[webRequestState](vm, input, internalRequestKey); ok {
		var err error
		state, err = cloneRequestState(current)
		if err != nil {
			return nil, err
		}
	} else {
		state = &webRequestState{url: input.String(), method: http.MethodGet, headers: make(http.Header)}
	}
	if state.url == "" {
		return nil, errors.New("request url is required")
	}
	initObj, ok := valueObject(vm, init)
	if !ok {
		return state, nil
	}
	if method, ok := objectString(initObj, "method"); ok {
		state.method = strings.ToUpper(method)
	}
	if value, ok := objectValue(initObj, "headers"); ok {
		state.headers = headersFromValue(vm, value)
	}
	if value, ok := objectValue(initObj, "body"); ok {
		body, err := bodyBytesFromValue(vm, value)
		if err != nil {
			return nil, err
		}
		state.body = webBody{data: body}
	}
	if value, ok := objectValue(initObj, "signal"); ok {
		abort, ok := hostState[abortSignalState](vm, value, internalAbortSignalKey)
		if !ok {
			return nil, errInvalidAbortSignal
		}
		state.signal = value.ToObject(vm)
		state.abort = abort
	}

	return state, nil
}

func newIncomingRequestObject(vm *goja.Runtime, loop *eventloop.EventLoop, runtime *runtimeState, scope *requestScope) *goja.Object {
	req := scope.req
	info := httpserver.RequestInfoFromRequest(req)
	url := *req.URL
	if !url.IsAbs() {
		url.Scheme, url.Host = info.Scheme, req.Host
	}
	signal, signalState := newAbortSignal(vm)
	var body webBody
	if req.Body != nil && req.Body != http.NoBody {
		scope.closers.AddCloser(req.Body.Close)
		body.stream = req.Body
	}
	context.AfterFunc(scope.Context, signalState.abort)
	return newRequestObject(vm, loop, runtime, &webRequestState{
		incoming: req,
		method:   req.Method,
		url:      url.String(),
		remoteIP: info.ClientIP,
		headers:  req.Header.Clone(),
		body:     body,
		signal:   signal,
		abort:    signalState,
	})
}
