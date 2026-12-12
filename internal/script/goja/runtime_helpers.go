package goja

import (
	"context"
	"errors"
	"fmt"
	"reflect"

	"github.com/dop251/goja"
	"gopkg.d7z.net/gitea-pages/internal/script"
)

const internalAbortSignalKey = "__page_internal_abort_signal__"

func invalidArgument(message string) error { return fmt.Errorf("%w: %s", script.ErrInvalid, message) }

type abortSignalState struct {
	ctx   context.Context
	abort context.CancelFunc
}

func isNilish(value goja.Value) bool {
	return value == nil || goja.IsUndefined(value) || goja.IsNull(value)
}

func valueObject(vm *goja.Runtime, value goja.Value) (*goja.Object, bool) {
	if isNilish(value) {
		return nil, false
	}
	return value.ToObject(vm), true
}

func optionsObject(value goja.Value) (*goja.Object, error) {
	if isNilish(value) {
		return nil, nil
	}
	obj, ok := value.(*goja.Object)
	if !ok {
		return nil, invalidArgument("expected an options object")
	}
	return obj, nil
}

func objectValue(obj *goja.Object, key string) (goja.Value, bool) {
	if obj == nil {
		return nil, false
	}
	value := obj.Get(key)
	if isNilish(value) {
		return nil, false
	}
	return value, true
}

// hostState looks up the Go value attached by a host object constructor.
func hostState[T any](vm *goja.Runtime, value goja.Value, key string) (*T, bool) {
	obj, ok := valueObject(vm, value)
	if !ok {
		return nil, false
	}
	internal, ok := objectValue(obj, key)
	if !ok {
		return nil, false
	}
	state, ok := internal.Export().(*T)
	return state, ok
}

func objectString(obj *goja.Object, key string) (string, bool) {
	value, ok := objectValue(obj, key)
	if !ok {
		return "", false
	}
	return value.String(), true
}

func objectInt64(obj *goja.Object, key string) (int64, bool) {
	value, ok := objectValue(obj, key)
	if !ok {
		return 0, false
	}
	return value.ToInteger(), true
}

func objectBool(obj *goja.Object, key string) (bool, bool) {
	value, ok := objectValue(obj, key)
	if !ok {
		return false, false
	}
	return value.ToBoolean(), true
}

func requireCallback(vm *goja.Runtime, name string, value goja.Value) goja.Callable {
	fn, ok := goja.AssertFunction(value)
	if !ok {
		panic(argumentError(vm, "%s requires a function", name))
	}
	return fn
}

var promiseType = reflect.TypeFor[*goja.Promise]()

func isPromise(value goja.Value) bool {
	return !isNilish(value) && value.ExportType() == promiseType
}

func settlePromise(vm *goja.Runtime, value goja.Value, resolve func(goja.Value), reject func(error)) {
	var then goja.Callable
	if ex := vm.Try(func() { then, _ = goja.AssertFunction(value.ToObject(vm).Get("then")) }); ex != nil {
		reject(scriptError(vm, ex))
		return
	}
	if then == nil {
		reject(errors.New("invalid promise"))
		return
	}
	_, err := then(value, vm.ToValue(resolve), vm.ToValue(func(reason goja.Value) {
		reject(rejectionError(vm, reason))
	}))
	if err != nil {
		reject(scriptError(vm, err))
	}
}

// Read exception values on the VM thread. Even formatting an arbitrary thrown
// object can execute script code and throw another exception.
func scriptError(vm *goja.Runtime, err error) error {
	ex, ok := err.(*goja.Exception)
	if !ok {
		return err
	}
	if vm.Try(func() {
		err = ex.Unwrap()
		if err == nil {
			err = errors.New(ex.Error())
		}
	}) != nil {
		return errors.New("could not format script exception")
	}
	return err
}

func rejectionError(vm *goja.Runtime, reason goja.Value) error {
	var err error
	if ex := vm.Try(func() {
		if obj, ok := reason.(*goja.Object); ok && obj.ClassName() == "Error" {
			if cause, ok := objectValue(obj, "value"); ok && cause.ExportType() != nil && cause.ExportType().Implements(reflect.TypeFor[error]()) {
				err = cause.Export().(error)
				return
			}
		}
		err = errors.New(reason.String())
	}); ex != nil {
		return errors.New("could not format script exception")
	}
	return err
}

