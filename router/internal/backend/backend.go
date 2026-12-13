// Package backend models the llama-server replicas the router sends
// traffic to: their address, their health, and their per-backend queue.
package backend

import (
	"context"
	"fmt"
	"net/url"
	"sync/atomic"
)

// Backend is one llama-server replica.
type Backend struct {
	// Addr is the base URL, e.g. "http://10.4.0.7:8080". It is the
	// backend's identity: in metrics labels, on the hash ring, and in
	// discovery updates.
	Addr string
	URL  *url.URL

	// outstanding counts requests this router has sent to the backend
	// and that have not finished.
	outstanding atomic.Int64

	// The fields below belong to the Pool and are guarded by Pool.mu.
	healthy    bool
	failures   int                // consecutive failed health probes
	stopHealth context.CancelFunc // stops this backend's health loop
}

// New parses addr and returns a Backend.
func New(addr string) (*Backend, error) {
	u, err := url.Parse(addr)
	if err != nil {
		return nil, fmt.Errorf("backend %q: %w", addr, err)
	}
	if u.Scheme == "" || u.Host == "" {
		return nil, fmt.Errorf("backend %q: want scheme://host:port", addr)
	}
	return &Backend{Addr: addr, URL: u}, nil
}

// Load is the number of this router's requests outstanding on b. Routing
// policies compare backends by it. It is a local view: with several router
// replicas each one only sees its own requests, which is good enough to
// spread load because every replica balances its own share.
func (b *Backend) Load() int { return int(b.outstanding.Load()) }

// Begin and End bracket one request to b.
func (b *Backend) Begin() { b.outstanding.Add(1) }

// End marks the end of a request started with Begin.
func (b *Backend) End() { b.outstanding.Add(-1) }
