package main

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/fsnotify/fsnotify"
)

const reloadDebounce = 120 * time.Millisecond

type sourceWatcher struct {
	*fsnotify.Watcher
	root string
	dirs map[string]fs.FileInfo
}

func watchSource(root string) (*sourceWatcher, error) {
	watcher, err := fsnotify.NewBufferedWatcher(64)
	if err != nil {
		return nil, err
	}
	w := &sourceWatcher{Watcher: watcher, root: root}
	// The parent reports changes at the source path even if the source itself is replaced.
	if err = w.Add(filepath.Dir(root)); err == nil {
		err = w.syncDirectories()
	}
	if err != nil {
		_ = w.Close()
		return nil, err
	}
	return w, nil
}

func (w *sourceWatcher) syncDirectories() error {
	previous := w.dirs
	current := make(map[string]fs.FileInfo, len(previous))
	watched := make(map[string]bool, len(previous))
	for _, name := range w.WatchList() {
		if name == filepath.Dir(w.root) {
			watched[name] = true
			continue
		}
		info, err := os.Lstat(name)
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		if old := previous[name]; err == nil && old != nil && os.SameFile(info, old) {
			watched[name] = true
			continue
		}
		// Remove watches on renamed directories before adding their new paths.
		if err := w.removeDirectory(name); err != nil {
			return err
		}
	}

	err := filepath.WalkDir(w.root, func(name string, d fs.DirEntry, walkErr error) error {
		if errors.Is(walkErr, fs.ErrNotExist) {
			return nil
		}
		if walkErr != nil {
			return walkErr
		}
		if !d.IsDir() {
			return nil
		}
		if name != w.root && d.Name() == ".git" {
			return fs.SkipDir
		}
		info, err := d.Info()
		if errors.Is(err, fs.ErrNotExist) {
			return fs.SkipDir
		}
		if err != nil {
			return err
		}
		if !watched[name] {
			err := w.Add(name)
			if errors.Is(err, fs.ErrNotExist) {
				return fs.SkipDir
			}
			if err != nil {
				return err
			}
		}

		current[name] = info
		return nil
	})
	if err != nil {
		return err
	}
	for name := range watched {
		if current[name] == nil && name != filepath.Dir(w.root) {
			if err := w.removeDirectory(name); err != nil {
				return err
			}
		}
	}
	w.dirs = current
	return nil
}

func (w *sourceWatcher) removeDirectory(name string) error {
	err := w.Remove(name)
	// Inotify may have discarded the kernel watch before delivering its removal event.
	if errors.Is(err, fsnotify.ErrNonExistentWatch) || errors.Is(err, syscall.EINVAL) {
		return nil
	}
	return err
}

func (w *sourceWatcher) run(ctx context.Context, reload func(context.Context)) error {
	var timer *time.Timer
	var due <-chan time.Time
	directoriesChanged := false
	defer func() {
		if timer != nil {
			timer.Stop()
		}
	}()
	schedule := func() {
		if timer == nil {
			timer = time.NewTimer(reloadDebounce)
		} else {
			timer.Reset(reloadDebounce)
		}
		due = timer.C
	}

	const structural = fsnotify.Create | fsnotify.Remove | fsnotify.Rename
	for {
		select {
		case <-ctx.Done():
			return nil
		case event, ok := <-w.Events:
			if !ok {
				return errors.New("source watcher stopped")
			}
			if event.Op&(structural|fsnotify.Write) == 0 {
				continue
			}
			relative, err := filepath.Rel(w.root, event.Name)
			if err != nil || !filepath.IsLocal(relative) {
				continue
			}
			if relative != "." && strings.Contains("/"+filepath.ToSlash(relative)+"/", "/.git/") {
				continue
			}
			directoriesChanged = directoriesChanged || event.Op&structural != 0
			schedule()
		case err, ok := <-w.Errors:
			if !ok {
				return errors.New("source watcher stopped")
			}
			if !errors.Is(err, fsnotify.ErrEventOverflow) {
				return fmt.Errorf("watch source: %w", err)
			}
			slog.Warn("source watcher overflowed", "path", w.root)
			directoriesChanged = true
			schedule()
		case <-due:
			due = nil
			if directoriesChanged {
				if err := w.syncDirectories(); err != nil {
					return fmt.Errorf("update source watches: %w", err)
				}
				directoriesChanged = false
			}
			if w.dirs[w.root] != nil && ctx.Err() == nil {
				reload(ctx)
			}
		}
	}
}
