package goja

import (
	"errors"
	"os"
	"strings"
	"testing"

	"github.com/spf13/afero"
	"gopkg.d7z.net/middleware/storage"
)

type failingCommitStore struct {
	storage.Storage
	err error
}

type failingCommitFile struct {
	afero.File
	err error
}

func (store failingCommitStore) OpenFile(name string, flags int, mode os.FileMode) (afero.File, error) {
	file, err := store.Storage.OpenFile(name, flags, mode)
	if err != nil {
		return nil, err
	}
	return failingCommitFile{file, store.err}, nil
}

func (file failingCommitFile) Close() error {
	return errors.Join(file.File.Close(), file.err)
}

func TestStorageCopyFile(t *testing.T) {
	root, err := storage.NewStorageFromURL("local://" + t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	files := root.Child("notes")
	options := storageWriteOptions{create: true, truncate: true, mkdir: true, mode: 0o600}
	if err := storageWriteFile(files, "note", strings.NewReader("working"), options); err != nil {
		t.Fatal(err)
	}
	if err := storageCopyFile(files, "note", "note"); err != nil {
		t.Fatal(err)
	}
	data, err := afero.ReadFile(files, "note")
	if err != nil || string(data) != "working" {
		t.Fatalf("source after copying to itself %q: %v", data, err)
	}
	if err := storageCopyFile(files, "missing", "missing"); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("missing source: %v", err)
	}
	store := failingCommitStore{files, errors.New("backend commit failed")}
	if err := storageCopyFile(store, "note", "other"); !errors.Is(err, store.err) {
		t.Errorf("copy returned %v, want commit error", err)
	}
}
