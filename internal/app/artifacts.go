package app

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"time"

	"gopkg.d7z.net/gitea-pages/internal/artifact"
)

type releaseMetadata struct {
	Digest, Fingerprint string
	CompressedBytes     int64
	ExpandedBytes       int64
	MaxFileBytes        int64
	Entries             int
}

type releaseStore struct {
	mu      sync.Mutex
	entries map[string]storedRelease
	pins    map[string]int
	bytes   int64
}

type storedRelease struct {
	bytes    int64
	verified *releaseMetadata
}

type stagedRelease struct {
	app   *App
	dir   string
	bytes int64
}

func (s *stagedRelease) reserve(size int64) error {
	a := s.app
	for attempt := 0; attempt < 2; attempt++ {
		a.releases.mu.Lock()
		if size == 0 || size <= a.cfg.Data.MaxReleaseStorageBytes-a.releases.bytes {
			a.releases.bytes += size
			s.bytes += size
			a.releases.mu.Unlock()
			return nil
		}
		a.releases.mu.Unlock()
		if attempt == 0 {
			a.collect()
		}
	}
	return fmt.Errorf("%w: limit %d bytes", errReleaseStorageLimit, a.cfg.Data.MaxReleaseStorageBytes)
}

func (a *App) install(ctx context.Context, id int64, expected string, limits artifact.Limits, writeArchive func(io.Writer) (string, error)) (tree, digest string, unpin func(), err error) {
	if id <= 0 || expected != "" && !artifact.ValidDigest(expected) {
		return "", "", nil, errInvalid
	}
	var releasePin func()
	defer func() {
		if err != nil && releasePin != nil {
			releasePin()
		}
	}()
	local := func(digest string) (string, error) {
		releasePin = a.pinContent(id, digest)
		dst := a.release(id, digest)
		tree, err := a.localRelease(ctx, dst, digest, limits)
		if errors.Is(err, errCorrupt) {
			a.releases.mu.Lock()
			err = a.releases.removeLocked(dst)
			a.releases.mu.Unlock()
			if err == nil {
				err = fs.ErrNotExist
			}
		}
		return tree, err
	}
	if expected != "" {
		if tree, err = local(expected); !errors.Is(err, fs.ErrNotExist) {
			return tree, expected, releasePin, err
		}
	}
	dir, err := os.MkdirTemp(filepath.Join(a.cfg.Data.Directory, "staging"), "artifact-")
	if err != nil {
		return "", "", nil, err
	}
	stage := stagedRelease{app: a, dir: dir}
	defer stage.discard()
	pack, err := os.Create(filepath.Join(dir, "archive"))
	if err != nil {
		return "", "", nil, err
	}
	defer func() {
		if stage.dir != "" {
			_ = pack.Close()
		}
	}()
	digest, err = writeArchive(archiveWriter{ctx: ctx, file: pack, stage: &stage})
	if err != nil {
		return "", "", nil, err
	}
	if !artifact.ValidDigest(digest) || expected != "" && expected != digest {
		return "", "", nil, errInvalid
	}
	if expected == "" {
		if tree, err = local(digest); !errors.Is(err, fs.ErrNotExist) {
			return tree, digest, releasePin, err
		}
	}
	dst := a.release(id, digest)
	if err = stage.commit(ctx, pack, dst, digest, limits); err != nil {
		return "", "", nil, err
	}
	return filepath.Join(dst, "tree"), digest, releasePin, nil
}

func (s *stagedRelease) discard() {
	if s.dir == "" {
		return
	}
	cleanup := os.RemoveAll(s.dir)
	s.app.releases.mu.Lock()
	if cleanup == nil {
		s.app.releases.bytes -= s.bytes
	} else {
		s.app.releases.entries[s.dir] = storedRelease{bytes: s.bytes}
	}
	s.app.releases.mu.Unlock()
	if cleanup != nil {
		slog.Warn("remove release staging directory", "error", cleanup)
	}
}

func (s *stagedRelease) commit(ctx context.Context, pack *os.File, dst, digest string, limits artifact.Limits) error {
	dir := s.dir
	store := &s.app.releases
	tree := filepath.Join(dir, "tree")
	if err := artifact.Extract(ctx, pack, tree, limits, s.reserve); err != nil {
		var pe *os.PathError
		if errors.As(err, &pe) || errors.Is(err, errReleaseStorageLimit) || ctx.Err() != nil {
			return err
		}
		return fmt.Errorf("%w: %w", errInvalid, err)
	}
	if err := syncTree(tree); err != nil {
		return err
	}
	stat, err := pack.Stat()
	if err != nil {
		return err
	}
	if err = pack.Close(); err != nil {
		return err
	}
	if err = os.Remove(pack.Name()); err != nil {
		return err
	}
	store.mu.Lock()
	store.bytes -= stat.Size()
	s.bytes -= stat.Size()
	store.mu.Unlock()
	meta, err := measureTree(ctx, tree, limits)
	if err != nil {
		return err
	}
	meta.Digest, meta.CompressedBytes = digest, stat.Size()
	manifest, err := json.Marshal(meta)
	if err != nil {
		return err
	}
	if err = s.reserve(int64(len(manifest))); err != nil {
		return err
	}
	if err = writeSync(filepath.Join(dir, "complete"), manifest); err != nil {
		return err
	}
	if err = os.MkdirAll(filepath.Dir(dst), 0o700); err != nil {
		return err
	}
	if err = syncPath(dir); err != nil {
		return err
	}
	if err = ctx.Err(); err != nil {
		return err
	}
	if err = os.Rename(dir, dst); err != nil {
		return err
	}
	store.mu.Lock()
	store.entries[dst] = storedRelease{bytes: s.bytes, verified: &meta}
	store.mu.Unlock()
	s.dir = ""
	return errors.Join(syncPath(filepath.Dir(dst)), syncPath(filepath.Dir(filepath.Dir(dst))))
}

