// Command fakebackend is a fake llama-server for tests and for measuring
// the router's overhead without a model.
//
//	fakebackend -addr :8080 -ttft 200ms -tokens-per-sec 30 -max-tokens 64
package main

import (
	"flag"
	"log/slog"
	"net/http"
	"os"
	"time"

	"github.com/aadyantmaity/llm-serve/router/internal/fakellm"
)

func main() {
	var cfg fakellm.Config
	addr := flag.String("addr", ":8080", "listen address")
	flag.StringVar(&cfg.Name, "name", hostname(), "name reported in X-Fake-Backend and as the model")
	flag.DurationVar(&cfg.TTFT, "ttft", 100*time.Millisecond, "delay before the first token (prompt processing)")
	flag.Float64Var(&cfg.TokensPerSec, "tokens-per-sec", 50, "generation speed; 0 = no delay")
	flag.IntVar(&cfg.DefaultMaxTokens, "max-tokens", 32, "tokens to generate when the request has no max_tokens")
	flag.Float64Var(&cfg.FailRate, "fail-rate", 0, "fraction of requests that fail before any token (0..1)")
	flag.IntVar(&cfg.FailStatus, "fail-status", 503, "HTTP status of injected failures")
	flag.DurationVar(&cfg.StartupDelay, "startup-delay", 0, "time /health answers 503, as while a model loads")
	flag.IntVar(&cfg.Parallel, "parallel", 4, "concurrent generations, like llama-server --parallel; 0 = unlimited")
	flag.BoolVar(&cfg.Hang, "hang", false, "accept completion requests but never answer (a stuck backend)")
	flag.IntVar(&cfg.StallAfter, "stall-after", 0, "streams stop sending after this many tokens; 0 = never")
	flag.Parse()

	slog.Info("fake llama-server listening", "addr", *addr, "config", cfg)
	srv := &http.Server{Addr: *addr, Handler: fakellm.New(cfg), ReadHeaderTimeout: 10 * time.Second}
	if err := srv.ListenAndServe(); err != nil {
		slog.Error("fakebackend exited", "err", err)
		os.Exit(1)
	}
}

func hostname() string {
	h, err := os.Hostname()
	if err != nil {
		return "fake"
	}
	return h
}
