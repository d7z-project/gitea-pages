package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestWatchSourceIgnoresIdleAndGitChanges(t *testing.T) {
	parent := t.TempDir()
	root := filepath.Join(parent, "site")
	if err := os.MkdirAll(filepath.Join(root, ".git"), 0o700); err != nil {
		t.Fatal(err)
	}
	reloaded := watchReloads(t, root)

	for _, filename := range []string{filepath.Join(root, ".git", "index"), filepath.Join(parent, "outside")} {
		if err := os.WriteFile(filename, []byte("ignored"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	select {
	case <-reloaded:
		t.Fatal("idle or ignored changes triggered a reload")
	case <-time.After(5 * reloadDebounce):
	}
}

func TestWatchSourceFollowsDirectoryMovesAndAtomicSave(t *testing.T) {
	root := t.TempDir()
	nested := filepath.Join(root, "first", "nested")
	if err := os.MkdirAll(nested, 0o700); err != nil {
		t.Fatal(err)
	}
	reloaded := watchReloads(t, root)
	awaitReload := func() {
		t.Helper()
		select {
		case <-reloaded:
		case <-time.After(5 * time.Second):
			t.Fatal("source change did not trigger a reload")
		}
	}

	tmp := filepath.Join(nested, "index.tmp")
	index := filepath.Join(nested, "index.html")
	if err := os.WriteFile(tmp, []byte("first"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(tmp, index); err != nil {
		t.Fatal(err)
	}
	awaitReload()

	second := filepath.Join(root, "second")
	if err := os.Rename(filepath.Join(root, "first"), second); err != nil {
		t.Fatal(err)
	}
	awaitReload()
	if err := os.WriteFile(filepath.Join(second, "nested", "index.html"), []byte("updated"), 0o600); err != nil {
		t.Fatal(err)
	}
	awaitReload()

	created := filepath.Join(root, "new", "nested")
	if err := os.MkdirAll(created, 0o700); err != nil {
		t.Fatal(err)
	}
	awaitReload()
	if err := os.WriteFile(filepath.Join(created, "index.html"), []byte("new"), 0o600); err != nil {
		t.Fatal(err)
	}
	awaitReload()
	if err := os.RemoveAll(filepath.Join(root, "new")); err != nil {
		t.Fatal(err)
	}
	awaitReload()
}

func TestWatchSourceKeepsChangesDuringReload(t *testing.T) {
	root := t.TempDir()
	file := filepath.Join(root, "index.html")
	write := func(content string) {
		t.Helper()
		if err := os.WriteFile(file, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write("initial")
	revisions := make(chan string, 4)
	continueReload := make(chan struct{})
	watchForTest(t, root, func(ctx context.Context) {
		body, err := os.ReadFile(file)
		if err != nil {
			t.Error(err)
			return
		}
		select {
		case revisions <- string(body):
		case <-ctx.Done():
			return
		}
		if string(body) == "first" {
			select {
			case <-continueReload:
			case <-ctx.Done():
			}
		}
	})
	waitFor := func(want string) {
		t.Helper()
		for {
			select {
			case got := <-revisions:
				if got == want {
					return
				}
			case <-time.After(5 * time.Second):
				t.Fatalf("reload did not observe %q", want)
			}
		}
	}
	write("first")
	waitFor("first")
	write("second")
	close(continueReload)
	waitFor("second")
}

func watchReloads(t *testing.T, root string) <-chan struct{} {
	t.Helper()
	reloaded := make(chan struct{}, 1)
	watchForTest(t, root, func(context.Context) {
		select {
		case reloaded <- struct{}{}:
		default:
		}
	})
	return reloaded
}

func watchForTest(t *testing.T, root string, reload func(context.Context)) {
	t.Helper()
	// Resolve aliases such as /var on macOS, as the preview command does.
	root, err := filepath.EvalSymlinks(root)
	if err != nil {
		t.Fatal(err)
	}
	w, err := watchSource(root)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- w.run(ctx, reload) }()
	t.Cleanup(func() {
		cancel()
		if err := errors.Join(<-done, w.Close()); err != nil {
			t.Error(err)
		}
	})
}
