package goja

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	nurl "net/url"
	"strings"

	"github.com/dop251/goja"
	"github.com/dop251/goja_nodejs/eventloop"
)

// Only the VM claims a body. Buffered bodies share immutable bytes across
// clones, while a network stream has a single reader.
type webBody struct {
	data   []byte
	stream io.ReadCloser
	used   bool
}

func (b *webBody) checkClone() error {
	if b.used {
		return errors.New("body stream already read")
	}
	if b.stream != nil {
		return errors.New("body stream cannot be cloned")
	}
	return nil
}

func (b *webBody) claim() error {
	if b.used {
		return errors.New("body stream already read")
	}
	b.used = b.stream != nil || len(b.data) != 0
	return nil
}

func (b *webBody) attach(vm *goja.Runtime, obj *goja.Object, headers http.Header, loop *eventloop.EventLoop, runtime *runtimeState) {
	body := goja.Null()
	if b.stream != nil || len(b.data) != 0 {
		stream := vm.NewObject()
		_ = stream.Set("getReader", func() (*goja.Object, error) {
			if err := b.claim(); err != nil {
				return nil, err
			}
			reader := b.stream
			if reader == nil {
				reader = io.NopCloser(bytes.NewReader(b.data))
			}
			return newReadableStreamObject(vm, loop, runtime, &readableStreamState{reader: reader}), nil
		})
		body = stream
	}
	_ = obj.Set("body", body)
	_ = obj.DefineAccessorProperty("bodyUsed", vm.ToValue(func() bool { return b.used }),
		goja.Undefined(), goja.FLAG_FALSE, goja.FLAG_TRUE)

	bodyPromise := func(transform func(*goja.Runtime, []byte) (goja.Value, error)) *goja.Promise {
		if err := b.claim(); err != nil {
			return rejectedPromise(vm, err)
		}
		return asyncValuePromise(vm, loop, runtime, func() ([]byte, error) {
			if b.stream == nil {
				return b.data, nil
			}
			defer func() { _ = b.stream.Close() }()
			return io.ReadAll(b.stream)
		}, transform)
	}
	_ = obj.Set("text", func() *goja.Promise {
		return bodyPromise(func(vm *goja.Runtime, data []byte) (goja.Value, error) {
			return vm.ToValue(string(data)), nil
		})
	})
	_ = obj.Set("json", func() *goja.Promise {
		return bodyPromise(func(vm *goja.Runtime, data []byte) (goja.Value, error) {
			var decoded any
			if len(data) == 0 {
				return goja.Null(), nil
			}
			if err := json.Unmarshal(data, &decoded); err != nil {
				return nil, err
			}
			return vm.ToValue(decoded), nil
		})
	})
	_ = obj.Set("arrayBuffer", func() *goja.Promise {
		return bodyPromise(func(vm *goja.Runtime, data []byte) (goja.Value, error) {
			return vm.ToValue(vm.NewArrayBuffer(bytes.Clone(data))), nil
		})
	})
	_ = obj.Set("bytes", func() *goja.Promise {
		return bodyPromise(func(vm *goja.Runtime, data []byte) (goja.Value, error) {
			return uint8ArrayValue(vm, data), nil
		})
	})
	_ = obj.Set("blob", func() *goja.Promise {
		return bodyPromise(func(vm *goja.Runtime, data []byte) (goja.Value, error) {
			return vm.ToValue(newBlobObject(vm, data, headers.Get("Content-Type"))), nil
		})
	})
	_ = obj.Set("formData", func() *goja.Promise {
		return bodyPromise(func(vm *goja.Runtime, data []byte) (goja.Value, error) {
			form, err := parseFormData(headers.Get("Content-Type"), data)
			if err != nil {
				return nil, err
			}
			return vm.ToValue(newFormDataObject(vm, form)), nil
		})
	})
}

