package main

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestPreviewRejectsDataDirectoryUnderSymlinkedSource(t *testing.T) {
	root := t.TempDir()
	alias := filepath.Join(t.TempDir(), "alias")
	if err := os.Symlink(root, alias); err != nil {
		if errors.Is(err, os.ErrPermission) {
			t.Skip(err)
		}
		t.Fatal(err)
	}
	err := run(t.Context(), options{dir: root, data: filepath.Join(alias, "new-data"), check: true})
	if err == nil || !strings.Contains(err.Error(), "data-dir must be outside source directory") {
		t.Fatalf("unexpected preview error: %v", err)
	}
	if _, err := os.Stat(filepath.Join(root, "new-data")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("preview created files under the source: %v", err)
	}
}
