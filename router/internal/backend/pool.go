package backend

import (
	"context"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"
)

// HealthConfig controls active health checking.
type HealthConfig struct {
	// Interval between probes of one backend's /health.
	Interval time.Duration
	// Timeout of one probe.
	Timeout time.Duration
}

// failThreshold is how many probes in a row must fail before an active
// check removes a healthy backend. One slow probe while the backend is busy
// with a big batch should not take away capacity when it is most needed.
// Hard failures (connection refused) are caught at once anyway, by passive
// ejection in MarkFailed. One good probe is enough to come back.
const failThreshold = 2

// Pool is the current set of backends and their health. Discovery changes
// the set with Update; the request path reads it.
//
// A backend is "routable" when it is healthy. New backends start
// unhealthy and are probed at once: a llama-server pod is listed by DNS
// before its model has finished loading in some setups, and sending
// traffic to it then would only produce 503s.
//
// One mutex guards everything. The critical sections are a few map
// operations, and a request takes the lock a handful of times, which is
// nothing next to a model call of hundreds of milliseconds. A lock-free
// design (atomic swap of an immutable snapshot) would also work but is
// harder to read and not needed at this scale.
type Pool struct {
	ctx    context.Context // parent of the health loops
	health HealthConfig
	limits Limits
	client *http.Client

	mu       sync.Mutex
	backends map[string]*Backend
	// changed is closed (and replaced) whenever the set of healthy
	// backends changes. It is a broadcast: every waiter selecting on the
	// old channel wakes up at once. sync.Cond cannot be combined with a
	// context in a select, which is why a channel is used.
	changed chan struct{}
}

// NewPool returns an empty pool. New backends get the given limits.
// Health loops stop when ctx is cancelled.
func NewPool(ctx context.Context, hc HealthConfig, limits Limits) *Pool {
	return &Pool{
		ctx:      ctx,
		health:   hc,
		limits:   limits,
		client:   &http.Client{Timeout: hc.Timeout},
		backends: make(map[string]*Backend),
		changed:  make(chan struct{}),
	}
}

// Update makes the pool contain exactly addrs. Backends that stay keep
// their state; new ones are added (unhealthy until the first good probe);
// missing ones are removed. A request already running on a removed backend
// keeps its *Backend and finishes normally (or fails and is retried).
func (p *Pool) Update(addrs []string) {
	p.mu.Lock()
	defer p.mu.Unlock()

	want := make(map[string]bool, len(addrs))
	for _, a := range addrs {
		want[a] = true
		if _, ok := p.backends[a]; ok {
			continue
		}
		b, err := New(a, p.limits)
		if err != nil {
			slog.Error("ignoring bad backend address", "addr", a, "err", err)
			continue
		}
		// Unhealthy until the first good probe: refuse queueing too.
		b.limiter.Close()
		ctx, cancel := context.WithCancel(p.ctx)
		b.stopHealth = cancel
		p.backends[a] = b
		go p.healthLoop(ctx, b)
		slog.Info("backend added", "backend", a)
	}
	for a, b := range p.backends {
		if !want[a] {
			b.stopHealth()
			// Queued requests on a removed backend are routed again.
			b.limiter.Close()
			delete(p.backends, a)
			if b.healthy {
				p.notifyLocked()
			}
			slog.Info("backend removed", "backend", a)
		}
	}
}

// All returns every backend, healthy or not, sorted by address.
func (p *Pool) All() []*Backend {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.listLocked(false)
}

// Healthy returns the routable backends, sorted by address so that
// results are deterministic (round-robin order, tests).
func (p *Pool) Healthy() []*Backend {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.listLocked(true)
}

// Counts returns the number of healthy and of all backends.
func (p *Pool) Counts() (healthy, total int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, b := range p.backends {
		if b.healthy {
			healthy++
		}
	}
	return healthy, len(p.backends)
}

// IsHealthy reports whether b is currently routable.
func (p *Pool) IsHealthy(b *Backend) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return b.healthy && p.backends[b.Addr] == b
}

