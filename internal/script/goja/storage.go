package goja

import (
	"bytes"
	"errors"
	"io"
	"io/fs"
	"os"

	"github.com/dop251/goja"
	"github.com/spf13/afero"
	"gopkg.d7z.net/gitea-pages/internal/script"
	mwstorage "gopkg.d7z.net/middleware/storage"
	mwutils "gopkg.d7z.net/middleware/utils"
)

const timeLayoutRFC3339Milli = "2006-01-02T15:04:05.000Z07:00"

func (s *instance) readFileSync(vm *goja.Runtime, files afero.Fs, name string, text bool) goja.Value {
	b := s.host.Resources.Buffer()
	defer b.Release()
	data, err := b.ReadFile(files, name)
	if err != nil {
		panic(hostError(vm, err))
	}
	if text {
		return vm.ToValue(string(data))
	}
	return uint8ArrayValue(vm, data)
}

func (s *instance) readFileAsync(vm *goja.Runtime, files afero.Fs, name string, text bool) *goja.Promise {
	b := s.host.Resources.Buffer()
	return asyncValuePromise(vm, s, b, func() ([]byte, error) { return b.ReadFile(files, name) }, func(vm *goja.Runtime, data []byte) (goja.Value, error) {
		if text {
			return vm.ToValue(string(data)), nil
		}
		return uint8ArrayValue(vm, data), nil
	})
}

func (s *instance) newStorageAPI(vm *goja.Runtime, store mwstorage.Storage) *goja.Object {
	obj := vm.NewObject()

	_ = obj.Set("child", func(parts ...string) *goja.Object {
		if _, err := mwutils.NormalizeChild(parts...); err != nil {
			panic(hostError(vm, mwstorage.ErrInvalidPath))
		}
		return s.newStorageAPI(vm, store.Child(parts...))
	})

	_ = obj.Set("openReadable", func(targetValue, optionsValue goja.Value) *goja.Object {
		target, err := storageRequiredPath(targetValue, false)
		if err != nil {
			panic(hostError(vm, err))
		}
		return s.fileReadStream(vm, store, target, optionsValue)
	})

	_ = obj.Set("openWritable", func(targetValue, optionsValue goja.Value) *goja.Object {
		target, err := storageRequiredPath(targetValue, false)
		if err != nil {
			panic(hostError(vm, err))
		}
		options, err := parseWriteOptions(optionsValue)
		if err != nil {
			panic(hostError(vm, err))
		}
		stream := &byteStream[io.WriteCloser]{open: func() (io.WriteCloser, error) {
			if err := options.MakeParent(store, target); err != nil {
				return nil, err
			}
			return store.OpenFile(target, options.Flags(), options.Mode)
		}}
		s.currentScope(vm).closers.register(stream.close, &stream.cleanup)
		return s.newWritableStreamObject(vm, stream)
	})

	_ = obj.Set("exists", func(target string) *goja.Promise {
		normalized, err := script.StoragePath(target, true)
		if err != nil {
			return resolvedPromise(vm, vm.ToValue(false))
		}
		return asyncValuePromise(vm, s, nil, func() (bool, error) {
			_, err := store.Stat(normalized)
			if err == nil {
				return true, nil
			}
			if errors.Is(err, fs.ErrNotExist) || errors.Is(err, mwstorage.ErrInvalidPath) {
				return false, nil
			}
			return false, err
		}, func(vm *goja.Runtime, exists bool) (goja.Value, error) {
			return vm.ToValue(exists), nil
		})
	})
	_ = obj.Set("existsSync", func(target string) bool {
		normalized, err := script.StoragePath(target, true)
		if err != nil {
			return false
		}
		_, err = store.Stat(normalized)
		return err == nil
	})

	_ = obj.Set("stat", func(target string) *goja.Promise {
		normalized, err := script.StoragePath(target, true)
		if err != nil {
			return rejectedPromise(vm, err)
		}
		return asyncValuePromise(vm, s, nil, func() (script.FileInfo, error) {
			return script.Stat(store, normalized)
		}, func(vm *goja.Runtime, info script.FileInfo) (goja.Value, error) {
			return storageInfoValue(vm, info), nil
		})
	})
	_ = obj.Set("statSync", func(target string) goja.Value {
		normalized, err := script.StoragePath(target, true)
		if err != nil {
			panic(hostError(vm, err))
		}
		info, err := script.Stat(store, normalized)
		if err != nil {
			panic(hostError(vm, err))
		}
		return storageInfoValue(vm, info)
	})
	_ = obj.Set("lstat", obj.Get("stat"))
	_ = obj.Set("lstatSync", obj.Get("statSync"))

	_ = obj.Set("readdir", func(targetValue, optionsValue goja.Value) *goja.Promise {
		normalized, options, err := readDirArgs(targetValue, optionsValue)
		if err != nil {
			return rejectedPromise(vm, err)
		}
		budget := s.host.Resources.Buffer()
		return asyncValuePromise(vm, s, budget, func() ([]script.FileInfo, error) {
			return budget.ReadDir(store, normalized, options.recursive)
		}, func(vm *goja.Runtime, entries []script.FileInfo) (goja.Value, error) {
			return storageReaddirValue(vm, entries, options), nil
		})
	})
	_ = obj.Set("readdirSync", func(targetValue, optionsValue goja.Value) goja.Value {
		normalized, options, err := readDirArgs(targetValue, optionsValue)
		if err != nil {
			panic(hostError(vm, err))
		}
		budget := s.host.Resources.Buffer()
		defer budget.Release()
		entries, err := budget.ReadDir(store, normalized, options.recursive)
		if err != nil {
			panic(hostError(vm, err))
		}
		return storageReaddirValue(vm, entries, options)
	})

	_ = obj.Set("readFile", func(targetValue, optionsValue goja.Value) *goja.Promise {
		target, text, err := readFileArgs(targetValue, optionsValue)
		if err != nil {
			return rejectedPromise(vm, err)
		}
		return s.readFileAsync(vm, store, target, text)
	})
	_ = obj.Set("readFileSync", func(targetValue, optionsValue goja.Value) goja.Value {
		target, text, err := readFileArgs(targetValue, optionsValue)
		if err != nil {
			panic(hostError(vm, err))
		}
		return s.readFileSync(vm, store, target, text)
	})

	s.bindStorageOperations(vm, obj, store)
	return obj
}

