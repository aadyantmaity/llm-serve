package backend

import (
	"log/slog"
	"slices"
	"strings"
	"sync"
)

// Pool is the current set of backends. Discovery changes the set with
// Update; the request path reads it.
//
// One mutex guards the set. The critical sections are a few map
// operations, and a request takes the lock a handful of times, which is
// nothing next to a model call of hundreds of milliseconds. A lock-free
// design (atomic pointer swap of an immutable slice) would also work, but
// is harder to read and not needed at this scale.
type Pool struct {
	mu       sync.Mutex
	backends map[string]*Backend
}

// NewPool returns an empty pool.
func NewPool() *Pool {
	return &Pool{backends: make(map[string]*Backend)}
}

// Update makes the pool contain exactly addrs. Backends that stay keep
// their state; new ones are added; missing ones are removed. A request
// already running on a removed backend keeps its *Backend and finishes
// normally (or fails and is retried elsewhere).
func (p *Pool) Update(addrs []string) {
	p.mu.Lock()
	defer p.mu.Unlock()

	want := make(map[string]bool, len(addrs))
	for _, a := range addrs {
		want[a] = true
		if _, ok := p.backends[a]; ok {
			continue
		}
		b, err := New(a)
		if err != nil {
			slog.Error("ignoring bad backend address", "addr", a, "err", err)
			continue
		}
		p.backends[a] = b
		slog.Info("backend added", "backend", a)
	}
	for a := range p.backends {
		if !want[a] {
			delete(p.backends, a)
			slog.Info("backend removed", "backend", a)
		}
	}
}

// All returns every backend, sorted by address so that results are
// deterministic (which matters for tests and for round-robin order).
func (p *Pool) All() []*Backend {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := make([]*Backend, 0, len(p.backends))
	for _, b := range p.backends {
		out = append(out, b)
	}
	sortByAddr(out)
	return out
}

func sortByAddr(bs []*Backend) {
	slices.SortFunc(bs, func(a, b *Backend) int { return strings.Compare(a.Addr, b.Addr) })
}
