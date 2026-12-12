package script

import (
	"cmp"
	"errors"
	"io"
	"io/fs"
	"os"
	"path"
	"slices"
	"strings"
	"time"

	"github.com/spf13/afero"
	mwstorage "gopkg.d7z.net/middleware/storage"
)

// Preserve the backend's child namespaces when applying validation or
// local atomic replacement policies.
type readOnlyStorage struct {
	afero.Fs
	root mwstorage.Storage
}

func (s readOnlyStorage) Child(parts ...string) mwstorage.Storage {
	root := s.root.Child(parts...)
	return readOnlyStorage{afero.NewReadOnlyFs(root), root}
}

type atomicStorage struct{ mwstorage.Storage }

func (s atomicStorage) Child(parts ...string) mwstorage.Storage {
	return atomicStorage{s.Storage.Child(parts...)}
}

type WriteOptions struct {
	Mkdir    bool
	Mode     os.FileMode
	Create   bool
	Truncate bool
}

func StoragePath(raw string, allowRoot bool) (string, error) {
	name := strings.ReplaceAll(raw, "\\", "/")
	name = strings.TrimSuffix(strings.TrimPrefix(name, "/"), "/")
	if allowRoot && (name == "" || raw == ".") {
		return ".", nil
	}
	if name == "." || !fs.ValidPath(name) {
		return "", mwstorage.ErrInvalidPath
	}
	return name, nil
}

func (options WriteOptions) MakeParent(store mwstorage.Storage, target string) error {
	if options.Mkdir {
		return store.MkdirAll(path.Dir(target), 0o755)
	}
	return nil
}

func (options WriteOptions) Flags() int {
	flags := os.O_WRONLY
	if options.Create {
		flags |= os.O_CREATE
	}
	if options.Truncate {
		flags |= os.O_TRUNC
	}
	return flags
}

func WriteFile(store mwstorage.Storage, target string, body io.Reader, options WriteOptions) error {
	if err := options.MakeParent(store, target); err != nil {
		return err
	}
	if _, ok := store.(atomicStorage); ok && options.Create && options.Truncate {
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
			modeErr = store.Chmod(name, options.Mode)
			syncErr = tmp.Sync()
		}
		if err = errors.Join(writeErr, modeErr, syncErr, tmp.Close()); err != nil {
			return err
		}
		return store.Rename(name, target)
	}
	file, err := store.OpenFile(target, options.Flags(), options.Mode)
	if err != nil {
		return err
	}
	_, err = io.Copy(file, body)
	return errors.Join(err, file.Close())
}

func CopyFile(store mwstorage.Storage, src, dest string) error {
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
	return WriteFile(store, dest, in, WriteOptions{Mode: 0o644, Create: true, Truncate: true})
}

func (b *Buffer) ReadFile(files afero.Fs, name string) ([]byte, error) {
	file, err := files.Open(name)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, &os.PathError{Op: "read", Path: name, Err: fs.ErrInvalid}
	}
	return b.ReadAll(file, info.Size(), b.limit)
}

// FileInfo snapshots the metadata returned by the backend on the I/O goroutine.
type FileInfo struct {
	Name, Path string
	Size       int64
	Mode       fs.FileMode
	ModTime    time.Time
}

func snapshot(name string, info fs.FileInfo) FileInfo {
	return FileInfo{Name: info.Name(), Path: name, Size: info.Size(), Mode: info.Mode(), ModTime: info.ModTime()}
}

func Stat(files afero.Fs, name string) (FileInfo, error) {
	info, err := files.Stat(name)
	if err != nil {
		return FileInfo{}, err
	}
	return snapshot(name, info), nil
}

func (b *Buffer) readDirectory(files afero.Fs, dir string, limit int) ([]FileInfo, error) {
	file, err := files.Open(dir)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	var entries []FileInfo
	for {
		batch, err := file.Readdir(min(256, limit-len(entries)+1))
		if len(batch) > limit-len(entries) {
			return nil, ErrLimit
		}
		if err != nil && !errors.Is(err, io.EOF) {
			return nil, err
		}
		var size int64
		for _, item := range batch {
			name := path.Join(dir, item.Name())
			size += int64(len(name) + len(item.Name()))
			entries = append(entries, snapshot(name, item))
		}
		if err := b.Grow(size); err != nil {
			return nil, err
		}
		if err != nil || len(batch) == 0 {
			break
		}
	}
	slices.SortFunc(entries, func(a, b FileInfo) int { return cmp.Compare(a.Name, b.Name) })
	return entries, nil
}

func (b *Buffer) ReadDir(files afero.Fs, target string, recursive bool) ([]FileInfo, error) {
	if !recursive {
		return b.readDirectory(files, target, MaxEntries)
	}
	remaining := MaxEntries
	var result []FileInfo
	var walk func(string) error
	walk = func(dir string) error {
		entries, err := b.readDirectory(files, dir, remaining)
		if err != nil {
			return err
		}
		remaining -= len(entries)
		for _, item := range entries {
			result = append(result, item)
			if item.Mode.IsDir() {
				if err := walk(item.Path); err != nil {
					return err
				}
			}
		}
		return nil
	}
	if err := walk(target); err != nil {
		return nil, err
	}
	return result, nil
}