func newBlobObject(vm *goja.Runtime, data []byte, contentType string) *goja.Object {
	obj := vm.NewObject()
	_ = obj.Set("size", len(data))
	_ = obj.Set("type", contentType)
	_ = obj.Set("text", func() *goja.Promise {
		return resolvedPromise(vm, vm.ToValue(string(data)))
	})
	_ = obj.Set("arrayBuffer", func() *goja.Promise {
		return resolvedPromise(vm, vm.ToValue(vm.NewArrayBuffer(bytes.Clone(data))))
	})
	_ = obj.Set("bytes", func() *goja.Promise {
		return resolvedPromise(vm, uint8ArrayValue(vm, data))
	})
	return obj
}

func newFormDataObject(vm *goja.Runtime, values map[string][]string) *goja.Object {
	obj := vm.NewObject()
	_ = obj.Set("get", func(name string) goja.Value {
		items := values[name]
		if len(items) == 0 {
			return goja.Null()
		}
		return vm.ToValue(items[0])
	})
	_ = obj.Set("getAll", func(name string) []string {
		return append([]string(nil), values[name]...)
	})
	_ = obj.Set("set", func(name, value string) {
		values[name] = []string{value}
	})
	_ = obj.Set("append", func(name, value string) {
		values[name] = append(values[name], value)
	})
	_ = obj.Set("has", func(name string) bool {
		_, ok := values[name]
		return ok
	})
	_ = obj.Set("delete", func(name string) {
		delete(values, name)
	})
	_ = obj.Set("entries", func() [][]string {
		var result [][]string
		for key, items := range values {
			for _, value := range items {
				result = append(result, []string{key, value})
			}
		}
		return result
	})
	_ = obj.Set("keys", func() []string {
		keys := make([]string, 0, len(values))
		for key := range values {
			keys = append(keys, key)
		}
		return keys
	})
	_ = obj.Set("values", func() []string {
		var result []string
		for _, items := range values {
			result = append(result, items...)
		}
		return result
	})
	_ = obj.Set("forEach", func(fn goja.Callable) {
		for key, items := range values {
			for _, value := range items {
				_, _ = fn(goja.Undefined(), vm.ToValue(value), vm.ToValue(key), obj)
			}
		}
	})
	return obj
}

func parseFormData(contentType string, data []byte) (map[string][]string, error) {
	result := map[string][]string{}
	if len(data) == 0 {
		return result, nil
	}
	mediaType, params, err := mime.ParseMediaType(contentType)
	if err != nil && strings.TrimSpace(contentType) != "" {
		return nil, err
	}
	switch {
	case mediaType == "application/x-www-form-urlencoded" || contentType == "" || mediaType == "":
		return nurl.ParseQuery(string(data))
	case mediaType == "multipart/form-data":
		reader := multipart.NewReader(bytes.NewReader(data), params["boundary"])
		for {
			part, err := reader.NextPart()
			if errors.Is(err, io.EOF) {
				break
			}
			if err != nil {
				return nil, err
			}
			name := part.FormName()
			if name == "" {
				continue
			}
			payload, err := io.ReadAll(part)
			if err != nil {
				return nil, err
			}
			result[name] = append(result[name], string(payload))
		}
		return result, nil
	default:
		return nil, fmt.Errorf("unsupported form data content-type: %s", contentType)
	}
}

func bodyBytesFromValue(vm *goja.Runtime, value goja.Value) ([]byte, error) {
	if isNilish(value) {
		return nil, nil
	}
	switch current := value.Export().(type) {
	case nil:
		return nil, nil
	case string:
		return []byte(current), nil
	case []byte:
		return append([]byte(nil), current...), nil
	case goja.ArrayBuffer:
		return append([]byte(nil), current.Bytes()...), nil
	default:
		if bs, ok := arrayBufferViewBytes(vm, value); ok {
			return bs, nil
		}
		return nil, fmt.Errorf("unsupported body type: %T", current)
	}
}

func uint8ArrayValue(vm *goja.Runtime, data []byte) goja.Value {
	buffer := vm.ToValue(vm.NewArrayBuffer(bytes.Clone(data)))
	value, err := vm.New(vm.Get("Uint8Array"), buffer)
	if err != nil {
		panic(err)
	}
	return value
}
