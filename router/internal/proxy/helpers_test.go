package proxy

import (
	"testing"

	"github.com/aadyantmaity/llm-serve/router/internal/backend"
	"github.com/aadyantmaity/llm-serve/router/internal/metrics"
)

func newTestServer(t *testing.T, addr string) *Server {
	t.Helper()
	b, err := backend.New(addr)
	if err != nil {
		t.Fatal(err)
	}
	return NewServer(b, "test", metrics.New())
}
