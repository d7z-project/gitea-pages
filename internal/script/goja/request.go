package goja

import (
	"context"
	"math"
	"net/http"
	"strings"

	"github.com/dop251/goja"
	"gopkg.d7z.net/gitea-pages/internal/httpserver"
	"gopkg.d7z.net/gitea-pages/internal/script"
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

func (s *instance) installRequest(vm *goja.Runtime) error {
	ctor := func(call goja.ConstructorCall) *goja.Object {
		b := s.host.Resources.Buffer()
		defer b.Release()
		state, err := requestStateFromInput(vm, call.Argument(0), call.Argument(1), b)
		if err != nil {
			panic(hostError(vm, err))
		}
		return s.newRequestObject(vm, state)
	}
	return vm.Set("Request", vm.ToValue(ctor))
}

func (s *instance) newRequestObject(vm *goja.Runtime, state *webRequestState) *goja.Object {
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
		info := httpserver.RequestInfoFromRequest(state.incoming)
		for _, field := range [...]struct{ name, value string }{
			{"routePath", info.RoutePath},
			{"mountPath", info.MountPath},
			{"sitePath", info.SitePath},
			{"domainType", info.DomainType},
			{"requestId", info.RequestID},
		} {
			_ = obj.DefineDataProperty(field.name, vm.ToValue(field.value), goja.FLAG_FALSE, goja.FLAG_FALSE, goja.FLAG_TRUE)
		}
	}
	state.body.attach(vm, obj, state.headers, s)
	_ = obj.Set("clone", func() *goja.Object {
		cloned, err := cloneRequestState(state)
		if err != nil {
			panic(hostError(vm, err))
		}
		return s.newRequestObject(vm, cloned)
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

func requestStateFromInput(vm *goja.Runtime, input, init goja.Value, b *script.Buffer) (*webRequestState, error) {
	if isNilish(input) {
		return nil, invalidArgument("request requires input")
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
		return nil, invalidArgument("request url is required")
	}
	initObj, ok := valueObject(vm, init)
	if !ok {
		return state, b.Grow(int64(len(state.body.data)))
	}
	if method, ok := objectString(initObj, "method"); ok {
		state.method = strings.ToUpper(method)
	}
	if value, ok := objectValue(initObj, "headers"); ok {
		state.headers = headersFromValue(vm, value)
	}
	if value, ok := objectValue(initObj, "signal"); ok {
		abort, ok := hostState[abortSignalState](vm, value, internalAbortSignalKey)
		if !ok {
			return nil, invalidArgument("invalid abort signal")
		}
		state.signal = value.ToObject(vm)
		state.abort = abort
	}

	if value, ok := objectValue(initObj, "body"); ok {
		body, err := bodyBytesFromValue(vm, value, b, math.MaxInt64)
		if err != nil {
			return nil, err
		}
		state.body = webBody{data: body}
	} else if err := b.Grow(int64(len(state.body.data))); err != nil {
		return nil, err
	}
	return state, nil
}

func (s *instance) newIncomingRequestObject(vm *goja.Runtime, scope *executionScope) *goja.Object {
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
		body.incoming = true
		body.length = req.ContentLength
	}
	context.AfterFunc(scope.Context, signalState.abort)
	return s.newRequestObject(vm, &webRequestState{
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
