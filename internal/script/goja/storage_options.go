package goja

import (
	"errors"
	"os"
	"path"
	"strings"

	"github.com/dop251/goja"
	mwstorage "gopkg.d7z.net/middleware/storage"
)

type storageWriteOptions struct {
	mkdir    bool
	mode     os.FileMode
	create   bool
	truncate bool
}

type storageMkdirOptions struct {
	recursive bool
	mode      os.FileMode
}

type storageReaddirOptions struct {
	withFileTypes bool
	recursive     bool
}

type storageRmOptions struct {
	recursive bool
	force     bool
}

func storageRequiredPath(value goja.Value, allowRoot bool) (string, error) {
	if isNilish(value) {
		return "", errors.New("path is required")
	}
	return storagePath(value.String(), allowRoot)
}

func storageRequiredPathPair(first, second goja.Value, missingErr string) (string, string, error) {
	if isNilish(first) || isNilish(second) {
		return "", "", errors.New(missingErr)
	}
	firstPath, err := storagePath(first.String(), false)
	if err != nil {
		return "", "", err
	}
	secondPath, err := storagePath(second.String(), false)
	return firstPath, secondPath, err
}

func parseStorageEncoding(vm *goja.Runtime, value goja.Value) (string, error) {
	if isNilish(value) {
		return "", nil
	}
	if exported, ok := value.Export().(string); ok {
		if exported == "utf8" {
			return exported, nil
		}
		return "", errors.New("unsupported encoding")
	}
	obj, ok := valueObject(vm, value)
	if !ok {
		return "", errors.New("unsupported encoding")
	}
	encoding, ok := objectString(obj, "encoding")
	if !ok || encoding == "" {
		return "", nil
	}
	if encoding != "utf8" {
		return "", errors.New("unsupported encoding")
	}
	return encoding, nil
}

func parseStorageWriteOptions(vm *goja.Runtime, value goja.Value) (storageWriteOptions, error) {
	options := storageWriteOptions{
		mode:     0o644,
		create:   true,
		truncate: true,
	}
	if isNilish(value) {
		return options, nil
	}
	obj, ok := valueObject(vm, value)
	if !ok {
		return options, errors.New("invalid write options")
	}
	if encoding, ok := objectString(obj, "encoding"); ok {
		if encoding != "" && encoding != "utf8" {
			return options, errors.New("unsupported encoding")
		}
	}
	if mkdir, ok := objectBool(obj, "mkdir"); ok {
		options.mkdir = mkdir
	}
	if create, ok := objectBool(obj, "create"); ok {
		options.create = create
	}
	if truncate, ok := objectBool(obj, "truncate"); ok {
		options.truncate = truncate
	}
	if mode, ok := objectInt64(obj, "mode"); ok && mode > 0 {
		options.mode = os.FileMode(mode)
	}
	return options, nil
}

func parseStorageMkdirOptions(vm *goja.Runtime, value goja.Value) (storageMkdirOptions, error) {
	options := storageMkdirOptions{mode: 0o755}
	if isNilish(value) {
		return options, nil
	}
	obj, ok := valueObject(vm, value)
	if !ok {
		return options, errors.New("invalid mkdir options")
	}
	if recursive, ok := objectBool(obj, "recursive"); ok {
		options.recursive = recursive
	}
	if mode, ok := objectInt64(obj, "mode"); ok && mode > 0 {
		options.mode = os.FileMode(mode)
	}
	return options, nil
}

func parseStorageReaddirOptions(vm *goja.Runtime, value goja.Value) (storageReaddirOptions, error) {
	options := storageReaddirOptions{}
	if isNilish(value) {
		return options, nil
	}
	obj, ok := valueObject(vm, value)
	if !ok {
		return options, errors.New("invalid readdir options")
	}
	if withFileTypes, ok := objectBool(obj, "withFileTypes"); ok {
		options.withFileTypes = withFileTypes
	}
	if recursive, ok := objectBool(obj, "recursive"); ok {
		options.recursive = recursive
	}
	return options, nil
}

func parseStorageRmOptions(vm *goja.Runtime, value goja.Value) (storageRmOptions, error) {
	options := storageRmOptions{}
	if isNilish(value) {
		return options, nil
	}
	obj, ok := valueObject(vm, value)
	if !ok {
		return options, errors.New("invalid rm options")
	}
	if recursive, ok := objectBool(obj, "recursive"); ok {
		options.recursive = recursive
	}
	if force, ok := objectBool(obj, "force"); ok {
		options.force = force
	}
	return options, nil
}

func storagePath(raw string, allowRoot bool) (string, error) {
	raw = strings.ReplaceAll(raw, "\\", "/")
	if raw == "" || raw == "." || raw == "/" {
		if allowRoot {
			return ".", nil
		}
		return "", errors.New("storage root path is not allowed")
	}
	raw = strings.TrimPrefix(raw, "/")
	raw = strings.TrimSuffix(raw, "/")
	if raw == "" {
		if allowRoot {
			return ".", nil
		}
		return "", errors.New("storage root path is not allowed")
	}
	parts := strings.Split(raw, "/")
	for _, part := range parts {
		if part == "" || part == "." || part == ".." {
			return "", mwstorage.ErrInvalidPath
		}
	}
	return path.Join(parts...), nil
}
