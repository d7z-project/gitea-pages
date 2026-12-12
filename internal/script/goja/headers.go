package goja

import (
	"fmt"
	"net/http"
	"strconv"
	"strings"

	"github.com/dop251/goja"
)

const internalHeadersKey = "__page_internal_headers__"

type webHeadersState struct {
	values http.Header
}

func installHeaders(vm *goja.Runtime) error {
	ctor := func(call goja.ConstructorCall) *goja.Object {
		return newHeadersObject(vm, headersFromValue(vm, call.Argument(0)))
	}
	return vm.Set("Headers", vm.ToValue(ctor))
}

func newHeadersObject(vm *goja.Runtime, header http.Header) *goja.Object {
	obj := vm.NewObject()
	_ = obj.Set(internalHeadersKey, &webHeadersState{values: header})
	_ = obj.Set("get", func(name string) goja.Value {
		values := header.Values(name)
		if len(values) == 0 {
			return goja.Null()
		}
		return vm.ToValue(strings.Join(values, ", "))
	})
	_ = obj.Set("set", func(name, value string) {
		header.Set(name, value)
	})
	_ = obj.Set("append", func(name, value string) {
		header.Add(name, value)
	})
	_ = obj.Set("has", func(name string) bool {
		_, ok := header[http.CanonicalHeaderKey(name)]
		return ok
	})
	_ = obj.Set("delete", func(name string) {
		header.Del(name)
	})
	_ = obj.Set("keys", func() []string {
		keys := make([]string, 0, len(header))
		for key := range header {
			keys = append(keys, strings.ToLower(key))
		}
		return keys
	})
	_ = obj.Set("values", func() []string {
		values := make([]string, 0, len(header))
		for _, items := range header {
			values = append(values, strings.Join(items, ", "))
		}
		return values
	})
	_ = obj.Set("entries", func() [][]string {
		entries := make([][]string, 0, len(header))
		for key, items := range header {
			entries = append(entries, []string{strings.ToLower(key), strings.Join(items, ", ")})
		}
		return entries
	})
	_ = obj.Set("forEach", func(callback goja.Value) {
		fn := requireCallback(vm, "forEach", callback)
		for key, items := range header {
			if _, err := fn(goja.Undefined(), vm.ToValue(strings.Join(items, ", ")), vm.ToValue(strings.ToLower(key)), obj); err != nil {
				panic(err)
			}
		}
	})
	return obj
}

func headersFromValue(vm *goja.Runtime, value goja.Value) http.Header {
	if state, ok := hostState[webHeadersState](vm, value, internalHeadersKey); ok {
		return state.values.Clone()
	}
	header := make(http.Header)
	obj, ok := valueObject(vm, value)
	if !ok {
		return header
	}
	add := func(name string, item goja.Value) {
		if isNilish(item) {
			header.Add(name, "")
			return
		}
		switch values := item.Export().(type) {
		case []any:
			for _, entry := range values {
				header.Add(name, fmt.Sprint(entry))
			}
		case []string:
			for _, entry := range values {
				header.Add(name, entry)
			}
		default:
			header.Add(name, item.String())
		}
	}
	if obj.ClassName() == "Array" {
		length := int(obj.Get("length").ToInteger())
		for i := range length {
			pair, ok := valueObject(vm, obj.Get(strconv.Itoa(i)))
			if !ok || pair.ClassName() != "Array" || pair.Get("length").ToInteger() < 2 {
				continue
			}
			if name, ok := objectString(pair, "0"); ok {
				add(name, pair.Get("1"))
			}
		}
	} else {
		for _, name := range obj.Keys() {
			add(name, obj.Get(name))
		}
	}
	return header
}
