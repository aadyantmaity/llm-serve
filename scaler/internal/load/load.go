// Package load reads the router's GET /internal/load endpoint: from one URL
// (Poller), or from every router replica, summed (MultiPoller).
package load

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"time"
)

// Report is the JSON body of GET /internal/load (see docs/CONTRACT.md).
type Report struct {
	Queued            int `json:"queued"`
	Inflight          int `json:"inflight"`
	WaitingForBackend int `json:"waiting_for_backend"`
	HealthyBackends   int `json:"healthy_backends"`
	TotalBackends     int `json:"total_backends"`

	// The fields below are not in the router's JSON. The pollers set them.
	//
	// Routers is the number of routers that answered. Missing is the number
	// of known routers that did not answer. Missing > 0 means the counts
	// are a lower bound of the real demand (see MultiPoller).
	Routers int `json:"-"`
	Missing int `json:"-"`
}

// Partial reports whether some routers did not answer.
func (r Report) Partial() bool { return r.Missing > 0 }

// Poller fetches load reports from one URL.
type Poller struct {
	URL    string
	Client *http.Client
}

// NewPoller returns a Poller whose requests give up after timeout.
//
// The timeout must be shorter than the poll interval: a router that hangs
// should cost us one tick, not stall the loop. A slow answer is also a stale
// answer, so there is little value in waiting for it.
func NewPoller(url string, timeout time.Duration) *Poller {
	return &Poller{URL: url, Client: &http.Client{Timeout: timeout}}
}

// Fetch returns the current load report. Any failure (network error, non-200
// status, bad JSON, negative counts) is returned as an error. The caller
// treats an error as "no data", which never causes a scale-down.
func (p *Poller) Fetch(ctx context.Context) (Report, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, p.URL, nil)
	if err != nil {
		return Report{}, err
	}
	resp, err := p.Client.Do(req)
	if err != nil {
		return Report{}, err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return Report{}, fmt.Errorf("GET %s: status %s", p.URL, resp.Status)
	}
	var r Report
	// The body is a handful of integers; cap it so a misbehaving endpoint
	// can't make us buffer something huge.
	if err := json.NewDecoder(io.LimitReader(resp.Body, 64<<10)).Decode(&r); err != nil {
		return Report{}, fmt.Errorf("GET %s: decode: %w", p.URL, err)
	}
	if r.Queued < 0 || r.Inflight < 0 || r.WaitingForBackend < 0 || r.HealthyBackends < 0 {
		return Report{}, fmt.Errorf("GET %s: negative count in %+v", p.URL, r)
	}
	r.Routers = 1
	return r, nil
}