// WaitForHealthy blocks until at least one backend is healthy or ctx ends.
func (p *Pool) WaitForHealthy(ctx context.Context) error {
	for {
		p.mu.Lock()
		ready := false
		for _, b := range p.backends {
			if b.healthy {
				ready = true
				break
			}
		}
		changed := p.changed
		p.mu.Unlock()
		if ready {
			return nil
		}
		select {
		case <-changed:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

// MarkFailed is passive ejection: the request path calls it when it cannot
// connect to b. b leaves the routing set at once instead of after the next
// failed probes, and rejoins after its next good probe.
func (p *Pool) MarkFailed(b *Backend) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.backends[b.Addr] != b {
		return // already removed by discovery
	}
	b.failures = failThreshold
	if b.healthy {
		slog.Warn("backend ejected after a connection error", "backend", b.Addr)
		p.setHealthyLocked(b, false)
	}
}

// Rebalance moves queued requests to backends that are idle. A backend is
// idle when it is healthy, has a free slot and has no queue. For each free
// slot, it takes the oldest request from the longest queue. It returns the
// number of requests it moved.
//
// Why: a request joins the queue of one backend when it arrives, and it
// stays there. Without this, the requests that queue during a cold start
// wait for the first pod, also when new pods are free (measured on GKE,
// results/gke-2routers-limit2). The cost: a moved request can lose the
// prompt cache of its prefix-hash home. It moves only when it would
// otherwise wait, so that is a good trade.
//
// The pool never holds two limiter locks at once: reserve, handOff and
// Release each lock one limiter.
func (p *Pool) Rebalance() int {
	healthy := p.Healthy()
	moved := 0
	for _, idle := range healthy {
		for idle.limiter.reserve() {
			busy := longestQueue(healthy)
			if busy == nil || !busy.limiter.handOff(idle.limiter) {
				idle.limiter.Release() // nobody to move: free the slot
				break
			}
			moved++
		}
	}
	return moved
}

// RunRebalance calls Rebalance each interval until ctx ends. onMove gets
// the number of moved requests (for a metric); it can be nil.
func (p *Pool) RunRebalance(ctx context.Context, interval time.Duration, onMove func(n int)) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		if n := p.Rebalance(); n > 0 && onMove != nil {
			onMove(n)
		}
	}
}

// longestQueue returns the backend with the most queued requests, or nil
// if no backend has a queue.
func longestQueue(bs []*Backend) *Backend {
	var best *Backend
	for _, b := range bs {
		if q := b.Queued(); q > 0 && (best == nil || q > best.Queued()) {
			best = b
		}
	}
	return best
}

func (p *Pool) healthLoop(ctx context.Context, b *Backend) {
	ticker := time.NewTicker(p.health.Interval)
	defer ticker.Stop()
	for {
		ok := p.probe(ctx, b)
		if ctx.Err() != nil {
			return
		}
		p.recordProbe(b, ok)
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// probe asks llama-server's /health, which is 200 when the model is loaded
// and 503 while it loads.
func (p *Pool) probe(ctx context.Context, b *Backend) bool {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, b.URL.JoinPath("/health").String(), nil)
	if err != nil {
		return false
	}
	resp, err := p.client.Do(req)
	if err != nil {
		return false
	}
	resp.Body.Close()
	return resp.StatusCode == http.StatusOK
}

func (p *Pool) recordProbe(b *Backend, ok bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.backends[b.Addr] != b {
		return
	}
	if ok {
		b.failures = 0
		if !b.healthy {
			slog.Info("backend healthy", "backend", b.Addr)
			p.setHealthyLocked(b, true)
		}
		return
	}
	b.failures++
	if b.healthy && b.failures >= failThreshold {
		slog.Warn("backend unhealthy", "backend", b.Addr, "failed_probes", b.failures)
		p.setHealthyLocked(b, false)
	}
}

// setHealthyLocked changes the health of b. The limiter opens or closes in
// the same critical section, so the routing set and the limiter state
// never disagree. A request can still hold an old Healthy() snapshot; its
// Acquire then gets ErrBackendGone and it routes again. (Lock order:
// Pool.mu, then Limiter.mu. The limiter never takes Pool.mu.)
func (p *Pool) setHealthyLocked(b *Backend, healthy bool) {
	b.healthy = healthy
	if healthy {
		b.limiter.Open()
	} else {
		// Wake the queued requests so they can go to a healthy backend.
		b.limiter.Close()
	}
	p.notifyLocked()
}

func (p *Pool) notifyLocked() {
	close(p.changed)
	p.changed = make(chan struct{})
}

func (p *Pool) listLocked(onlyHealthy bool) []*Backend {
	out := make([]*Backend, 0, len(p.backends))
	for _, b := range p.backends {
		if !onlyHealthy || b.healthy {
			out = append(out, b)
		}
	}
	slices.SortFunc(out, func(a, b *Backend) int { return strings.Compare(a.Addr, b.Addr) })
	return out
}
