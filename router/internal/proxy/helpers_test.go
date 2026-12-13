package proxy

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/aadyantmaity/llm-serve/router/internal/backend"
	"github.com/aadyantmaity/llm-serve/router/internal/metrics"
	"github.com/aadyantmaity/llm-serve/router/internal/policy"
)

var testHealth = backend.HealthConfig{Interval: 10 * time.Millisecond, Timeout: 100 * time.Millisecond}

// newTestServer builds a router over addrs and waits until at least one
// backend has passed a health probe (unless none can).
func newTestServer(t *testing.T, addrs ...string) *Server {
	t.Helper()
	return newTestServerHealth(t, testHealth, addrs...)
}

// slowHealth probes each backend once when it is added and then not again
// during a test, so only passive ejection changes health.
var slowHealth = backend.HealthConfig{Interval: time.Hour, Timeout: 100 * time.Millisecond}

func newTestServerHealth(t *testing.T, hc backend.HealthConfig, addrs ...string) *Server {
	t.Helper()
	pool := backend.NewPool(t.Context(), hc, backend.Limits{MaxInflight: 4, MaxQueue: 4})
	pool.Update(addrs)
	ctx, cancel := context.WithTimeout(t.Context(), 500*time.Millisecond)
	defer cancel()
	pool.WaitForHealthy(ctx)
	return NewServer(Options{
		Pool:             pool,
		Policy:           &policy.RoundRobin{},
		Metrics:          metrics.New(),
		PrefixKeyBytes:   512,
		RetryAfter:       time.Second,
		MaxRetries:       2,
		ColdStartTimeout: 2 * time.Second,
	})
}

// newBackend starts a test backend that answers /health with 200 and sends
// every other request to h.
func newBackend(t *testing.T, h http.HandlerFunc) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("GET /health", func(w http.ResponseWriter, r *http.Request) {})
	mux.Handle("/", h)
	s := httptest.NewServer(mux)
	t.Cleanup(s.Close)
	return s
}

// eventuallyHealthy waits until n backends of s are healthy.
func eventuallyHealthy(t *testing.T, s *Server, n int) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for len(s.pool.Healthy()) < n {
		if time.Now().After(deadline) {
			t.Fatalf("only %d of %d backends healthy", len(s.pool.Healthy()), n)
		}
		time.Sleep(5 * time.Millisecond)
	}
}
