// Package backend models the llama-server replicas the router sends
// traffic to: their address, their health, and their per-backend queue.
package backend

import (
	"context"
	"fmt"
	"net/url"
)

// Limits sets the size of each backend's slots and wait queue.
type Limits struct {
	// MaxInflight is the number of requests sent to the backend at once.
	// It should equal llama-server's --parallel: more would only wait
	// inside llama-server, where the router cannot see or move them.
	MaxInflight int
	// MaxQueue is the number of requests that may wait for a slot.
	MaxQueue int
}

// Backend is one llama-server replica.
type Backend struct {
	// Addr is the base URL, e.g. "http://10.4.0.7:8080". It is the
	// backend's identity: in metrics labels, on the hash ring, and in
	// discovery updates.
	Addr string
	URL  *url.URL

	limiter *Limiter

	// The fields below belong to the Pool and are guarded by Pool.mu.
	healthy    bool
	failures   int                // consecutive failed health probes
	stopHealth context.CancelFunc // stops this backend's health loop
}

// New parses addr and returns a Backend with the given limits.
func New(addr string, limits Limits) (*Backend, error) {
	u, err := url.Parse(addr)
	if err != nil {
		return nil, fmt.Errorf("backend %q: %w", addr, err)
	}
	if u.Scheme == "" || u.Host == "" {
		return nil, fmt.Errorf("backend %q: want scheme://host:port", addr)
	}
	if limits.MaxInflight < 1 {
		limits.MaxInflight = 1
	}
	b := &Backend{Addr: addr, URL: u, limiter: NewLimiter(limits.MaxInflight, limits.MaxQueue)}
	b.limiter.owner = b
	return b, nil
}

// Acquire waits for a slot on b. It returns the backend that gave the
// slot: b, or another backend if Pool.Rebalance moved the request while it
// waited in the queue of b. The caller sends the request to the returned
// backend and calls Release on it. See Limiter.Acquire.
func (b *Backend) Acquire(ctx context.Context) (*Backend, error) {
	l, err := b.limiter.Acquire(ctx)
	if err != nil {
		return nil, err
	}
	return l.owner, nil
}

// Release frees a slot taken by Acquire.
func (b *Backend) Release() { b.limiter.Release() }

// Inflight is the number of requests b is serving for this router.
func (b *Backend) Inflight() int { return b.limiter.Inflight() }

// Queued is the number of requests waiting for a slot on b.
func (b *Backend) Queued() int { return b.limiter.Queued() }

// Load is running plus queued requests. Routing policies compare backends
// by it. It is a local view: with several router replicas each one sees
// only its own requests, which is good enough because each replica
// balances its own share.
func (b *Backend) Load() int {
	b.limiter.mu.Lock()
	defer b.limiter.mu.Unlock()
	return b.limiter.inflight + b.limiter.waiters.Len()
}
