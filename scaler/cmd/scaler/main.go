// Command scaler resizes the llama-server Deployment based on the router's
// queue depth, including scale to zero. See docs/design/scaler.md.
package main

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"
	"github.com/prometheus/client_golang/prometheus/promhttp"

	"github.com/aadyantmaity/llm-serve/scaler/internal/controller"
	"github.com/aadyantmaity/llm-serve/scaler/internal/kube"
	"github.com/aadyantmaity/llm-serve/scaler/internal/load"
)

func main() {
	if err := run(); err != nil {
		slog.Error("scaler exited", "err", err)
		os.Exit(1)
	}
}

func run() error {
	cfg, err := loadConfig(os.Getenv)
	if err != nil {
		return err
	}
	var level slog.Level
	if err := level.UnmarshalText([]byte(cfg.LogLevel)); err != nil {
		return err
	}
	// JSON logs: one object per line, which Cloud Logging and `jq` both parse.
	log := slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: level}))
	slog.SetDefault(log)

	// SIGTERM is what Kubernetes sends on pod deletion; SIGINT is Ctrl-C locally.
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, os.Interrupt)
	defer stop()

	clientset, err := kube.NewClientset(cfg.Kubeconfig)
	if err != nil {
		return err
	}
	actuator := kube.NewActuator(clientset, cfg.Namespace, cfg.Deployment)
	// Fail fast at startup if the Deployment or our RBAC is missing: a crash
	// loop with a clear error is easier to spot than a scaler that logs
	// "forbidden" every two seconds.
	if _, err := actuator.Replicas(ctx); err != nil {
		return err
	}

	reg := prometheus.NewRegistry()
	reg.MustRegister(collectors.NewGoCollector(), collectors.NewProcessCollector(collectors.ProcessCollectorOpts{}))
	metrics := controller.NewMetrics(reg)

	mux := http.NewServeMux()
	mux.Handle("GET /metrics", promhttp.HandlerFor(reg, promhttp.HandlerOpts{}))
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { w.Write([]byte("ok\n")) })
	srv := &http.Server{Addr: cfg.MetricsAddr, Handler: mux, ReadHeaderTimeout: 5 * time.Second}
	srvErr := make(chan error, 1)
	go func() { srvErr <- srv.ListenAndServe() }()

	// The load source: one URL, or every router replica of a Service.
	var src controller.LoadSource
	var source []any
	if cfg.RouterService != "" {
		lister := kube.NewRouterLister(clientset, cfg.Namespace, cfg.RouterService, cfg.RouterPortName)
		// Fail fast for the same reason as above: a missing "list
		// endpointslices" permission must be a clear crash, not a scaler
		// that holds forever with no_data.
		if _, err := lister.Routers(ctx); err != nil {
			return err
		}
		src = load.NewMultiPoller(lister, "/internal/load", cfg.PollTimeout, log)
		source = []any{"router_service", cfg.Namespace + "/" + cfg.RouterService, "router_port_name", cfg.RouterPortName}
	} else {
		src = load.NewPoller(cfg.RouterLoadURL, cfg.PollTimeout)
		source = []any{"router_load_url", cfg.RouterLoadURL}
	}

	log.Info("scaler starting", append(source,
		"deployment", cfg.Namespace+"/"+cfg.Deployment,
		"poll_interval", cfg.PollInterval.String(),
		"min_replicas", cfg.Policy.MinReplicas,
		"max_replicas", cfg.Policy.MaxReplicas,
		"target_per_replica", cfg.Policy.TargetPerReplica,
		"max_scale_up_step", cfg.Policy.MaxScaleUpStep,
		"scale_up_window", cfg.Policy.ScaleUpWindow.String(),
		"scale_down_cooldown", cfg.Policy.ScaleDownCooldown.String(),
		"idle_to_zero", cfg.Policy.IdleToZero.String(),
		"startup_grace", cfg.Policy.StartupGrace.String(),
		"metrics_addr", cfg.MetricsAddr,
	)...)

	ctrl := controller.New(cfg.Policy, src, actuator, log, metrics)

	loopDone := make(chan struct{})
	go func() {
		ctrl.Run(ctx, cfg.PollInterval)
		close(loopDone)
	}()

	select {
	case <-ctx.Done():
		log.Info("shutting down; leaving replicas as they are")
	case err := <-srvErr:
		stop()
		<-loopDone
		return err
	}

	// The loop finishes its current tick (bounded by the poll timeout and the
	// API call) and returns. Then stop the metrics server.
	<-loopDone
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := srv.Shutdown(shutdownCtx); err != nil && !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}
