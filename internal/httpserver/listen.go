package httpserver

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"time"
)

// Listen serves the public and optional loopback management endpoints.
func Listen(ctx context.Context, public, management string, handler, diagnostics http.Handler) error {
	server := &http.Server{Handler: handler, ReadHeaderTimeout: 5 * time.Second, IdleTimeout: 60 * time.Second, MaxHeaderBytes: 64 << 10}
	listener, err := net.Listen("tcp", public)
	if err != nil {
		return err
	}
	defer func() { _ = listener.Close() }()
	if management != "" {
		admin, err := net.Listen("tcp", management)
		if err != nil {
			return err
		}
		defer func() { _ = admin.Close() }()
		if !admin.Addr().(*net.TCPAddr).IP.IsLoopback() {
			return errors.New("management endpoint requires loopback")
		}
		s := &http.Server{Handler: diagnostics, ReadHeaderTimeout: 3 * time.Second, WriteTimeout: 5 * time.Second}
		defer func() { _ = s.Close() }()
		go func() { _ = s.Serve(admin) }()
		slog.Info("pages management", "url", "http://"+admin.Addr().String())
	}
	slog.Info("pages listening", "address", listener.Addr())
	closed := make(chan error, 1)
	go func() { closed <- server.Serve(listener) }()
	select {
	case err = <-closed:
	case <-ctx.Done():
		stop, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		if server.Shutdown(stop) != nil {
			_ = server.Close()
		}
		err = <-closed
	}
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}
