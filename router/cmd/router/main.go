// Command router is the HTTP front door of llm-serve. It load-balances
// OpenAI-style completion requests across llama-server replicas.
package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/aadyantmaity/llm-serve/router/internal/backend"
	"github.com/aadyantmaity/llm-serve/router/internal/config"
	"github.com/aadyantmaity/llm-serve/router/internal/metrics"
	"github.com/aadyantmaity/llm-serve/router/internal/proxy"
)

func main() {
	if err := run(); err != nil {
		slog.Error("router exited", "err", err)
		os.Exit(1)
	}
}

func run() error {
	cfg, err := config.Load(os.Args[1:])
	if err != nil {
		return fmt.Errorf("config: %w", err)
	}

	// Cancelled on SIGTERM (Kubernetes pod shutdown) or SIGINT (Ctrl-C).
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, os.Interrupt)
	defer stop()

	if len(cfg.Backends) == 0 {
		return errors.New("only BACKENDS is supported so far")
	}
	b, err := backend.New(cfg.Backends[0])
	if err != nil {
		return err
	}
	mux := proxy.NewServer(b, cfg.Policy, metrics.New()).Handler()

	srv := &http.Server{
		Addr:    cfg.ListenAddr,
		Handler: mux,
		// Bound slow header uploads, but set no WriteTimeout: a streamed
		// completion can legitimately take minutes.
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       120 * time.Second,
	}

	errc := make(chan error, 1)
	go func() {
		slog.Info("router listening", "addr", cfg.ListenAddr, "policy", cfg.Policy)
		errc <- srv.ListenAndServe()
	}()

	select {
	case err := <-errc:
		return err
	case <-ctx.Done():
	}

	// Graceful shutdown: stop accepting new connections and wait for
	// in-flight requests (including streams) to finish, up to the timeout.
	slog.Info("shutting down", "timeout", cfg.ShutdownTimeout)
	shutdownCtx, cancel := context.WithTimeout(context.Background(), cfg.ShutdownTimeout)
	defer cancel()
	if err := srv.Shutdown(shutdownCtx); err != nil {
		return fmt.Errorf("shutdown: %w", err)
	}
	if err := <-errc; !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}
