package goja

import (
	"bytes"
	"errors"
	"io"
	"io/fs"
	"os"
	"path"

	"github.com/dop251/goja"
	"github.com/dop251/goja_nodejs/eventloop"
	"github.com/spf13/afero"
	mwstorage "gopkg.d7z.net/middleware/storage"
	mwutils "gopkg.d7z.net/middleware/utils"
)

const timeLayoutRFC3339Milli = "2006-01-02T15:04:05.000Z07:00"

type storageInfoSnapshot struct {
	Name        string
	Path        string
	Size        int64
	Mode        int64
	ModTime     string
	IsFile      bool
	IsDirectory bool
}

type storageDirentSnapshot struct {
	Name        string
	Path        string
	IsFile      bool
	IsDirectory bool
}

func newStorageAPI(vm *goja.Runtime, loop *eventloop.EventLoop, runtime *runtimeState, closers func() *closerGroup, store mwstorage.Storage) *goja.Object {
	obj := vm.NewObject()

	_ = obj.Set("child", func(args ...goja.Value) (goja.Value, error) {
		parts := make([]string, 0, len(args))
		for _, arg := range args {
			parts = append(parts, arg.String())
		}
		if _, err := mwutils.NormalizeChild(parts...); err != nil {
			return nil, mwstorage.ErrInvalidPath
		}
		return newStorageAPI(vm, loop, runtime, closers, store.Child(parts...)), nil
	})

	_ = obj.Set("openReadable", func(targetValue, optionsValue goja.Value) (*goja.Object, error) {
		target, err := storageRequiredPath(targetValue, false)
		if err != nil {
			return nil, err
		}
		return fileReadStream(vm, loop, runtime, closers(), store, target, optionsValue)
	})

	_ = obj.Set("openWritable", func(targetValue, optionsValue goja.Value) (*goja.Object, error) {
		target, err := storageRequiredPath(targetValue, false)
		if err != nil {
			return nil, err
		}
		options, err := parseStorageWriteOptions(vm, optionsValue)
		if err != nil {
			return nil, err
		}
		stream := &writableStreamState{open: func() (io.WriteCloser, error) {
			if err := options.makeParent(store, target); err != nil {
				return nil, err
			}
			return store.OpenFile(target, options.flags(), options.mode)
		}}
		closers().AddCloser(stream.close)
		return newWritableStreamObject(vm, loop, runtime, stream), nil
	})

	_ = obj.Set("exists", func(target string) *goja.Promise {
		normalized, err := storagePath(target, true)
		if err != nil {
			return resolvedPromise(vm, vm.ToValue(false))
		}
		return asyncValuePromise(vm, loop, runtime, func() (bool, error) {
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
		normalized, err := storagePath(target, true)
		if err != nil {
			return false
		}
		_, err = store.Stat(normalized)
		return err == nil
	})

	_ = obj.Set("stat", func(target string) *goja.Promise {
		normalized, err := storagePath(target, true)
		if err != nil {
			return rejectedPromise(vm, err)
		}
		return asyncValuePromise(vm, loop, runtime, func() (storageInfoSnapshot, error) {
			info, err := store.Stat(normalized)
			if err != nil {
				return storageInfoSnapshot{}, err
			}
			return snapshotStorageInfo(normalized, info), nil
		}, func(vm *goja.Runtime, info storageInfoSnapshot) (goja.Value, error) {
			return storageInfoValue(vm, info), nil
		})
	})
	_ = obj.Set("statSync", func(target string) (goja.Value, error) {
		normalized, err := storagePath(target, true)
		if err != nil {
			return nil, err
		}
		info, err := store.Stat(normalized)
		if err != nil {
			return nil, err
		}
		return storageInfoValue(vm, snapshotStorageInfo(normalized, info)), nil
	})
	_ = obj.Set("lstat", obj.Get("stat"))
	_ = obj.Set("lstatSync", obj.Get("statSync"))

	dirArgs := func(targetValue, optionsValue goja.Value) (string, storageReaddirOptions, error) {
		target := "."
		var err error
		if !isNilish(targetValue) {
			target, err = storagePath(targetValue.String(), true)
			if err != nil {
				return "", storageReaddirOptions{}, err
			}
		}
		options, err := parseStorageReaddirOptions(vm, optionsValue)
		return target, options, err
	}
	_ = obj.Set("readdir", func(targetValue, optionsValue goja.Value) *goja.Promise {
		normalized, options, err := dirArgs(targetValue, optionsValue)
		if err != nil {
			return rejectedPromise(vm, err)
		}
		return asyncValuePromise(vm, loop, runtime, func() ([]storageDirentSnapshot, error) {
			return storageReadDir(store, normalized, options.recursive)
		}, func(vm *goja.Runtime, entries []storageDirentSnapshot) (goja.Value, error) {
			return storageReaddirValue(vm, entries, options), nil
		})
	})
	_ = obj.Set("readdirSync", func(targetValue, optionsValue goja.Value) (goja.Value, error) {
		normalized, options, err := dirArgs(targetValue, optionsValue)
		if err != nil {
			return nil, err
		}
		entries, err := storageReadDir(store, normalized, options.recursive)
		if err != nil {
			return nil, err
		}
		return storageReaddirValue(vm, entries, options), nil
	})

	readArgs := func(targetValue, optionsValue goja.Value) (string, string, error) {
		target, err := storageRequiredPath(targetValue, false)
		if err != nil {
			return "", "", err
		}
		encoding, err := parseStorageEncoding(vm, optionsValue)
		return target, encoding, err
	}
	readValue := func(data []byte, encoding string) goja.Value {
		if encoding == "utf8" {
			return vm.ToValue(string(data))
		}
		return uint8ArrayValue(vm, data)
	}
	_ = obj.Set("readFile", func(targetValue, optionsValue goja.Value) *goja.Promise {
		target, encoding, err := readArgs(targetValue, optionsValue)
		if err != nil {
			return rejectedPromise(vm, err)
		}
		return asyncValuePromise(vm, loop, runtime, func() ([]byte, error) {
			return afero.ReadFile(store, target)
		}, func(_ *goja.Runtime, data []byte) (goja.Value, error) {
			return readValue(data, encoding), nil
		})
	})
	_ = obj.Set("readFileSync", func(targetValue, optionsValue goja.Value) (goja.Value, error) {
		target, encoding, err := readArgs(targetValue, optionsValue)
		if err != nil {
			return nil, err
		}
		data, err := afero.ReadFile(store, target)
		if err != nil {
			return nil, err
		}
		return readValue(data, encoding), nil
	})

	bindStorageOperations(vm, loop, runtime, obj, store)
	return obj
}

func bindStorageOperations(vm *goja.Runtime, loop *eventloop.EventLoop, runtime *runtimeState, obj *goja.Object, store mwstorage.Storage) {
	bind := func(name string, prepare func(goja.FunctionCall) (func() error, error)) {
		_ = obj.Set(name, func(call goja.FunctionCall) goja.Value {
			work, err := prepare(call)
			if err != nil {
				return vm.ToValue(rejectedPromise(vm, err))
			}
			return vm.ToValue(asyncVoidPromise(vm, loop, runtime, work))
		})
		_ = obj.Set(name+"Sync", func(call goja.FunctionCall) goja.Value {
			work, err := prepare(call)
			if err != nil {
				panic(vm.NewGoError(err))
			}
			if err := work(); err != nil {
				panic(vm.NewGoError(err))
			}
			return goja.Undefined()
		})
	}
	bind("access", func(call goja.FunctionCall) (func() error, error) {
		target, err := storageRequiredPath(call.Argument(0), true)
		if err != nil {
			return nil, err
		}
		return func() error { _, err := store.Stat(target); return err }, nil
	})
	bind("writeFile", func(call goja.FunctionCall) (func() error, error) {
		target, err := storageRequiredPath(call.Argument(0), false)
		if err != nil {
			return nil, err
		}
		if isNilish(call.Argument(1)) {
			return nil, errors.New("data is required")
		}
		body, err := bodyBytesFromValue(vm, call.Argument(1))
		if err != nil {
			return nil, err
		}
		options, err := parseStorageWriteOptions(vm, call.Argument(2))
		if err != nil {
			return nil, err
		}
		return func() error { return storageWriteFile(store, target, bytes.NewReader(body), options) }, nil
	})
	bind("mkdir", func(call goja.FunctionCall) (func() error, error) {
		target, err := storageRequiredPath(call.Argument(0), true)
		if err != nil {
			return nil, err
		}
		options, err := parseStorageMkdirOptions(vm, call.Argument(1))
		if err != nil {
			return nil, err
		}
		return func() error {
			if options.recursive {
				return store.MkdirAll(target, options.mode)
			}
			if target == "." {
				return nil
			}
			return store.Mkdir(target, options.mode)
		}, nil
	})
	bind("rm", func(call goja.FunctionCall) (func() error, error) {
		target, err := storageRequiredPath(call.Argument(0), true)
		if err != nil {
			return nil, err
		}
		options, err := parseStorageRmOptions(vm, call.Argument(1))
		if err != nil {
			return nil, err
		}
		remove := store.Remove
		if options.recursive {
			remove = store.RemoveAll
		}
		return func() error {
			err := remove(target)
			if options.force && errors.Is(err, fs.ErrNotExist) {
				return nil
			}
			return err
		}, nil
	})
	bind("unlink", func(call goja.FunctionCall) (func() error, error) {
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
	bind("rename", func(call goja.FunctionCall) (func() error, error) {
		oldPath, newPath, err := storageRequiredPathPair(call.Argument(0), call.Argument(1), "oldPath and newPath are required")
		if err != nil {
			return nil, err
		}
		options, _ := valueObject(vm, call.Argument(2))
		if overwrite, _ := objectBool(options, "overwrite"); overwrite {
			return nil, errors.New("rename overwrite is not supported")
		}
		return func() error { return store.Rename(oldPath, newPath) }, nil
	})
	bind("copyFile", func(call goja.FunctionCall) (func() error, error) {
		src, dest, err := storageRequiredPathPair(call.Argument(0), call.Argument(1), "src and dest are required")
		if err != nil {
			return nil, err
		}
		return func() error { return storageCopyFile(store, src, dest) }, nil
	})
}

func (options storageWriteOptions) makeParent(store mwstorage.Storage, target string) error {
	if options.mkdir {
		return store.MkdirAll(path.Dir(target), 0o755)
	}
	return nil
}

func (options storageWriteOptions) flags() int {
	flags := os.O_WRONLY
	if options.create {
		flags |= os.O_CREATE
	}
	if options.truncate {
		flags |= os.O_TRUNC
	}
	return flags
}

func storageWriteFile(store mwstorage.Storage, target string, body io.Reader, options storageWriteOptions) error {
	if err := options.makeParent(store, target); err != nil {
		return err
	}
	if local, ok := store.(gatedStorage); ok && local.atomicReplace && options.create && options.truncate {
		dir := path.Dir(target)
		tmp, err := afero.TempFile(store, dir, ".pages-write-")
		if err != nil {
			return err
		}
		name := path.Join(dir, path.Base(tmp.Name()))
		defer func() { _ = store.Remove(name) }()
		_, writeErr := io.Copy(tmp, body)
		var modeErr, syncErr error
		if writeErr == nil {
			modeErr = store.Chmod(name, options.mode)
			syncErr = tmp.Sync()
		}
		if err = errors.Join(writeErr, modeErr, syncErr, tmp.Close()); err != nil {
			return err
		}
		return store.Rename(name, target)
	}
	file, err := store.OpenFile(target, options.flags(), options.mode)
	if err != nil {
		return err
	}
	_, err = io.Copy(file, body)
	return errors.Join(err, file.Close())
}

func storageReadDir(store mwstorage.Storage, target string, recursive bool) ([]storageDirentSnapshot, error) {
	result := make([]storageDirentSnapshot, 0)
	var readDir func(string) error
	readDir = func(dir string) error {
		entries, err := afero.ReadDir(store, dir)
		if err != nil {
			return err
		}
		for _, entry := range entries {
			name := path.Join(dir, entry.Name())
			isDir := entry.IsDir()
			result = append(result, storageDirentSnapshot{
				Name: entry.Name(), Path: name, IsFile: !isDir, IsDirectory: isDir,
			})
			if recursive && isDir {
				if err := readDir(name); err != nil {
					return err
				}
			}
		}
		return nil
	}
	if recursive {
		info, err := store.Stat(target)
		if err != nil {
			return nil, err
		}
		if !info.IsDir() {
			return result, nil
		}
	}
	err := readDir(target)
	return result, err
}

func storageCopyFile(store mwstorage.Storage, src, dest string) error {
	in, err := store.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	info, err := in.Stat()
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return &os.PathError{Op: "copy", Path: src, Err: fs.ErrInvalid}
	}
	if src == dest {
		return nil
	}
	return storageWriteFile(store, dest, in, storageWriteOptions{mode: 0o644, create: true, truncate: true})
}

func snapshotStorageInfo(target string, info os.FileInfo) storageInfoSnapshot {
	return storageInfoSnapshot{
		Name:        info.Name(),
		Path:        target,
		Size:        info.Size(),
		Mode:        int64(info.Mode()),
		ModTime:     info.ModTime().Format(timeLayoutRFC3339Milli),
		IsFile:      !info.IsDir(),
		IsDirectory: info.IsDir(),
	}
}

func storageInfoValue(vm *goja.Runtime, info storageInfoSnapshot) *goja.Object {
	obj := vm.NewObject()
	_ = obj.Set("name", info.Name)
	_ = obj.Set("path", info.Path)
	_ = obj.Set("size", info.Size)
	_ = obj.Set("mode", info.Mode)
	_ = obj.Set("modTime", info.ModTime)
	_ = obj.Set("isFile", func() bool { return info.IsFile })
	_ = obj.Set("isDirectory", func() bool { return info.IsDirectory })
	return obj
}

func storageDirentValue(vm *goja.Runtime, entry storageDirentSnapshot) *goja.Object {
	obj := vm.NewObject()
	_ = obj.Set("name", entry.Name)
	_ = obj.Set("path", entry.Path)
	_ = obj.Set("isFile", func() bool { return entry.IsFile })
	_ = obj.Set("isDirectory", func() bool { return entry.IsDirectory })
	return obj
}

func storageReaddirValue(vm *goja.Runtime, entries []storageDirentSnapshot, options storageReaddirOptions) goja.Value {
	values := make([]any, 0, len(entries))
	for _, entry := range entries {
		if options.withFileTypes {
			values = append(values, storageDirentValue(vm, entry))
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