type archiveWriter struct {
	ctx   context.Context
	file  *os.File
	stage *stagedRelease
}

func (w archiveWriter) Write(p []byte) (int, error) {
	if err := w.ctx.Err(); err != nil {
		return 0, err
	}
	if err := w.stage.reserve(int64(len(p))); err != nil {
		return 0, err
	}
	return w.file.Write(p)
}

var errCorrupt = errors.New("installed artifact is corrupted")

// localRelease verifies a restored tree once, then checks newer limits using its installation metadata.
func (a *App) localRelease(ctx context.Context, dir, digest string, limits artifact.Limits) (string, error) {
	a.releases.mu.Lock()
	entry, exists := a.releases.entries[dir]
	a.releases.mu.Unlock()
	if !exists {
		return "", fs.ErrNotExist
	}
	tree := filepath.Join(dir, "tree")
	meta := entry.verified
	if meta == nil {
		data, err := os.ReadFile(filepath.Join(dir, "complete"))
		if errors.Is(err, fs.ErrNotExist) {
			return "", errCorrupt
		}
		if err != nil {
			return "", err
		}
		var expected releaseMetadata
		if err = json.Unmarshal(data, &expected); err != nil || expected.Digest != digest || expected.CompressedBytes < 1 || expected.CompressedBytes > archiveLimits.MaxTarGzBytes || !artifact.ValidDigest(expected.Fingerprint) {
			return "", errCorrupt
		}
		actual, err := measureTree(ctx, tree, archiveLimits)
		actual.Digest, actual.CompressedBytes = digest, expected.CompressedBytes
		if errors.Is(err, fs.ErrNotExist) || errors.Is(err, errInvalid) || err == nil && actual != expected {
			return "", errCorrupt
		}
		if err != nil {
			return "", err
		}
		meta = &actual
		a.releases.mu.Lock()
		entry.verified = meta
		a.releases.entries[dir] = entry
		a.releases.mu.Unlock()
	}
	if meta.CompressedBytes > limits.MaxTarGzBytes || meta.ExpandedBytes > limits.MaxSiteBytes || meta.MaxFileBytes > limits.MaxFileBytes || meta.Entries > limits.MaxEntries {
		return "", errInvalid
	}
	return tree, nil
}

func measureTree(ctx context.Context, root string, limits artifact.Limits) (releaseMetadata, error) {
	var meta releaseMetadata
	hash := sha256.New()
	err := filepath.WalkDir(root, func(name string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if err = ctx.Err(); err != nil {
			return err
		}
		if name == root {
			if !d.IsDir() {
				return errInvalid
			}
			return nil
		}
		meta.Entries++
		if meta.Entries > limits.MaxEntries {
			return errInvalid
		}
		relative, err := filepath.Rel(root, name)
		if err != nil {
			return err
		}
		_, _ = fmt.Fprintf(hash, "%s\x00%d\x00", filepath.ToSlash(relative), d.Type())
		if d.Type()&os.ModeSymlink != 0 {
			target, err := os.Readlink(name)
			if err != nil {
				return err
			}
			_, _ = fmt.Fprint(hash, target, "\x00")
			return nil
		}
		if d.IsDir() {
			return nil
		}
		if !d.Type().IsRegular() {
			return errInvalid
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		meta.ExpandedBytes += info.Size()
		meta.MaxFileBytes = max(meta.MaxFileBytes, info.Size())
		if meta.ExpandedBytes > limits.MaxSiteBytes || meta.MaxFileBytes > limits.MaxFileBytes || info.Mode()&(0o111|os.ModeSetuid|os.ModeSetgid|os.ModeSticky) != 0 {
			return errInvalid
		}
		_, _ = fmt.Fprintf(hash, "%d\x00", info.Size())
		file, err := os.Open(name)
		if err != nil {
			return err
		}
		_, err = io.Copy(hash, file)
		return errors.Join(err, file.Close())
	})
	meta.Fingerprint = hex.EncodeToString(hash.Sum(nil))
	return meta, err
}

func (a *App) release(id int64, sha string) string {
	return filepath.Join(a.cfg.Data.Directory, "releases", strconv.FormatInt(id, 10), sha)
}

func (a *App) loadReleaseInventory() error {
	root := filepath.Join(a.cfg.Data.Directory, "releases")
	return filepath.WalkDir(root, func(name string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !d.IsDir() || name == root || filepath.Dir(name) == root {
			return nil
		}
		var size int64
		if err = filepath.WalkDir(name, func(path string, entry fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if entry.Type().IsRegular() {
				info, err := entry.Info()
				if err != nil {
					return err
				}
				size += info.Size()
			}
			return nil
		}); err != nil {
			return err
		}
		a.releases.bytes += size
		a.releases.entries[name] = storedRelease{bytes: size}
		return fs.SkipDir
	})
}

func syncTree(root string) error {
	var dirs []string
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			dirs = append(dirs, path)
			return nil
		}
		if d.Type().IsRegular() {
			return syncPath(path)
		}
		return nil
	})
	if err != nil {
		return err
	}
	for i := len(dirs) - 1; i >= 0; i-- {
		if err = syncPath(dirs[i]); err != nil {
			return err
		}
	}
	return nil
}

