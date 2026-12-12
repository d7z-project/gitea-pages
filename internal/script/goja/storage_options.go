package goja

import (
	"os"

	"github.com/dop251/goja"
	"gopkg.d7z.net/gitea-pages/internal/script"
)

type directoryOptions struct {
	recursive, withFileTypes bool
}

func storageRequiredPath(value goja.Value, allowRoot bool) (string, error) {
	if isNilish(value) {
		return "", invalidArgument("path is required")
	}
	return script.StoragePath(value.String(), allowRoot)
}

func storageRequiredPathPair(first, second goja.Value, missingErr string) (string, string, error) {
	if isNilish(first) || isNilish(second) {
		return "", "", invalidArgument(missingErr)
	}
	firstPath, err := script.StoragePath(first.String(), false)
	if err != nil {
		return "", "", err
	}
	secondPath, err := script.StoragePath(second.String(), false)
	return firstPath, secondPath, err
}

func readFileArgs(path, options goja.Value) (string, bool, error) {
	target, err := storageRequiredPath(path, false)
	if err != nil {
		return "", false, err
	}
	var encoding string
	if text, ok := options.(goja.String); ok {
		encoding = text.String()
	} else {
		obj, err := optionsObject(options)
		if err != nil {
			return "", false, err
		}
		encoding, _ = objectString(obj, "encoding")
		if encoding == "" {
			return target, false, nil
		}
	}
	if encoding != "utf8" {
		return "", false, invalidArgument("unsupported encoding")
	}
	return target, true, nil
}

func readDirArgs(path, options goja.Value) (string, directoryOptions, error) {
	target := "."
	var err error
	if !isNilish(path) {
		target, err = script.StoragePath(path.String(), true)
		if err != nil {
			return "", directoryOptions{}, err
		}
	}
	obj, err := optionsObject(options)
	if err != nil {
		return "", directoryOptions{}, err
	}
	var opts directoryOptions
	opts.recursive, _ = objectBool(obj, "recursive")
	opts.withFileTypes, _ = objectBool(obj, "withFileTypes")
	return target, opts, nil
}

func parseWriteOptions(value goja.Value) (script.WriteOptions, error) {
	options := script.WriteOptions{Mode: 0o644, Create: true, Truncate: true}
	obj, err := optionsObject(value)
	if obj == nil {
		return options, err
	}
	if encoding, _ := objectString(obj, "encoding"); encoding != "" && encoding != "utf8" {
		return options, invalidArgument("unsupported encoding")
	}
	options.Mkdir, _ = objectBool(obj, "mkdir")
	if create, ok := objectBool(obj, "create"); ok {
		options.Create = create
	}
	if truncate, ok := objectBool(obj, "truncate"); ok {
		options.Truncate = truncate
	}
	if mode, ok := objectInt64(obj, "mode"); ok && mode > 0 {
		options.Mode = os.FileMode(mode)
	}
	return options, nil
}
