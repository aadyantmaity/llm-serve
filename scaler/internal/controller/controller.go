// Package controller runs the scaling loop: poll load, read replicas, decide,
// apply. All the decision logic lives in package policy; this package only
// moves data between the router, the policy and Kubernetes.
package controller

import (
	"context"
	"log/slog"
	"time"

	"github.com/aadyantmaity/llm-serve/scaler/internal/load"
	"github.com/aadyantmaity/llm-serve/scaler/internal/policy"
)

// LoadSource is implemented by *load.Poller (one URL) and *load.MultiPoller
// (every router replica, summed).
type LoadSource interface {
	Fetch(ctx context.Context) (load.Report, error)
}

// Target is implemented by *kube.Actuator.
type Target interface {
	Replicas(ctx context.Context) (int, error)
	SetReplicas(ctx context.Context, n int) error
}

// Controller holds the state that survives between ticks: the sample history
// and the times of the last scale events. It is used from one goroutine only
// (Run), so it needs no locks.
type Controller struct {
	cfg     policy.Config
	load    LoadSource
	target  Target
	log     *slog.Logger
	metrics *Metrics
	now     func() time.Time // replaced in tests

	history       []policy.Sample
	lastScaleUp   time.Time
	lastScaleDown time.Time
	lastLogged    policy.Decision
}

// New returns a Controller.
func New(cfg policy.Config, src LoadSource, target Target, log *slog.Logger, m *Metrics) *Controller {
	return &Controller{cfg: cfg, load: src, target: target, log: log, metrics: m, now: time.Now}
}

// Run calls Tick every interval until ctx is cancelled.
//
// On shutdown we simply stop: the Deployment keeps whatever replica count it
// has. That's the safe choice, since a scaler that is being restarted or
// upgraded should not take capacity away on its way out.
func (c *Controller) Run(ctx context.Context, interval time.Duration) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	c.Tick(ctx) // don't wait a full interval for the first decision
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			c.Tick(ctx)
		}
	}
}

// Tick runs one poll-decide-apply cycle.
func (c *Controller) Tick(ctx context.Context) {
	now := c.now()

	current, err := c.target.Replicas(ctx)
	if err != nil {
		// Without the current count we can't decide anything. The sample
		// history is kept: the router data is still valid.
		c.metrics.APIErrors.Inc()
		c.log.Error("read replicas failed; skipping tick", "err", err)
		return
	}
	c.metrics.CurrentReplicas.Set(float64(current))

	report, err := c.load.Fetch(ctx)
	if err != nil {
		// Fail safe. We drop the whole history, not just this sample: the
		// policy's windows assume samples with no gaps, so after an outage
		// every window has to fill up again with fresh data before we act on
		// it. With no samples, Decide holds (reason no_data). So a router
		// outage can delay a scale-down or scale-to-zero, but it can never
		// cause one.
		c.metrics.PollErrors.Inc()
		c.metrics.RoutersAnswered.Set(0)
		c.history = nil
		c.log.Warn("poll router load failed; holding", "err", err)
	} else {
		c.record(now, report)
	}

	d := policy.Decide(policy.Input{
		Now:           now,
		Current:       current,
		Samples:       c.history,
		LastScaleUp:   c.lastScaleUp,
		LastScaleDown: c.lastScaleDown,
	}, c.cfg)
	c.metrics.Decisions.WithLabelValues(string(d.Reason)).Inc()
	c.metrics.DesiredReplicas.Set(float64(d.Desired))
	c.logDecision(current, d)

	if d.Desired == current {
		return
	}
	if err := c.target.SetReplicas(ctx, d.Desired); err != nil {
		// Not retried here: the next tick re-reads the Deployment and decides
		// again with fresh data.
		c.metrics.APIErrors.Inc()
		c.log.Error("set replicas failed", "from", current, "to", d.Desired, "err", err)
		return
	}
	if d.Desired > current {
		c.lastScaleUp = now
		c.metrics.ScaleEvents.WithLabelValues("up").Inc()
	} else {
		c.lastScaleDown = now
		c.metrics.ScaleEvents.WithLabelValues("down").Inc()
	}
	if current == 0 {
		c.metrics.LastColdStart.Set(float64(now.Unix()))
	}
}

// record appends a sample and forgets samples no window can use any more.
func (c *Controller) record(now time.Time, r load.Report) {
	s := policy.Sample{
		At:                now,
		Queued:            r.Queued,
		Inflight:          r.Inflight,
		WaitingForBackend: r.WaitingForBackend,
		HealthyBackends:   r.HealthyBackends,
		Partial:           r.Partial(),
	}
	c.metrics.Demand.Set(float64(s.Demand()))
	c.metrics.RoutersAnswered.Set(float64(r.Routers))
	c.metrics.RoutersMissing.Set(float64(r.Missing))
	if r.Partial() {
		c.metrics.PartialPolls.Inc()
	}
	c.history = append(c.history, s)

	// Keep everything inside the longest window, plus the one sample just
	// before it: the policy needs that sample to know the window is covered.
	longest := max(c.cfg.ScaleUpWindow, c.cfg.ScaleDownCooldown, c.cfg.IdleToZero)
	cutoff := now.Add(-longest)
	for len(c.history) > 1 && !c.history[1].At.After(cutoff) {
		c.history = c.history[1:]
	}
}

// logDecision logs every replica change and every change of reason at Info.
// A hold with the same reason as the previous tick (e.g. "steady" every 2s)
// is logged at Debug so the log stays readable; set LOG_LEVEL=debug to see
// every tick.
func (c *Controller) logDecision(current int, d policy.Decision) {
	level := slog.LevelDebug
	if d.Desired != current || d.Reason != c.lastLogged.Reason {
		level = slog.LevelInfo
	}
	c.lastLogged = d
	var latest policy.Sample
	if n := len(c.history); n > 0 {
		latest = c.history[n-1]
	}
	c.log.Log(context.Background(), level, "decision",
		"current", current,
		"desired", d.Desired,
		"reason", string(d.Reason),
		"queued", latest.Queued,
		"inflight", latest.Inflight,
		"waiting_for_backend", latest.WaitingForBackend,
		"healthy_backends", latest.HealthyBackends,
		"partial", latest.Partial,
		"samples", len(c.history),
	)
}