func syncPath(name string) error {
	f, err := os.Open(name)
	if err != nil {
		return err
	}
	return errors.Join(syncFile(f), f.Close())
}

func writeSync(name string, body []byte) error {
	f, err := os.OpenFile(name, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	_, err = f.Write(body)
	return errors.Join(err, f.Sync(), f.Close())
}

func packDirectory(ctx context.Context, root string, dst io.Writer) (string, error) {
	base, err := os.OpenRoot(root)
	if err != nil {
		return "", err
	}
	defer func() { _ = base.Close() }()
	hash := sha256.New()
	gz := gzip.NewWriter(io.MultiWriter(dst, hash))
	tarw := tar.NewWriter(gz)
	count := 0
	var total int64
	err = fs.WalkDir(base.FS(), ".", func(name string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if err = ctx.Err(); err != nil {
			return err
		}
		if name == "." {
			return nil
		}
		if d.Name() == ".git" {
			if d.IsDir() {
				return fs.SkipDir
			}
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		count++
		if count > archiveLimits.MaxEntries {
			return errInvalid
		}
		link := ""
		if d.Type()&os.ModeSymlink != 0 {
			link, err = base.Readlink(name)
			if err != nil {
				return err
			}
		} else if !info.IsDir() && !info.Mode().IsRegular() {
			return fmt.Errorf("unsupported file %q", name)
		}
		h, err := tar.FileInfoHeader(info, link)
		if err != nil {
			return err
		}
		h.Name = name
		h.Mode = 0o644
		if info.IsDir() {
			h.Mode = 0o755
		}
		h.ModTime = time.Unix(0, 0)
		h.AccessTime, h.ChangeTime = time.Time{}, time.Time{}
		h.Uid, h.Gid, h.Uname, h.Gname = 0, 0, "", ""
		if err = tarw.WriteHeader(h); err != nil {
			return err
		}
		if !info.Mode().IsRegular() {
			return nil
		}
		total += info.Size()
		if info.Size() > archiveLimits.MaxFileBytes || total > archiveLimits.MaxSiteBytes {
			return errInvalid
		}
		file, err := base.Open(name)
		if err != nil {
			return err
		}
		defer func() { _ = file.Close() }()
		_, err = io.CopyN(tarw, file, info.Size())
		after, statErr := base.Stat(name)
		if statErr != nil || !os.SameFile(info, after) || after.Size() != info.Size() || !after.ModTime().Equal(info.ModTime()) {
			return errors.New("preview source changed while packing")
		}
		return err
	})
	if err = errors.Join(err, tarw.Close(), gz.Close()); err != nil {
		return "", err
	}
	return hex.EncodeToString(hash.Sum(nil)), nil
}

// pinContent covers the gap between creating an artifact and publishing its release reference.
func (a *App) pinContent(id int64, sha string) func() {
	location := a.release(id, sha)
	a.releases.mu.Lock()
	a.releases.pins[location]++
	a.releases.mu.Unlock()
	return func() {
		a.releases.mu.Lock()
		a.releases.pins[location]--
		if a.releases.pins[location] == 0 {
			delete(a.releases.pins, location)
		}
		a.releases.mu.Unlock()
	}
}

func (a *App) collect() {
	a.releases.mu.Lock()
	defer a.releases.mu.Unlock()
	a.mu.RLock()
	keep := make(map[string]bool)
	for dir := range a.releases.pins {
		keep[dir] = true
	}
	for id, r := range a.records {
		if r.Active != nil {
			keep[a.release(id, r.Active.Site.TarGzSHA256)] = true
		}
	}
	for _, r := range a.active {
		keep[filepath.Dir(r.dir)] = true
	}
	for r := range a.retired {
		keep[filepath.Dir(r.dir)] = true
	}
	a.mu.RUnlock()
	for dir := range a.releases.entries {
		if !keep[dir] {
			if err := a.releases.removeLocked(dir); err != nil {
				slog.Warn("remove inactive release", "error", err)
			}
		}
	}
}

func (store *releaseStore) removeLocked(dir string) error {
	if err := os.RemoveAll(dir); err != nil {
		return err
	}
	store.bytes -= store.entries[dir].bytes
	delete(store.entries, dir)
	return nil
}