func (s *instance) bindStorageOperations(vm *goja.Runtime, obj *goja.Object, store mwstorage.Storage) {
	bind := func(name string, prepare func(goja.FunctionCall, *script.Buffer) (func() error, error)) {
		operation := func(call goja.FunctionCall, b *script.Buffer) (func() error, error) {
			scope := s.scopes.current
			if scope == nil || scope.Err() != nil {
				return nil, script.ErrStopped
			}
			if name != "access" && !s.active.Load() {
				return nil, fs.ErrPermission
			}
			return prepare(call, b)
		}
		_ = obj.Set(name, func(call goja.FunctionCall) goja.Value {
			budget := s.host.Resources.Buffer()
			work, err := operation(call, budget)
			if err != nil {
				return vm.ToValue(rejectedPromise(vm, err))
			}
			return vm.ToValue(asyncVoidPromise(vm, s, budget, work))
		})
		_ = obj.Set(name+"Sync", func(call goja.FunctionCall) goja.Value {
			budget := s.host.Resources.Buffer()
			defer budget.Release()
			work, err := operation(call, budget)
			if err != nil {
				panic(hostError(vm, err))
			}
			if err := work(); err != nil {
				panic(hostError(vm, err))
			}
			return goja.Undefined()
		})
	}
	bind("access", func(call goja.FunctionCall, _ *script.Buffer) (func() error, error) {
		target, err := storageRequiredPath(call.Argument(0), true)
		if err != nil {
			return nil, err
		}
		return func() error { _, err := store.Stat(target); return err }, nil
	})
	bind("writeFile", func(call goja.FunctionCall, budget *script.Buffer) (func() error, error) {
		target, err := storageRequiredPath(call.Argument(0), false)
		if err != nil {
			return nil, err
		}
		if isNilish(call.Argument(1)) {
			return nil, invalidArgument("data is required")
		}
		options, err := parseWriteOptions(call.Argument(2))
		if err != nil {
			return nil, err
		}
		body, err := bodyBytesFromValue(vm, call.Argument(1), budget, s.host.Resources.Limits.MaxBufferBytes)
		if err != nil {
			return nil, err
		}
		return func() error { return script.WriteFile(store, target, bytes.NewReader(body), options) }, nil
	})
	bind("mkdir", func(call goja.FunctionCall, _ *script.Buffer) (func() error, error) {
		target, err := storageRequiredPath(call.Argument(0), true)
		if err != nil {
			return nil, err
		}
		options, err := optionsObject(call.Argument(1))
		if err != nil {
			return nil, err
		}
		recursive, _ := objectBool(options, "recursive")
		mode, _ := objectInt64(options, "mode")
		if mode <= 0 {
			mode = 0o755
		}
		return func() error {
			if recursive {
				return store.MkdirAll(target, os.FileMode(mode))
			}
			if target == "." {
				return nil
			}
			return store.Mkdir(target, os.FileMode(mode))
		}, nil
	})
	bind("rm", func(call goja.FunctionCall, _ *script.Buffer) (func() error, error) {
		target, err := storageRequiredPath(call.Argument(0), true)
		if err != nil {
			return nil, err
		}
		options, err := optionsObject(call.Argument(1))
		if err != nil {
			return nil, err
		}
		force, _ := objectBool(options, "force")
		remove := store.Remove
		if recursive, _ := objectBool(options, "recursive"); recursive {
			remove = store.RemoveAll
		}
		return func() error {
			err := remove(target)
			if force && errors.Is(err, fs.ErrNotExist) {
				return nil
			}
			return err
		}, nil
	})
	bind("unlink", func(call goja.FunctionCall, _ *script.Buffer) (func() error, error) {
		target, err := storageRequiredPath(call.Argument(0), false)
		if err != nil {
			return nil, err
		}
		return func() error {
			info, err := store.Stat(target)
			if err != nil {
				return err
			}
			if info.IsDir() {
				return &os.PathError{Op: "unlink", Path: target, Err: fs.ErrInvalid}
			}
			return store.Remove(target)
		}, nil
	})
	bind("rename", func(call goja.FunctionCall, _ *script.Buffer) (func() error, error) {
		oldPath, newPath, err := storageRequiredPathPair(call.Argument(0), call.Argument(1), "oldPath and newPath are required")
		if err != nil {
			return nil, err
		}
		options, err := optionsObject(call.Argument(2))
		if err != nil {
			return nil, err
		}
		if overwrite, _ := objectBool(options, "overwrite"); overwrite {
			return nil, invalidArgument("rename overwrite is not supported")
		}
		return func() error { return store.Rename(oldPath, newPath) }, nil
	})
	bind("copyFile", func(call goja.FunctionCall, _ *script.Buffer) (func() error, error) {
		src, dest, err := storageRequiredPathPair(call.Argument(0), call.Argument(1), "src and dest are required")
		if err != nil {
			return nil, err
		}
		return func() error { return script.CopyFile(store, src, dest) }, nil
	})
}

func storageInfoValue(vm *goja.Runtime, info script.FileInfo) *goja.Object {
	obj := vm.NewObject()
	_ = obj.Set("name", info.Name)
	_ = obj.Set("path", info.Path)
	_ = obj.Set("size", info.Size)
	_ = obj.Set("mode", int64(info.Mode))
	_ = obj.Set("modTime", info.ModTime.Format(timeLayoutRFC3339Milli))
	_ = obj.Set("isFile", info.Mode.IsRegular)
	_ = obj.Set("isDirectory", info.Mode.IsDir)
	return obj
}

func storageReaddirValue(vm *goja.Runtime, entries []script.FileInfo, options directoryOptions) goja.Value {
	values := make([]any, 0, len(entries))
	for _, entry := range entries {
		if options.withFileTypes {
			values = append(values, storageInfoValue(vm, entry))
			continue
		}
		if options.recursive {
			values = append(values, entry.Path)
		} else {
			values = append(values, entry.Name)
		}
	}
	return vm.ToValue(values)
}
