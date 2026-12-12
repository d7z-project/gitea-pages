package main

import (
	"context"
	"flag"
	"log/slog"
	"os"
	"os/signal"
	"syscall"

	"gopkg.d7z.net/gitea-pages/internal/app"
	"gopkg.d7z.net/gitea-pages/internal/httpserver"
)

func main() {
	name := flag.String("config", "configs/gitea-pages.local.yaml", "server configuration")
	full := flag.Bool("full-sync", false, "run a full reconciliation on startup")
	flag.Parse()
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	cfg, err := app.LoadConfig(*name)
	if err == nil {
		err = serve(ctx, cfg, *full)
	}
	stop()
	if err != nil {
		slog.Error("pages server", "error", err)
		os.Exit(1)
	}
}

func serve(ctx context.Context, cfg app.Config, full bool) error {
	pages, err := app.Open(cfg, app.Options{})
	if err != nil {
		return err
	}
	defer pages.Close()
	if err = pages.StartSync(ctx, full); err != nil {
		return err
	}
	return httpserver.Listen(ctx, cfg.Server.Listen, cfg.Server.AdminListen, pages, pages.Management())
}
