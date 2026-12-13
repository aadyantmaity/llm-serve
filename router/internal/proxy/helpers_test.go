package proxy

import (
	"testing"

	"github.com/aadyantmaity/llm-serve/router/internal/backend"
	"github.com/aadyantmaity/llm-serve/router/internal/metrics"
)

func newTestServer(t *testing.T, addrs ...string) *Server {
	t.Helper()
	pool := backend.NewPool()
	pool.Update(addrs)
	return NewServer(pool, "test", metrics.New())
}
