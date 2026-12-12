package goja

import (
	"errors"
	"io"
	"path"

	"github.com/dop251/goja"
	"github.com/spf13/afero"
	mwutils "gopkg.d7z.net/middleware/utils"
)

func installHostGlobals(s *Service, vm *goja.Runtime) error {
	host, loop, runtime := s.host, s.loop, s.runtime
	meta, err := newFrozenObject(vm, map[string]any{"org": host.Owner, "repo": host.Repo, "version": host.Version})
	if err != nil {
		return err
	}
	limits, err := newFrozenObject(vm, map[string]any{"maxRequestBodyBytes": host.MaxBody})
	if err != nil {
		return err
	}
	page, err := newFrozenObject(vm, map[string]any{"meta": meta, "limits": limits, "onActivate": func(fn goja.Callable) error {
		if fn == nil || s.active.Load() || s.onActivate != nil {
			return errors.New("register one activation callback during startup")
		}
		s.onActivate = fn
		return nil
	}})
	if err != nil {
		return err
	}
	files := host.Files
	read := func(name string) ([]byte, error) {
		file, err := files.Open(name)
		if err != nil {
			return nil, err
		}
		defer file.Close()
		data, err := io.ReadAll(io.LimitReader(file, (16<<20)+1))
		if len(data) > 16<<20 {
			return nil, errors.New("file read exceeds memory limit; use openReadable")
		}
		return data, err
	}
	current := func() *requestScope {
		scope := runtime.current
		if scope == nil || scope.Err() != nil {
			panic(vm.NewTypeError("scope is closed"))
		}
		return scope
	}
	if err := vm.Set("fs", map[string]any{
		"list": func(names ...string) (goja.Value, error) {
			target := ""
			if len(names) > 0 {
				target = names[0]
			}
			target, err := mwutils.NormalizePath(target)
			if err != nil {
				return nil, err
			}
			list, err := afero.ReadDir(files, target)
			if err != nil {
				return nil, err
			}
			items := make([]map[string]any, len(list))
			for i, item := range list {
				kind := "file"
				if item.IsDir() {
					kind = "dir"
				}
				items[i] = map[string]any{
					"name": item.Name(),
					"path": path.Join(target, item.Name()),
					"type": kind,
					"size": item.Size(),
				}
			}
			return vm.ToValue(items), nil
		},
		"read": func(path string) *goja.Promise {
			return asyncValuePromise(vm, loop, runtime, func() ([]byte, error) {
				return read(path)
			}, func(vm *goja.Runtime, data []byte) (goja.Value, error) {
				return uint8ArrayValue(vm, data), nil
			})
		},
		"readText": func(path string) *goja.Promise {
			return asyncValuePromise(vm, loop, runtime, func() (string, error) {
				data, err := read(path)
				return string(data), err
			}, func(vm *goja.Runtime, data string) (goja.Value, error) {
				return vm.ToValue(data), nil
			})
		},
		"readSync": func(path string) (goja.Value, error) {
			data, err := read(path)
			if err != nil {
				return nil, err
			}
			return uint8ArrayValue(vm, data), nil
		},
		"readTextSync": func(path string) (string, error) {
			data, err := read(path)
			return string(data), err
		},
		"openReadable": func(name string, options goja.Value) (*goja.Object, error) {
			return fileReadStream(vm, loop, runtime, current().closers, files, name, options)
		},
	}); err != nil {
		return err
	}
	store := gatedStorage{
		Storage: host.Storage, atomicReplace: host.AtomicFileReplace,
		writable: func() bool { return s.active.Load() && s.ctx.Err() == nil },
	}
	storageObj := newStorageAPI(vm, loop, runtime, func() *closerGroup { return current().closers }, store)
	if err := vm.Set("storage", storageObj); err != nil {
		return err
	}
	if err := s.installKV(vm, current); err != nil {
		return err
	}
	if err := s.installEvents(vm, current); err != nil {
		return err
	}
	return vm.Set("page", page)
}

func newFrozenObject(vm *goja.Runtime, values map[string]any) (*goja.Object, error) {
	object := vm.NewObject()
	for key, value := range values {
		if err := object.Set(key, value); err != nil {
			return nil, err
		}
	}
	objectValue := vm.Get("Object")
	freeze, ok := goja.AssertFunction(objectValue.ToObject(vm).Get("freeze"))
	if !ok {
		return nil, errors.New("Object.freeze is unavailable")
	}
	_, err := freeze(goja.Undefined(), object)
	return object, err
}
