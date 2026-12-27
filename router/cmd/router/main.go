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
	"github.com/aadyantmaity/llm-serve/router/internal/discovery"
	"github.com/aadyantmaity/llm-serve/router/internal/metrics"
	"github.com/aadyantmaity/llm-serve/router/internal/policy"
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

	// Discovery and health checks get their own context, cancelled only
	// after the server has drained. During the drain, running requests
	// may still retry, so the backend set must stay up to date.
	bg, stopBackground := context.WithCancel(context.Background())
	defer stopBackground()

	// Discovery keeps the pool's backend set current in the background.
	disc, err := newDiscoverer(cfg)
	if err != nil {
		return err
	}
	pool := backend.NewPool(bg, backend.HealthConfig{
		Interval: cfg.HealthInterval,
		Timeout:  cfg.HealthTimeout,
	}, backend.Limits{
		MaxInflight: cfg.MaxInflightPerBackend,
		MaxQueue:    cfg.MaxQueuePerBackend,
	})
	go disc.Run(bg, pool.Update)

	m := metrics.New()
	if cfg.RebalanceInterval > 0 {
		go pool.RunRebalance(bg, cfg.RebalanceInterval, func(n int) { m.Moved.Add(float64(n)) })
	}

	pol, err := policy.New(cfg.Policy, cfg.PrefixHashLoadFactor)
	if err != nil {
		return err
	}
	mux := proxy.NewServer(proxy.Options{
		Pool:             pool,
		Policy:           pol,
		Metrics:          m,
		PrefixKeyBytes:   cfg.PrefixHashKeyBytes,
		RetryAfter:       cfg.RetryAfter,
		MaxRetries:       cfg.MaxRetries,
		ColdStartTimeout: cfg.ColdStartTimeout,
		Timeouts: proxy.Timeouts{
			Connect:    cfg.ConnectTimeout,
			FirstByte:  cfg.FirstByteTimeout,
			Request:    cfg.RequestTimeout,
			StreamIdle: cfg.StreamIdleTimeout,
		},
	}).Handler()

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
		slog.Info("router listening", "addr", cfg.ListenAddr, "policy", cfg.Policy,
			"backends", cfg.Backends, "backend_dns", cfg.BackendDNS, "discovery_mode", cfg.DiscoveryMode,
			"max_inflight", cfg.MaxInflightPerBackend, "max_queue", cfg.MaxQueuePerBackend)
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

// newDiscoverer picks the backend source. All sources feed the same
// pool.Update, so health checks, ejection and queue moves do not depend
// on the source.
//
//   - BACKENDS: a static list (docker compose, tests).
//   - DISCOVERY_MODE=dns: poll the headless Service in BACKEND_DNS.
//   - DISCOVERY_MODE=endpointslices: watch the EndpointSlices of
//     BACKEND_SERVICE. If BACKEND_DNS is also set, DNS is the fallback when
//     the router is not in a cluster or the watch cannot start.
func newDiscoverer(cfg config.Config) (discovery.Discoverer, error) {
	var dns discovery.Discoverer
	if cfg.BackendDNS != "" {
		d, err := discovery.NewDNS(cfg.BackendDNS, cfg.DNSInterval)
		if err != nil {
			return nil, fmt.Errorf("BACKEND_DNS: %w", err)
		}
		dns = d
	}

	if cfg.DiscoveryMode != config.DiscoveryEndpointSlices {
		if dns != nil {
			return dns, nil
		}
		return discovery.Static{Addrs: cfg.Backends}, nil
	}

	es, err := discovery.NewEndpointSlicesInCluster(cfg.Namespace, cfg.BackendService, cfg.BackendPortName)
	if err != nil {
		if dns == nil {
			return nil, fmt.Errorf("DISCOVERY_MODE=endpointslices: %w", err)
		}
		slog.Warn("cannot use endpointslices; using DNS discovery", "err", err)
		return dns, nil
	}
	es.Fallback = dns // nil is fine: then the router waits for the watch
	return es, nil
}
