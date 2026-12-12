package goja

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"

	"github.com/dop251/goja"
	"gopkg.d7z.net/gitea-pages/internal/script"
)

const internalResponseKey = "__page_internal_response__"

type webResponseState struct {
	owner      *executionScope
	status     int
	statusText string
	headers    http.Header
	body       webBody
	send       func(http.Header) error
	stream     *responseStreamState
}

func (s *instance) installResponse(vm *goja.Runtime) error {
	ctor := func(call goja.ConstructorCall) *goja.Object {
		state := &webResponseState{status: http.StatusOK, headers: make(http.Header)}
		b := s.host.Resources.Buffer()
		defer b.Release()
		body, err := bodyBytesFromValue(vm, call.Argument(0), b, s.host.Resources.Limits.MaxBufferBytes)
		if err != nil {
			panic(hostError(vm, err))
		}
		state.body.data = body
		applyResponseInit(vm, state, call.Argument(1))
		return s.newResponseObject(vm, state)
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
			panic(argumentError(vm, "%s", err))
		}
		b := s.host.Resources.Buffer()
		defer b.Release()
		if err := b.Grow(int64(len(body))); err != nil {
			panic(hostError(vm, err))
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
		return s.newResponseObject(vm, state)
	})
	_ = obj.Set("redirect", func(location string, status goja.Value) *goja.Object {
		code := http.StatusFound
		if status != nil && !goja.IsUndefined(status) {
			code = int(status.ToInteger())
		}
		switch code {
		case http.StatusMovedPermanently, http.StatusFound, http.StatusSeeOther, http.StatusTemporaryRedirect, http.StatusPermanentRedirect:
		default:
			panic(argumentError(vm, "invalid redirect status"))
		}
		state := &webResponseState{
			status:  code,
			headers: make(http.Header),
		}
		state.headers.Set("Location", location)
		return s.newResponseObject(vm, state)
	})
	return vm.Set("Response", fn)
}

func (s *instance) newResponseObject(vm *goja.Runtime, state *webResponseState) *goja.Object {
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
	state.body.attach(vm, obj, state.headers, s)
	_ = obj.Set("clone", func() *goja.Object {
		if state.stream != nil || state.send != nil {
			panic(argumentError(vm, "response stream cannot be cloned"))
		}
		if err := state.body.checkClone(); err != nil {
			panic(hostError(vm, err))
		}
		cloned := *state
		cloned.headers = state.headers.Clone()
		return s.newResponseObject(vm, &cloned)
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
		if state.status < 200 || state.status > 599 {
			panic(argumentError(vm, "invalid response status"))
		}
	}
	if next, ok := objectValue(obj, "statusText"); ok {
		state.statusText = next.String()
	}
	if next, ok := objectValue(obj, "headers"); ok {
		state.headers = headersFromValue(vm, next)
	}
}

func writeResponse(writer *script.Writer, state *webResponseState) error {
	if state.send != nil || state.stream != nil || state.body.stream != nil {
		if err := writer.BeginStream(); err != nil {
			return err
		}
	}
	if state.send != nil {
		return state.send(state.headers)
	}
	if state.status < 200 || state.status > 599 {
		return errors.New("invalid response status")
	}
	var scratch []byte
	if state.body.stream != nil {
		defer state.body.stream.Close()
		var err error
		scratch, err = writer.TransferBuffer()
		if err != nil {
			return err
		}
	}
	headers := writer.Header()
	for key, values := range state.headers {
		if key != "X-Request-Id" {
			headers[key] = append(headers[key], values...)
		}
	}
	writer.WriteHeader(state.status)
	if state.stream != nil {
		return state.stream.serve(writer)
	}
	if state.body.stream != nil {
		_, err := io.CopyBuffer(writer, state.body.stream, scratch)
		return err
	}
	if len(state.body.data) > 0 {
		n, err := writer.Write(state.body.data)
		if err == nil && n != len(state.body.data) {
			return io.ErrShortWrite
		}
		return err
	}
	return nil
}
