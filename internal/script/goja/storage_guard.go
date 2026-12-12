package goja

import (
	"io/fs"
	"os"
	"time"

	"github.com/spf13/afero"
	"gopkg.d7z.net/middleware/storage"
)

type gatedStorage struct {
	storage.Storage
	writable      func() bool
	atomicReplace bool
}

func (s gatedStorage) Child(p ...string) storage.Storage { s.Storage = s.Storage.Child(p...); return s }

func (s gatedStorage) Create(n string) (afero.File, error) {
	if !s.writable() {
		return nil, fs.ErrPermission
	}
	return s.Storage.Create(n)
}

func (s gatedStorage) OpenFile(n string, f int, m os.FileMode) (afero.File, error) {
	if f != os.O_RDONLY && !s.writable() {
		return nil, fs.ErrPermission
	}
	return s.Storage.OpenFile(n, f, m)
}

func (s gatedStorage) Mkdir(n string, m os.FileMode) error {
	if !s.writable() {
		return fs.ErrPermission
	}
	return s.Storage.Mkdir(n, m)
}

func (s gatedStorage) MkdirAll(n string, m os.FileMode) error {
	if !s.writable() {
		return fs.ErrPermission
	}
	return s.Storage.MkdirAll(n, m)
}

func (s gatedStorage) Remove(n string) error {
	if !s.writable() {
		return fs.ErrPermission
	}
	return s.Storage.Remove(n)
}

func (s gatedStorage) RemoveAll(n string) error {
	if !s.writable() {
		return fs.ErrPermission
	}
	return s.Storage.RemoveAll(n)
}

func (s gatedStorage) Rename(a, b string) error {
	if !s.writable() {
		return fs.ErrPermission
	}
	return s.Storage.Rename(a, b)
}

func (s gatedStorage) Chmod(n string, m os.FileMode) error {
	if !s.writable() {
		return fs.ErrPermission
	}
	return s.Storage.Chmod(n, m)
}

func (s gatedStorage) Chown(n string, u, g int) error {
	if !s.writable() {
		return fs.ErrPermission
	}
	return s.Storage.Chown(n, u, g)
}

func (s gatedStorage) Chtimes(n string, a, m time.Time) error {
	if !s.writable() {
		return fs.ErrPermission
	}
	return s.Storage.Chtimes(n, a, m)
}
