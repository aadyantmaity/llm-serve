package proxy

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/aadyantmaity/llm-serve/router/internal/backend"
	"github.com/aadyantmaity/llm-serve/router/internal/metrics"
)

var testHealth = backend.HealthConfig{Interval: 10 * time.Millisecond, Timeout: 100 * time.Millisecond}

// newTestServer builds a router over addrs and waits until at least one
// backend has passed a health probe (unless none can).
func newTestServer(t *testing.T, addrs ...string) *Server {
	t.Helper()
	pool := backend.NewPool(t.Context(), testHealth)
	pool.Update(addrs)
	ctx, cancel := context.WithTimeout(t.Context(), 500*time.Millisecond)
	defer cancel()
	pool.WaitForHealthy(ctx)
	return NewServer(pool, "test", metrics.New())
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
