// Package policy decides which backend serves a request.
//
// A Policy only chooses. It does not track health or retries: the caller
// passes in the candidates (healthy backends not yet tried for this
// request), so every policy gets failover for free.
package policy

import (
	"fmt"
	"sync/atomic"

	"github.com/aadyantmaity/llm-serve/router/internal/backend"
	"github.com/aadyantmaity/llm-serve/router/internal/config"
)

// Policy picks a backend.
type Policy interface {
	// Name is the ROUTING_POLICY value, used as a metrics label.
	Name() string
	// Pick returns one of candidates, which is never empty and is sorted
	// by address. key is the request's routing key (session id or prompt
	// prefix; may be empty). Pick must be safe for concurrent use.
	Pick(candidates []*backend.Backend, key string) *backend.Backend
}

// New returns the policy called name.
func New(name string, loadFactor float64) (Policy, error) {
	switch name {
	case config.PolicyRoundRobin:
		return &RoundRobin{}, nil
	case config.PolicyLeastOutstanding:
		return &LeastOutstanding{}, nil
	case config.PolicyPrefixHash:
		return NewPrefixHash(loadFactor), nil
	}
	return nil, fmt.Errorf("unknown routing policy %q", name)
}

// RoundRobin sends requests to the candidates in turn.
//
// It is the baseline. It is fair when all requests cost the same, but LLM
// requests do not: one may generate 5 tokens and the next 500, so a
// backend can collect several long requests while another sits idle.
type RoundRobin struct {
	next atomic.Uint64
}

func (*RoundRobin) Name() string { return config.PolicyRoundRobin }

func (p *RoundRobin) Pick(candidates []*backend.Backend, _ string) *backend.Backend {
	n := p.next.Add(1) - 1
	return candidates[n%uint64(len(candidates))]
}

// LeastOutstanding sends each request to the backend with the fewest
// requests in progress (running plus queued) from this router.
//
// It adapts to unequal request lengths without knowing them: a backend
// busy with long generations keeps a high count and gets fewer new
// requests. It ignores cache locality.
type LeastOutstanding struct {
	// next rotates the starting point of the scan so that ties (common at
	// low load, when every count is 0) are broken round-robin instead of
	// always choosing the first backend.
	next atomic.Uint64
}

func (*LeastOutstanding) Name() string { return config.PolicyLeastOutstanding }

func (p *LeastOutstanding) Pick(candidates []*backend.Backend, _ string) *backend.Backend {
	start := int(p.next.Add(1) % uint64(len(candidates)))
	best := candidates[start]
	for i := 1; i < len(candidates); i++ {
		b := candidates[(start+i)%len(candidates)]
		if b.Load() < best.Load() {
			best = b
		}
	}
	return best
}
