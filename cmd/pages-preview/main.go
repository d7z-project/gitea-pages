package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"gopkg.d7z.net/gitea-pages/internal/app"
	"gopkg.d7z.net/gitea-pages/internal/httpserver"
)

type options struct {
	dir, data, listen, owner, repo string
	errorPage, assetsDir           string
	check, watch, debug            bool
}

func main() {
	var o options
	flag.StringVar(&o.dir, "dir", ".", "source directory")
	flag.StringVar(&o.data, "data-dir", "", "persistent preview volume")
	flag.StringVar(&o.errorPage, "error-page", "", "HTML error template")
	flag.StringVar(&o.assetsDir, "assets-dir", "", "public files served under /@gitea-pages/assets/")
	flag.StringVar(&o.listen, "listen", "127.0.0.1:8080", "preview address")
	flag.StringVar(&o.owner, "owner", "preview", "owner")
	flag.StringVar(&o.repo, "repo", ".pages", "repository")
	flag.BoolVar(&o.watch, "watch", false, "reload changes")
	flag.BoolVar(&o.check, "check", false, "validate and exit")
	flag.BoolVar(&o.debug, "debug", false, "enable loopback diagnostics")
	flag.Parse()
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	err := run(ctx, o)
	stop()
	if err != nil {
		slog.Error("pages preview", "error", err)
		os.Exit(1)
	}
}

func run(ctx context.Context, o options) error {
	rootDir, err := filepath.Abs(o.dir)
	if err != nil {
		return err
	}
	rootDir, err = filepath.EvalSymlinks(rootDir)
	if err != nil {
		return err
	}
	data := o.data
	if data == "" {
		data, err = os.MkdirTemp("", "pages-preview-")
		if err != nil {
			return err
		}
		defer func() { _ = os.RemoveAll(data) }()
	}
	data, err = filepath.Abs(data)
	if err != nil {
		return err
	}
	// Resolve the nearest existing ancestor before creating anything. A
	// symlinked parent can otherwise place the database inside the source.
	suffix, ancestor := "", data
	for {
		path, err := filepath.EvalSymlinks(ancestor)
		if err == nil {
			data = filepath.Join(path, suffix)
			break
		}
		if !errors.Is(err, os.ErrNotExist) || filepath.Dir(ancestor) == ancestor {
			return err
		}
		suffix = filepath.Join(filepath.Base(ancestor), suffix)
		ancestor = filepath.Dir(ancestor)
	}
	if rel, err := filepath.Rel(rootDir, data); err == nil && filepath.IsLocal(rel) {
		return errors.New("data-dir must be outside source directory")
	}
	management := ""
	if !o.check && o.debug {
		host, _, err := net.SplitHostPort(o.listen)
		if err != nil {
			return err
		}
		if !net.ParseIP(host).IsLoopback() {
			return errors.New("debug requires a loopback listener")
		}
		management = "127.0.0.1:0"
	}
	cfg := app.Config{
		Server: app.ServerConfig{ErrorPage: o.errorPage, Assets: app.AssetConfig{Directory: o.assetsDir}},
		Data:   app.DataConfig{Directory: data},
		Gitea:  app.GiteaConfig{DataNamespace: "preview"},
	}
	pages, err := app.Open(cfg, app.Options{Preview: true, EphemeralScriptData: o.data == "", Debug: management != ""})
	if err != nil {
		return err
	}
	defer pages.Close()
	var watcher *sourceWatcher
	if o.watch && !o.check {
		watcher, err = watchSource(rootDir)
		if err != nil {
			return fmt.Errorf("watch source directory: %w", err)
		}
		defer func() { _ = watcher.Close() }()
	}
	refresh := func(ctx context.Context) error {
		update, cancel := context.WithTimeout(ctx, 2*time.Minute)
		defer cancel()
		return pages.Preview(update, o.owner, o.repo, rootDir, o.check)
	}
	err = refresh(ctx)
	if o.check || err != nil && watcher == nil {
		return err
	}
	var lastError string
	if err != nil {
		slog.Warn("initial preview failed", "error", err)
		lastError = err.Error()
	}

	if _, port, err := net.SplitHostPort(o.listen); err == nil && port != "0" {
		slog.Info("preview URL", "url", "http://"+o.listen+app.PreviewPath(o.repo))
	}
	if watcher == nil {
		return httpserver.Listen(ctx, o.listen, management, pages, pages.Management())
	}
	watchCtx, cancelWatch := context.WithCancel(ctx)
	defer cancelWatch()
	done := make(chan error, 1)
	go func() {
		err := watcher.run(watchCtx, func(ctx context.Context) {
			err := refresh(ctx)
			if err == nil {
				lastError = ""
			} else if ctx.Err() == nil && err.Error() != lastError {
				slog.Warn("preview reload failed", "error", err)
				lastError = err.Error()
			}
		})
		done <- err
		cancelWatch()
	}()
	serveErr := httpserver.Listen(watchCtx, o.listen, management, pages, pages.Management())
	cancelWatch()
	return errors.Join(serveErr, <-done)
}
