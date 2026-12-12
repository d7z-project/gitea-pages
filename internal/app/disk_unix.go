//go:build !windows

package app

import "os"

func syncFile(f *os.File) error { return f.Sync() }
