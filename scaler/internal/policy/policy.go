// Package policy holds the scaling decision: a pure function from
// (current replicas, recent load samples, config, last scale events) to the
// desired replica count.
//
// It does no I/O and never reads the clock: "now" is an input. That keeps
// every rule testable with a plain table of inputs and expected outputs, and
// keeps the messy parts (HTTP, Kubernetes, timers) in other packages.
package policy

import (
	"math"
	"time"
)

// Sample is one successful poll of the router's /internal/load endpoint
// (with several routers: the sum over the routers that answered).
type Sample struct {
	At                time.Time
	Queued            int // waiting in per-backend queues
	Inflight          int // being served by a backend right now
	WaitingForBackend int // held by the router because no backend is healthy
	HealthyBackends   int // backends the router currently considers healthy
	// Partial is true when some routers did not answer. The counts are then
	// a lower bound: the real demand is at least this high, maybe higher.
	// A lower bound can justify a scale-up, never a scale-down.
	Partial bool
}

// Demand is the number of requests that want a model-server slot right now.
// Requests held for a cold start count too: they are real users waiting.
func (s Sample) Demand() int {
	return s.Queued + s.Inflight + s.WaitingForBackend
}

// Config is the scaling policy. Defaults live in cmd/scaler.
type Config struct {
	MinReplicas int
	MaxReplicas int
	// TargetPerReplica is the demand one replica should carry. It defaults to
	// llama-server's parallel slots: beyond that, requests queue.
	TargetPerReplica float64
	// MaxScaleUpStep caps how many replicas one scale-up may add.
	MaxScaleUpStep int
	// ScaleUpWindow: demand must exceed the target for this long before we add
	// replicas. Filters out single-request spikes.
	ScaleUpWindow time.Duration
	// ScaleDownCooldown: demand must stay low for this long before we remove
	// one replica, and successive scale-downs are at least this far apart.
	ScaleDownCooldown time.Duration
	// IdleToZero: zero demand for this long scales to zero (if MinReplicas is 0).
	IdleToZero time.Duration
	// StartupGrace: after a scale-up, while some replicas are not yet healthy,
	// don't scale up again for up to this long. See Decide.
	StartupGrace time.Duration
}

// Input is everything Decide looks at.
type Input struct {
	Now     time.Time
	Current int // replicas in the Deployment spec (includes pods still starting)
	// Samples are successful polls, oldest first, with no gaps: the caller
	// clears them when a poll fails (see controller), so "every sample in the
	// window" really means "the whole window".
	Samples       []Sample
	LastScaleUp   time.Time // zero value: never
	LastScaleDown time.Time // zero value: never
}

// Reason says why Decide chose what it did. It is a fixed set of values so it
// can label a Prometheus counter without unbounded cardinality.
type Reason string

const (
	ReasonNoData       Reason = "no_data"       // no samples: hold, never scale down blind
	ReasonBelowMin     Reason = "below_min"     // spec is under MinReplicas
	ReasonAboveMax     Reason = "above_max"     // spec is over MaxReplicas
	ReasonColdStart    Reason = "cold_start"    // 0 -> 1 because someone is waiting
	ReasonIdleAtZero   Reason = "idle_at_zero"  // at 0 and nobody is waiting
	ReasonHighLoad     Reason = "high_load"     // sustained demand above target
	ReasonPodsStarting Reason = "pods_starting" // would scale up, but new pods aren't ready yet
	ReasonAtMax        Reason = "at_max"        // would scale up, but already at MaxReplicas
	ReasonPartialData  Reason = "partial_data"  // some routers did not answer: no scale-down
	ReasonIdleToZero   Reason = "idle_to_zero"  // no demand for IdleToZero
	ReasonLowLoad      Reason = "low_load"      // demand fits in one fewer replica for the cooldown
	ReasonSteady       Reason = "steady"        // nothing to do
)

// Decision is the output of Decide.
type Decision struct {
	Desired int
	Reason  Reason
}

// Decide returns the desired replica count. Rules, in priority order:
//
//  1. No data: hold. We never act, and above all never scale down, on missing data.
//  2. Clamp the spec into [MinReplicas, MaxReplicas].
//  3. At zero: go to 1 as soon as anyone is waiting (no window: a user is
//     blocked on us), else stay at 0.
//  4. Scale up when demand per replica has exceeded the target for the whole
//     ScaleUpWindow, to ceil(demand/target), capped by MaxScaleUpStep and
//     MaxReplicas. Held while pods from the last scale-up are still starting.
//     Partial samples count here: they are a lower bound of the demand.
//     If rule 4 does not apply and the latest sample is partial (some
//     routers did not answer), hold. Rules 5 and 6 also need a window with
//     no partial sample.
//  5. Scale to zero after IdleToZero of zero demand (only if MinReplicas is 0).
//  6. Scale down by one replica when demand has fit in (current-1) replicas
//     for the whole ScaleDownCooldown, and no scale event happened in that time.
//  7. Otherwise hold.
func Decide(in Input, cfg Config) Decision {
	if len(in.Samples) == 0 {
		return hold(in, ReasonNoData)
	}
	latest := in.Samples[len(in.Samples)-1]

	if in.Current < cfg.MinReplicas {
		return Decision{Desired: cfg.MinReplicas, Reason: ReasonBelowMin}
	}
	if in.Current > cfg.MaxReplicas {
		return Decision{Desired: cfg.MaxReplicas, Reason: ReasonAboveMax}
	}

	// Scale from zero is deliberately instant. The router is holding the
	// request (up to COLD_START_TIMEOUT) and the pod still has to be scheduled
	// and load the model, so every second we wait is added to that user's
	// latency. One replica is enough to start; rule 4 adds more once it is
	// serving and the load is measurable.
	if in.Current == 0 {
		if latest.Demand() > 0 && cfg.MaxReplicas >= 1 {
			return Decision{Desired: 1, Reason: ReasonColdStart}
		}
		return hold(in, ReasonIdleAtZero)
	}

	if d, ok := scaleUp(in, cfg, latest); ok {
		return d
	}
	// Some routers did not answer. The missing ones can hold any number of
	// requests, so this is no reason to remove capacity. (scaleToZero and
	// scaleDown also refuse a window with an older partial sample.)
	if latest.Partial {
		return hold(in, ReasonPartialData)
	}
	if d, ok := scaleToZero(in, cfg); ok {
		return d
	}
	if d, ok := scaleDown(in, cfg); ok {
		return d
	}
	return hold(in, ReasonSteady)
}

