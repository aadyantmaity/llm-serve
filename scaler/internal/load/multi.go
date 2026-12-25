package load

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"sync"
	"time"
)

// Lister returns the base URL ("http://10.4.0.7:8000") of each router
// replica. It is implemented by *kube.RouterLister, which reads the
// EndpointSlices of the router headless Service.
type Lister interface {
	Routers(ctx context.Context) ([]string, error)
}

// MultiPoller reads /internal/load from every router replica and adds the
// counts. Each router knows only its own requests, so the demand of the
// service is the sum over all routers.
//
// The rule for a router that does not answer:
//
//   - The list of routers fails, the list is empty, or no router answers:
//     Fetch returns an error. The controller treats it as "no data", as in
//     the single-URL mode. The scaler holds and clears its history.
//   - Some routers answer and some do not: Fetch returns the sum of the
//     answers, with Missing > 0. This sum is a lower bound of the real
//     demand. A lower bound is safe for a scale-up (the real demand is at
//     least this high), but not for a scale-down (the missing router can
//     hold any number of requests). The policy uses partial samples only
//     to scale up. See policy.Sample.Partial.
type MultiPoller struct {
	Lister Lister
	Path   string // "/internal/load"
	Client *http.Client
	Log    *slog.Logger
}

// NewMultiPoller returns a MultiPoller. Each GET gives up after timeout.
// All routers are polled at the same time, so one tick waits at most one
// timeout, whatever the number of routers.
func NewMultiPoller(l Lister, path string, timeout time.Duration, log *slog.Logger) *MultiPoller {
	return &MultiPoller{Lister: l, Path: path, Client: &http.Client{Timeout: timeout}, Log: log}
}

// Fetch polls all routers and returns the summed report. See MultiPoller
// for the error rules.
func (m *MultiPoller) Fetch(ctx context.Context) (Report, error) {
	urls, err := m.Lister.Routers(ctx)
	if err != nil {
		return Report{}, fmt.Errorf("list routers: %w", err)
	}
	if len(urls) == 0 {
		return Report{}, errors.New("list routers: no router endpoints")
	}

	reports := make([]Report, len(urls))
	errs := make([]error, len(urls))
	var wg sync.WaitGroup
	for i, u := range urls {
		wg.Go(func() {
			p := Poller{URL: u + m.Path, Client: m.Client}
			reports[i], errs[i] = p.Fetch(ctx)
		})
	}
	wg.Wait()

	var ok []Report
	for i, err := range errs {
		if err != nil {
			if m.Log != nil {
				m.Log.Warn("router did not answer", "router", urls[i], "err", err)
			}
			continue
		}
		ok = append(ok, reports[i])
	}
	if len(ok) == 0 {
		return Report{}, fmt.Errorf("no router answered (%d listed): %w", len(urls), errors.Join(errs...))
	}
	sum := Sum(ok)
	sum.Missing = len(urls) - len(ok)
	return sum, nil
}

// Sum adds the reports of several routers.
//
//   - Queued, Inflight and WaitingForBackend are sums. A request is in
//     exactly one router, so it is counted once.
//   - HealthyBackends and TotalBackends are maximums, not sums. All routers
//     see the same llama-server pods, so a sum would count each pod once
//     for each router. The maximum is the best view: a router that started
//     a moment ago has not probed all pods yet.
//   - Routers and Missing are sums.
func Sum(reports []Report) Report {
	var s Report
	for _, r := range reports {
		s.Queued += r.Queued
		s.Inflight += r.Inflight
		s.WaitingForBackend += r.WaitingForBackend
		s.HealthyBackends = max(s.HealthyBackends, r.HealthyBackends)
		s.TotalBackends = max(s.TotalBackends, r.TotalBackends)
		s.Routers += r.Routers
		s.Missing += r.Missing
	}
	return s
}
