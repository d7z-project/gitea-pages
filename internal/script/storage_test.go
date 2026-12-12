package script

import (
	"errors"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/spf13/afero"
	"gopkg.d7z.net/middleware/storage"
)

func TestReadDirRecursive(t *testing.T) {
	files := afero.NewMemMapFs()
	if err := files.MkdirAll("root/sub", 0o755); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"root/z", "root/sub/file", "root/a"} {
		if err := afero.WriteFile(files, name, []byte("data"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	var limits Limits
	if err := limits.Prepare(); err != nil {
		t.Fatal(err)
	}
	b := NewPool(nil, limits, 1, 0).Resources().Buffer()
	defer b.Release()
	entries, err := b.ReadDir(files, "root", true)
	if err != nil {
		t.Fatal(err)
	}
	var paths []string
	for _, entry := range entries {
		paths = append(paths, entry.Path)
	}
	if !slices.Equal(paths, []string{"root/a", "root/sub", "root/sub/file", "root/z"}) {
		t.Errorf("recursive listing: %v", paths)
	}
	if _, err := b.ReadDir(files, "root/a", true); err == nil {
		t.Error("listing a regular file should return a directory error")
	}
}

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
	options := WriteOptions{Create: true, Truncate: true, Mkdir: true, Mode: 0o600}
	if err := WriteFile(files, "note", strings.NewReader("working"), options); err != nil {
		t.Fatal(err)
	}
	if err := CopyFile(files, "note", "note"); err != nil {
		t.Fatal(err)
	}
	data, err := afero.ReadFile(files, "note")
	if err != nil || string(data) != "working" {
		t.Fatalf("source after copying to itself %q: %v", data, err)
	}
	if err := CopyFile(files, "missing", "missing"); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("missing source: %v", err)
	}
	store := failingCommitStore{files, errors.New("backend commit failed")}
	if err := CopyFile(store, "note", "other"); !errors.Is(err, store.err) {
		t.Errorf("copy returned %v, want commit error", err)
	}
}
