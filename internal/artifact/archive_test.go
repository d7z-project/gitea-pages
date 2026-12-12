// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package artifact

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

type testTarEntry struct {
	name string
	kind byte
	body string
	link string
	mode int64
	size int64
}

func testArchiveLimits() Limits {
	return Limits{MaxTarGzBytes: 100 * 1024 * 1024, MaxSiteBytes: 512 * 1024 * 1024, MaxFileBytes: 100 * 1024 * 1024, MaxEntries: 10_000}
}

func makeArchive(t *testing.T, entries ...testTarEntry) *os.File {
	t.Helper()
	f, err := os.CreateTemp(t.TempDir(), "site-*.tar.gz")
	if err != nil {
		t.Fatal(err)
	}
	gz := gzip.NewWriter(f)
	tw := tar.NewWriter(gz)
	for _, e := range entries {
		h := &tar.Header{Name: e.name, Typeflag: e.kind, Mode: e.mode}
		if e.kind == tar.TypeReg {
			h.Size = int64(len(e.body))
		}
		if e.kind == tar.TypeSymlink {
			h.Size = e.size
		}
		if e.kind == tar.TypeSymlink {
			h.Linkname = e.link
		}
		if err := tw.WriteHeader(h); err != nil {
			t.Fatal(err)
		}
		if e.kind == tar.TypeReg {
			if _, err := tw.Write([]byte(e.body)); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	f, err = os.Open(f.Name())
	if err != nil {
		t.Fatal(err)
	}
	return f
}

func TestExtractTarGzPreservesSafeFilesAndSymlinks(t *testing.T) {
	f := makeArchive(t,
		testTarEntry{name: "index.html", kind: tar.TypeReg, body: "ok", mode: 0o755},
		testTarEntry{name: "assets/logo", kind: tar.TypeSymlink, link: "../missing/logo"},
		testTarEntry{name: "root", kind: tar.TypeSymlink, link: "."},
	)
	defer func() { _ = f.Close() }()
	target := filepath.Join(t.TempDir(), "site")
	if err := Extract(t.Context(), f, target, testArchiveLimits(), nil); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(filepath.Join(target, "index.html"))
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o644 {
		t.Fatalf("file mode = %o", info.Mode().Perm())
	}
	link, err := os.Readlink(filepath.Join(target, "assets/logo"))
	if err != nil {
		t.Fatal(err)
	}
	if link != "../missing/logo" {
		t.Fatalf("link = %q", link)
	}
	link, err = os.Readlink(filepath.Join(target, "root"))
	if err != nil {
		t.Fatal(err)
	}
	if link != "." {
		t.Fatalf("root link = %q", link)
	}
	entries, err := os.ReadDir(target)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 3 || entries[0].Name() != "assets" || entries[1].Name() != "index.html" || entries[2].Name() != "root" {
		t.Fatalf("extracted entries = %v", entries)
	}
}

func TestExtractTarGzHonorsDeploymentCancellation(t *testing.T) {
	f := makeArchive(t, testTarEntry{name: "index.html", kind: tar.TypeReg, body: "ok"})
	defer func() { _ = f.Close() }()
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := Extract(ctx, f, filepath.Join(t.TempDir(), "site"), testArchiveLimits(), nil); err != context.Canceled {
		t.Fatalf("error = %v, want context cancellation", err)
	}
}

func TestExtractTarGzUsesSynchronizedLimits(t *testing.T) {
	f := makeArchive(t, testTarEntry{name: "index.html", kind: tar.TypeReg, body: "too large"})
	defer func() { _ = f.Close() }()
	limits := testArchiveLimits()
	limits.MaxFileBytes = 4
	if err := Extract(t.Context(), f, filepath.Join(t.TempDir(), "site"), limits, nil); err == nil {
		t.Fatal("archive exceeded the synchronized file limit")
	}
}

func TestExtractTarGzRejectsUnsafeEntries(t *testing.T) {
	tests := []struct {
		name    string
		entries []testTarEntry
	}{
		{name: "path escapes root", entries: []testTarEntry{
			{name: "../index.html", kind: tar.TypeReg, body: "bad"},
		}},
		{name: "case collision", entries: []testTarEntry{
			{name: "index.html", kind: tar.TypeReg, body: "ok"},
			{name: "INDEX.HTML", kind: tar.TypeReg, body: "same"},
		}},
		{name: "unicode collision", entries: []testTarEntry{
			{name: "e\u0301.html", kind: tar.TypeReg, body: "one"},
			{name: "é.html", kind: tar.TypeReg, body: "two"},
		}},
		{name: "path depth", entries: []testTarEntry{
			{name: strings.Repeat("a/", maxPathDepth) + "index.html", kind: tar.TypeReg, body: "deep"},
		}},
		{name: "control path", entries: []testTarEntry{
			{name: "bad\nname", kind: tar.TypeReg, body: "bad"},
		}},
		{name: "windows volume", entries: []testTarEntry{
			{name: "C:evil.html", kind: tar.TypeReg, body: "bad"},
		}},
		{name: "symlink control target", entries: []testTarEntry{
			{name: "index.html", kind: tar.TypeReg, body: "ok"},
			{name: "asset", kind: tar.TypeSymlink, link: "bad\nname"},
		}},
		{name: "symlink windows volume", entries: []testTarEntry{
			{name: "index.html", kind: tar.TypeReg, body: "ok"},
			{name: "asset", kind: tar.TypeSymlink, link: "C:secret"},
		}},
		{name: "symlink data", entries: []testTarEntry{
			{name: "index.html", kind: tar.TypeReg, body: "ok"},
			{name: "asset", kind: tar.TypeSymlink, link: "index.html", size: 1},
		}},
		{name: "file parent", entries: []testTarEntry{
			{name: "assets", kind: tar.TypeReg, body: "file"},
			{name: "assets/logo", kind: tar.TypeReg, body: "bad"},
		}},
		{name: "symlink parent", entries: []testTarEntry{
			{name: "assets", kind: tar.TypeSymlink, link: "target"},
			{name: "assets/logo", kind: tar.TypeReg, body: "bad"},
		}},
		{name: "symlink enters file", entries: []testTarEntry{
			{name: "index.html", kind: tar.TypeReg, body: "ok"},
			{name: "asset", kind: tar.TypeSymlink, link: "index.html/child"},
		}},
		{name: "symlink escapes root", entries: []testTarEntry{
			{name: "index.html", kind: tar.TypeReg, body: "ok"},
			{name: "asset", kind: tar.TypeSymlink, link: "../outside"},
		}},
		{name: "symlink loop", entries: []testTarEntry{
			{name: "index.html", kind: tar.TypeReg, body: "ok"},
			{name: "a", kind: tar.TypeSymlink, link: "b"},
			{name: "b", kind: tar.TypeSymlink, link: "a"},
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := makeArchive(t, tt.entries...)
			defer func() { _ = f.Close() }()
			if err := Extract(t.Context(), f, filepath.Join(t.TempDir(), "site"), testArchiveLimits(), nil); err == nil {
				t.Fatal("expected archive rejection")
			}
		})
	}
}

func TestExtractTarGzRejectsConcatenatedGzipMembers(t *testing.T) {
	first := makeArchive(t, testTarEntry{name: "index.html", kind: tar.TypeReg, body: "one"})
	defer func() { _ = first.Close() }()
	firstData, err := io.ReadAll(first)
	if err != nil {
		t.Fatal(err)
	}
	second := makeArchive(t, testTarEntry{name: "index.html", kind: tar.TypeReg, body: "two"})
	defer func() { _ = second.Close() }()
	secondData, err := io.ReadAll(second)
	if err != nil {
		t.Fatal(err)
	}
	joined := append([]byte(nil), firstData...)
	joined = append(joined, secondData...)
	archive := filepath.Join(t.TempDir(), "joined.tar.gz")
	if err := os.WriteFile(archive, joined, 0o600); err != nil {
		t.Fatal(err)
	}
	f, err := os.Open(archive)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	if err := Extract(t.Context(), f, filepath.Join(t.TempDir(), "site"), testArchiveLimits(), nil); err == nil {
		t.Fatal("expected concatenated gzip rejection")
	}
}

func TestExtractTarGzRejectsInvalidTarTail(t *testing.T) {
	archive := makeArchive(t, testTarEntry{name: "index.html", kind: tar.TypeReg, body: "one"})
	defer func() { _ = archive.Close() }()
	data, err := io.ReadAll(archive)
	if err != nil {
		t.Fatal(err)
	}
	// Append a nonzero byte or enough zero padding to exceed the expanded
	// TAR limit. Both cases must fail after the TAR reader reaches the end.
	reader, err := gzip.NewReader(bytes.NewReader(data))
	if err != nil {
		t.Fatal(err)
	}
	decompressed, err := io.ReadAll(reader)
	if closeErr := reader.Close(); closeErr != nil {
		t.Fatal(closeErr)
	}
	if err != nil {
		t.Fatal(err)
	}
	limits := Limits{MaxTarGzBytes: 64 << 10, MaxSiteBytes: 64 << 10, MaxFileBytes: 64 << 10, MaxEntries: 4}
	maxTar, err := limits.maxTarBytes()
	if err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		name, message string
		tail          []byte
	}{
		{name: "nonzero", tail: []byte{1}, message: "non-zero data after TAR end"},
		{name: "oversized padding", tail: make([]byte, maxTar), message: "TAR data exceeds"},
	} {
		t.Run(test.name, func(t *testing.T) {
			file, err := os.Create(filepath.Join(t.TempDir(), "site.tar.gz"))
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = file.Close() }()
			gz := gzip.NewWriter(file)
			if _, err := gz.Write(decompressed); err != nil {
				t.Fatal(err)
			}
			if _, err := gz.Write(test.tail); err != nil {
				t.Fatal(err)
			}
			if err := gz.Close(); err != nil {
				t.Fatal(err)
			}
			if err := Extract(t.Context(), file, filepath.Join(t.TempDir(), "site"), limits, nil); err == nil || !strings.Contains(err.Error(), test.message) {
				t.Fatalf("unexpected archive error: %v", err)
			}
		})
	}
}