func argumentError(vm *goja.Runtime, args ...any) *goja.Object {
	obj := vm.NewTypeError(args...)
	_ = obj.Set("code", script.Code(script.ErrInvalid))
	return obj
}

func hostError(vm *goja.Runtime, err error) *goja.Object {
	code := script.Code(err)
	if code == "INVALID_ARGUMENT" {
		return argumentError(vm, "%s", err)
	}
	obj := vm.NewGoError(err)
	_ = obj.Set("code", code)
	return obj
}

func defineClosedAccessor(obj *goja.Object, vm *goja.Runtime, closed func() bool) {
	_ = obj.DefineAccessorProperty("closed", vm.ToValue(closed), goja.Undefined(), goja.FLAG_FALSE, goja.FLAG_TRUE)
}

func (s *instance) installTextCodecs(vm *goja.Runtime) error {
	reserve := func(n int) *script.Buffer {
		b := s.host.Resources.Buffer()
		if err := b.Grow(int64(n)); err != nil {
			panic(hostError(vm, err))
		}
		return b
	}
	encoder := func(call goja.ConstructorCall) *goja.Object {
		obj := vm.NewObject()
		_ = obj.Set("encode", func(input string) goja.Value {
			defer reserve(len(input)).Release()
			return uint8ArrayValue(vm, []byte(input))
		})
		return obj
	}
	decoder := func(call goja.ConstructorCall) *goja.Object {
		obj := vm.NewObject()
		_ = obj.Set("decode", func(input goja.Value) string {
			if bytes, ok := arrayBufferViewBytes(vm, input); ok {
				defer reserve(len(bytes)).Release()
				return string(bytes)
			}
			if isNilish(input) {
				return ""
			}
			if buffer, ok := input.Export().(goja.ArrayBuffer); ok {
				defer reserve(len(buffer.Bytes())).Release()
				return string(buffer.Bytes())
			}
			return input.String()
		})
		return obj
	}
	if err := vm.Set("TextEncoder", vm.ToValue(encoder)); err != nil {
		return err
	}
	return vm.Set("TextDecoder", vm.ToValue(decoder))
}

func installAbortPrimitives(vm *goja.Runtime) error {
	controller := func(call goja.ConstructorCall) *goja.Object {
		signal, state := newAbortSignal(vm)
		obj := vm.NewObject()
		_ = obj.Set("signal", signal)
		_ = obj.Set("abort", func() {
			state.abort()
		})
		return obj
	}
	if err := vm.Set("AbortController", vm.ToValue(controller)); err != nil {
		return err
	}
	return vm.Set("AbortSignal", vm.ToValue(func(call goja.ConstructorCall) *goja.Object {
		signal, _ := newAbortSignal(vm)
		return signal
	}))
}

func newAbortSignal(vm *goja.Runtime) (*goja.Object, *abortSignalState) {
	ctx, abort := context.WithCancel(context.Background())
	state := &abortSignalState{ctx: ctx, abort: abort}
	obj := vm.NewObject()
	_ = obj.Set(internalAbortSignalKey, state)
	_ = obj.DefineAccessorProperty("aborted",
		vm.ToValue(func() bool {
			return state.ctx.Err() != nil
		}),
		vm.ToValue(func(value goja.Value) {
			if value != nil && value.ToBoolean() {
				state.abort()
			}
		}),
		goja.FLAG_FALSE,
		goja.FLAG_TRUE,
	)
	return obj, state
}

func arrayBufferViewBytes(vm *goja.Runtime, value goja.Value) ([]byte, bool) {
	obj, ok := valueObject(vm, value)
	if !ok {
		return nil, false
	}
	bufferValue, ok := objectValue(obj, "buffer")
	if !ok {
		return nil, false
	}
	buffer, ok := bufferValue.Export().(goja.ArrayBuffer)
	if !ok {
		return nil, false
	}
	offset, ok := objectInt64(obj, "byteOffset")
	if !ok {
		return nil, false
	}
	length, ok := objectInt64(obj, "byteLength")
	if !ok {
		return nil, false
	}
	bytes := buffer.Bytes()
	size := int64(len(bytes))
	if offset < 0 || length < 0 || offset > size || length > size-offset {
		return nil, false
	}
	return bytes[offset : offset+length], true
}