func scaleUp(in Input, cfg Config, latest Sample) (Decision, bool) {
	// The whole window must have been observed at the current size. Otherwise
	// samples taken before the last scale-up (when there were fewer replicas)
	// would immediately justify another one.
	if in.Now.Sub(in.LastScaleUp) < cfg.ScaleUpWindow {
		return Decision{}, false
	}
	window, covered := since(in.Samples, in.Now.Add(-cfg.ScaleUpWindow))
	if !covered {
		return Decision{}, false
	}
	// "Sustained" = every sample in the window is above target. Using the
	// minimum demand in the window as the level to size for is the same idea:
	// it is the load that has been present the entire time, not a peak.
	minDemand := window[0].Demand()
	for _, s := range window {
		minDemand = min(minDemand, s.Demand())
	}
	// Per-replica demand divides by the spec count, not by healthy backends,
	// so pods that are still starting already count as capacity.
	if float64(minDemand) <= cfg.TargetPerReplica*float64(in.Current) {
		return Decision{}, false
	}

	// Cold-start interplay: while new pods are still loading the model, the
	// queue is inflated because that capacity isn't serving yet. Reacting to it
	// would order more pods for load the pending pods will absorb. Hold until
	// they are healthy, but only for StartupGrace, so a pod that never becomes
	// ready (crash loop, unschedulable) can't freeze scaling forever.
	if latest.HealthyBackends < in.Current && in.Now.Sub(in.LastScaleUp) < cfg.StartupGrace {
		return hold(in, ReasonPodsStarting), true
	}
	if in.Current >= cfg.MaxReplicas {
		return hold(in, ReasonAtMax), true
	}

	desired := int(math.Ceil(float64(minDemand) / cfg.TargetPerReplica))
	desired = min(desired, in.Current+cfg.MaxScaleUpStep, cfg.MaxReplicas)
	return Decision{Desired: desired, Reason: ReasonHighLoad}, true
}

func scaleToZero(in Input, cfg Config) (Decision, bool) {
	if cfg.MinReplicas > 0 {
		return Decision{}, false
	}
	window, covered := since(in.Samples, in.Now.Add(-cfg.IdleToZero))
	if !covered || anyPartial(window) {
		return Decision{}, false
	}
	for _, s := range window {
		if s.Demand() > 0 {
			return Decision{}, false
		}
	}
	return Decision{Desired: 0, Reason: ReasonIdleToZero}, true
}

func scaleDown(in Input, cfg Config) (Decision, bool) {
	// Rule 6 never goes below 1: the last replica is only removed by the
	// (much longer) idle-to-zero rule, because 1 -> 0 makes the next user pay
	// a full cold start.
	floor := max(cfg.MinReplicas, 1)
	if in.Current <= floor {
		return Decision{}, false
	}
	lastEvent := in.LastScaleUp
	if in.LastScaleDown.After(lastEvent) {
		lastEvent = in.LastScaleDown
	}
	if in.Now.Sub(lastEvent) < cfg.ScaleDownCooldown {
		return Decision{}, false
	}
	window, covered := since(in.Samples, in.Now.Add(-cfg.ScaleDownCooldown))
	if !covered || anyPartial(window) {
		return Decision{}, false
	}
	// Hysteresis: scale up triggers at demand > target*current; scale down
	// requires demand <= target*(current-1) for the whole cooldown. After
	// removing a replica, per-replica demand is still <= target, so the
	// scale-up rule cannot fire until demand genuinely rises. The gap between
	// the two thresholds (one replica's worth of demand) plus the long
	// cooldown is what prevents flapping.
	limit := cfg.TargetPerReplica * float64(in.Current-1)
	for _, s := range window {
		if float64(s.Demand()) > limit {
			return Decision{}, false
		}
	}
	return Decision{Desired: in.Current - 1, Reason: ReasonLowLoad}, true
}

// since returns the samples at or after cutoff, and whether the history
// reaches back to cutoff at all. Without that coverage check, a scaler that
// just started (or just recovered from a poll error) would treat two seconds
// of data as "sustained for 60s".
func since(samples []Sample, cutoff time.Time) (window []Sample, covered bool) {
	if len(samples) == 0 || samples[0].At.After(cutoff) {
		return nil, false
	}
	for i, s := range samples {
		if !s.At.Before(cutoff) {
			return samples[i:], true
		}
	}
	// History is old enough but has nothing inside the window. Can't happen
	// when the newest sample is from "now", but be safe: no data, no action.
	return nil, false
}

// anyPartial reports whether a sample in window lacks some routers. A
// scale-down needs the full window with data from all routers, in the same
// way as it needs a window with no gaps.
func anyPartial(window []Sample) bool {
	for _, s := range window {
		if s.Partial {
			return true
		}
	}
	return false
}

func hold(in Input, r Reason) Decision {
	return Decision{Desired: in.Current, Reason: r}
}
