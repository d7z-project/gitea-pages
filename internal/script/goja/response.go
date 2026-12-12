package goja

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"

	"github.com/dop251/goja"
	"github.com/dop251/goja_nodejs/eventloop"
)

const internalResponseKey = "__page_internal_response__"

type webResponseState struct {
	owner      *requestScope
	status     int
	statusText string
	headers    http.Header
	body       webBody
	upgrade    func() error
	stream     *responseStreamState
}

func installResponse(vm *goja.Runtime, loop *eventloop.EventLoop, runtime *runtimeState) error {
	ctor := func(call goja.ConstructorCall) *goja.Object {
		state := &webResponseState{status: http.StatusOK, headers: make(http.Header)}
		body, err := bodyBytesFromValue(vm, call.Argument(0))
		if err != nil {
			panic(vm.NewTypeError("%s", err))
		}
		state.body.data = body
		applyResponseInit(vm, state, call.Argument(1))
		return newResponseObject(vm, loop, runtime, state)
	}
	fn := vm.ToValue(ctor)
	obj := fn.ToObject(vm)
	_ = obj.Set("json", func(data goja.Value, init ...goja.Value) *goja.Object {
		exported := any(nil)
		if data != nil && !goja.IsUndefined(data) && !goja.IsNull(data) {
			exported = data.Export()
		}
		body, err := json.Marshal(exported)
		if err != nil {
			panic(vm.ToValue(err.Error()))
		}
		state := &webResponseState{
			status:  http.StatusOK,
			headers: make(http.Header),
			body:    webBody{data: body},
		}
		if len(init) > 0 {
			applyResponseInit(vm, state, init[0])
		}
		if state.headers.Get("Content-Type") == "" {
			state.headers.Set("Content-Type", "application/json")
		}
		return newResponseObject(vm, loop, runtime, state)
	})
	_ = obj.Set("redirect", func(location string, status ...int) *goja.Object {
		code := http.StatusFound
		if len(status) > 0 {
			code = status[0]
		}
		state := &webResponseState{
			status:  code,
			headers: make(http.Header),
		}
		state.headers.Set("Location", location)
		return newResponseObject(vm, loop, runtime, state)
	})
	return vm.Set("Response", fn)
}

func newResponseObject(vm *goja.Runtime, loop *eventloop.EventLoop, runtime *runtimeState, state *webResponseState) *goja.Object {
	if state.statusText == "" {
		state.statusText = http.StatusText(state.status)
	}
	obj := vm.NewObject()
	_ = obj.Set(internalResponseKey, state)
	_ = obj.Set("status", state.status)
	_ = obj.Set("statusText", state.statusText)
	_ = obj.Set("headers", newHeadersObject(vm, state.headers))
	_ = obj.DefineAccessorProperty("ok", vm.ToValue(func() bool {
		return state.status >= 200 && state.status < 300
	}), goja.Undefined(), goja.FLAG_FALSE, goja.FLAG_TRUE)
	state.body.attach(vm, obj, state.headers, loop, runtime)
	_ = obj.Set("clone", func() (*goja.Object, error) {
		if state.stream != nil || state.upgrade != nil {
			return nil, errors.New("response stream cannot be cloned")
		}
		if err := state.body.checkClone(); err != nil {
			return nil, err
		}
		cloned := *state
		cloned.headers = state.headers.Clone()
		return newResponseObject(vm, loop, runtime, &cloned), nil
	})
	return obj
}

func applyResponseInit(vm *goja.Runtime, state *webResponseState, value goja.Value) {
	obj, ok := valueObject(vm, value)
	if !ok {
		return
	}
	if next, ok := objectValue(obj, "status"); ok {
		state.status = int(next.ToInteger())
	}
	if next, ok := objectValue(obj, "statusText"); ok {
		state.statusText = next.String()
	}
	if next, ok := objectValue(obj, "headers"); ok {
		state.headers = headersFromValue(vm, next)
	}
}

func writeResponse(writer http.ResponseWriter, state *webResponseState) error {
	if state.upgrade != nil {
		return state.upgrade()
	}
	if state.status < 200 || state.status > 599 {
		return errors.New("invalid response status")
	}
	for key, values := range state.headers {
		for _, item := range values {
			writer.Header().Add(key, item)
		}
	}
	writer.WriteHeader(state.status)
	if state.stream != nil {
		return state.stream.serve(writer)
	}
	if state.body.stream != nil {
		defer func() { _ = state.body.stream.Close() }()
		_, err := io.Copy(writer, state.body.stream)
		return err
	}
	if len(state.body.data) > 0 {
		_, err := writer.Write(state.body.data)
		return err
	}
	return nil
}
