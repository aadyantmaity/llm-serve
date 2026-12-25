package policy

import (
	"testing"
	"time"
)

var t0 = time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)

func testConfig() Config {
	return Config{
		MinReplicas:       0,
		MaxReplicas:       4,
		TargetPerReplica:  4,
		MaxScaleUpStep:    2,
		ScaleUpWindow:     10 * time.Second,
		ScaleDownCooldown: 60 * time.Second,
		IdleToZero:        5 * time.Minute,
		StartupGrace:      3 * time.Minute,
	}
}

// steady returns samples every 2s covering [now-span, now], all with the same
// demand (as inflight) and healthy count.
func steady(now time.Time, span time.Duration, demand, healthy int) []Sample {
	var out []Sample
	for at := now.Add(-span); !at.After(now); at = at.Add(2 * time.Second) {
		out = append(out, Sample{At: at, Inflight: demand, HealthyBackends: healthy})
	}
	return out
}

// withLast replaces the newest sample's fields.
func withLast(samples []Sample, f func(*Sample)) []Sample {
	f(&samples[len(samples)-1])
	return samples
}

func concat(parts ...[]Sample) []Sample {
	var out []Sample
	for _, p := range parts {
		out = append(out, p...)
	}
	return out
}

func TestDecide(t *testing.T) {
	now := t0.Add(time.Hour)
	long := 6 * time.Minute // longer than every window
	cfg := testConfig()

	tests := []struct {
		name   string
		cfg    func(*Config)
		in     Input
		want   int
		reason Reason
	}{
		// Rule 1: missing data.
		{
			name:   "no samples holds, even at a size we'd normally shrink",
			in:     Input{Now: now, Current: 3},
			want:   3,
			reason: ReasonNoData,
		},

		// Rule 2: clamping.
		{
			name:   "below min goes to min",
			cfg:    func(c *Config) { c.MinReplicas = 2 },
			in:     Input{Now: now, Current: 1, Samples: steady(now, long, 0, 1)},
			want:   2,
			reason: ReasonBelowMin,
		},
		{
			name:   "above max goes to max",
			in:     Input{Now: now, Current: 6, Samples: steady(now, long, 0, 6)},
			want:   4,
			reason: ReasonAboveMax,
		},

		// Rule 3: scale from zero.
		{
			name: "0 -> 1 immediately on a single waiting request, no window",
			in: Input{Now: now, Current: 0, Samples: []Sample{
				{At: now, WaitingForBackend: 1},
			}},
			want:   1,
			reason: ReasonColdStart,
		},
		{
			name: "0 -> 1 only, even with a big burst waiting",
			in: Input{Now: now, Current: 0, Samples: []Sample{
				{At: now, WaitingForBackend: 50},
			}},
			want:   1,
			reason: ReasonColdStart,
		},
		{
			name:   "stays at 0 with no demand",
			in:     Input{Now: now, Current: 0, Samples: steady(now, long, 0, 0)},
			want:   0,
			reason: ReasonIdleAtZero,
		},
		{
			name: "0 -> 1 ignores a scale-up just before (no cooldown on cold start)",
			in: Input{Now: now, Current: 0, LastScaleDown: now.Add(-time.Second),
				Samples: []Sample{{At: now, WaitingForBackend: 1}}},
			want:   1,
			reason: ReasonColdStart,
		},

		// Rule 4: scale up.
		{
			name:   "sustained demand above target scales to ceil(demand/target)",
			in:     Input{Now: now, Current: 1, Samples: steady(now, long, 7, 1)},
			want:   2, // ceil(7/4)
			reason: ReasonHighLoad,
		},
		{
			name:   "demand exactly at target does not scale up",
			in:     Input{Now: now, Current: 2, Samples: steady(now, long, 8, 2)},
			want:   2,
			reason: ReasonSteady,
		},
		{
			name: "one dip inside the window blocks scale-up (not sustained)",
			in: Input{Now: now, Current: 1, Samples: concat(
				steady(now.Add(-6*time.Second), long, 9, 1),
				[]Sample{{At: now.Add(-4 * time.Second), Inflight: 2, HealthyBackends: 1}},
				steady(now, 2*time.Second, 9, 1),
			)},
			want:   1,
			reason: ReasonSteady,
		},
		{
			name:   "sizes for the minimum in the window, not the peak",
			in:     Input{Now: now, Current: 1, Samples: withLast(steady(now, long, 9, 1), func(s *Sample) { s.Inflight = 40 })},
			want:   3, // ceil(9/4), the spike to 40 is ignored
			reason: ReasonHighLoad,
		},
		{
			name: "history shorter than the window: no scale-up yet",
			in:   Input{Now: now, Current: 1, Samples: steady(now, 8*time.Second, 20, 1)},
			want: 1,
			// Falls through: not covered for up, down or zero.
			reason: ReasonSteady,
		},
		{
			name:   "step limit caps a large jump",
			in:     Input{Now: now, Current: 1, Samples: steady(now, long, 40, 1)},
			want:   3, // 1 + MaxScaleUpStep, not ceil(40/4)=10
			reason: ReasonHighLoad,
		},
		{
			name:   "max replicas caps the jump",
			in:     Input{Now: now, Current: 3, Samples: steady(now, long, 40, 3)},
			want:   4,
			reason: ReasonHighLoad,
		},
		{
			name:   "already at max: hold",
			in:     Input{Now: now, Current: 4, Samples: steady(now, long, 40, 4)},
			want:   4,
			reason: ReasonAtMax,
		},
		{
			name: "waiting_for_backend counts as demand when replicas exist",
			in: Input{Now: now, Current: 1, Samples: func() []Sample {
				s := steady(now, long, 0, 0)
				for i := range s {
					s[i].WaitingForBackend = 10
				}
				return s
			}(), LastScaleUp: now.Add(-10 * time.Minute)},
			want:   3,
			reason: ReasonHighLoad,
		},
		{
			name:   "queued counts as demand",
			in:     Input{Now: now, Current: 1, Samples: queuedOnly(steady(now, long, 0, 1), 6)},
			want:   2,
			reason: ReasonHighLoad,
		},
		{
			name: "window must postdate the last scale-up",
			in: Input{Now: now, Current: 2, Samples: steady(now, long, 20, 2),
				LastScaleUp: now.Add(-5 * time.Second)},
			want:   2,
			reason: ReasonSteady,
		},

		// Rule 4: cold-start interplay.
		{
			name: "pods still starting after a recent scale-up: hold",
			in: Input{Now: now, Current: 3, Samples: steady(now, long, 20, 1),
				LastScaleUp: now.Add(-30 * time.Second)},
			want:   3,
			reason: ReasonPodsStarting,
		},
		{
			name: "pods starting longer than the grace: scale up anyway",
			in: Input{Now: now, Current: 2, Samples: steady(now, long, 20, 1),
				LastScaleUp: now.Add(-4 * time.Minute)},
			want:   4,
			reason: ReasonHighLoad,
		},
		{
			name: "starting pods count as capacity: no scale-up if spec covers demand",
			in: Input{Now: now, Current: 3, Samples: steady(now, long, 12, 1),
				LastScaleUp: now.Add(-30 * time.Second)},
			want:   3,
			reason: ReasonSteady,
		},

		// Rule 5: idle to zero.
		{
			name:   "zero demand for IdleToZero scales straight to zero",
			in:     Input{Now: now, Current: 2, Samples: steady(now, 5*time.Minute, 0, 2)},
			want:   0,
			reason: ReasonIdleToZero,
		},
		{
			name: "one request inside the idle window prevents scale to zero",
			in: Input{Now: now, Current: 1, Samples: concat(
				[]Sample{{At: now.Add(-5 * time.Minute), Inflight: 1, HealthyBackends: 1}},
				steady(now, 4*time.Minute, 0, 1),
			)},
			want:   1,
			reason: ReasonSteady,
		},
		{
			name:   "idle history shorter than IdleToZero: 1 replica stays",
			in:     Input{Now: now, Current: 1, Samples: steady(now, 4*time.Minute, 0, 1)},
			want:   1,
			reason: ReasonSteady,
		},
		{
			name:   "MinReplicas > 0 disables scale to zero",
			cfg:    func(c *Config) { c.MinReplicas = 1 },
			in:     Input{Now: now, Current: 1, Samples: steady(now, long, 0, 1)},
			want:   1,
			reason: ReasonSteady,
		},

		// Rule 6: scale down.
		{
			name:   "low demand for the cooldown removes exactly one replica",
			in:     Input{Now: now, Current: 4, Samples: steady(now, 2*time.Minute, 1, 4)},
			want:   3,
			reason: ReasonLowLoad,
		},
		{
			name:   "demand that fits exactly in current-1 scales down",
			in:     Input{Now: now, Current: 3, Samples: steady(now, 2*time.Minute, 8, 3)},
			want:   2,
			reason: ReasonLowLoad,
		},
		{
			name:   "hysteresis: below the up-threshold but not fitting in current-1 holds",
			in:     Input{Now: now, Current: 3, Samples: steady(now, 2*time.Minute, 9, 3)},
			want:   3,
			reason: ReasonSteady,
		},
		{
			name: "one spike inside the cooldown blocks scale-down",
			in: Input{Now: now, Current: 3, Samples: concat(
				steady(now.Add(-32*time.Second), 2*time.Minute, 1, 3),
				[]Sample{{At: now.Add(-30 * time.Second), Inflight: 12, HealthyBackends: 3}},
				steady(now, 28*time.Second, 1, 3),
			)},
			want:   3,
			reason: ReasonSteady,
		},
		{
			name:   "history shorter than cooldown: no scale-down",
			in:     Input{Now: now, Current: 3, Samples: steady(now, 50*time.Second, 1, 3)},
			want:   3,
			reason: ReasonSteady,
		},
		{
			name: "recent scale-down: wait a full cooldown before the next step",
			in: Input{Now: now, Current: 3, Samples: steady(now, 2*time.Minute, 1, 3),
				LastScaleDown: now.Add(-30 * time.Second)},
			want:   3,
			reason: ReasonSteady,
		},
		{
			name: "recent scale-up: no scale-down within the cooldown",
			in: Input{Now: now, Current: 3, Samples: steady(now, 2*time.Minute, 1, 3),
				LastScaleUp: now.Add(-30 * time.Second)},
			want:   3,
			reason: ReasonSteady,
		},
		{
			name: "scale-down allowed once the cooldown since the last event has passed",
			in: Input{Now: now, Current: 3, Samples: steady(now, 2*time.Minute, 1, 3),
				LastScaleDown: now.Add(-61 * time.Second)},
			want:   2,
			reason: ReasonLowLoad,
		},
		{
			name:   "scale-down never takes the last replica (only idle-to-zero does)",
			in:     Input{Now: now, Current: 1, Samples: steady(now, 2*time.Minute, 0, 1)},
			want:   1,
			reason: ReasonSteady,
		},
		{
			name:   "scale-down respects MinReplicas",
			cfg:    func(c *Config) { c.MinReplicas = 2 },
			in:     Input{Now: now, Current: 2, Samples: steady(now, 2*time.Minute, 0, 2)},
			want:   2,
			reason: ReasonSteady,
		},

		// Partial data: some routers did not answer (several router replicas).
		{
			name:   "partial data scales up: the answers are a lower bound",
			in:     Input{Now: now, Current: 1, Samples: partial(steady(now, long, 7, 1))},
			want:   2,
			reason: ReasonHighLoad,
		},
		{
			name:   "partial data at zero still cold-starts",
			in:     Input{Now: now, Current: 0, Samples: partial([]Sample{{At: now, WaitingForBackend: 1}})},
			want:   1,
			reason: ReasonColdStart,
		},
		{
			name:   "partial data never scales down",
			in:     Input{Now: now, Current: 3, Samples: partial(steady(now, long, 1, 3))},
			want:   3,
			reason: ReasonPartialData,
		},
		{
			name:   "partial data never scales to zero",
			in:     Input{Now: now, Current: 1, Samples: partial(steady(now, long, 0, 1))},
			want:   1,
			reason: ReasonPartialData,
		},
		{
			name: "one partial sample in the cooldown blocks the scale-down",
			in: Input{Now: now, Current: 3, Samples: concat(
				steady(now.Add(-62*time.Second), time.Minute, 1, 3),
				partial(steady(now.Add(-30*time.Second), 0, 1, 3)),
				steady(now, 28*time.Second, 1, 3),
			)},
			want:   3,
			reason: ReasonSteady,
		},
		{
			name: "one partial sample in the idle window blocks scale to zero",
			in: Input{Now: now, Current: 1, Samples: concat(
				steady(now.Add(-2*time.Minute), long, 0, 1),
				partial(steady(now.Add(-118*time.Second), 0, 0, 1)),
				steady(now, 116*time.Second, 0, 1),
			)},
			want:   1,
			reason: ReasonSteady,
		},
		{
			name: "a partial sample older than the cooldown does not block it",
			in: Input{Now: now, Current: 3, Samples: concat(
				partial(steady(now.Add(-70*time.Second), 0, 1, 3)),
				steady(now, 68*time.Second, 1, 3),
			)},
			want:   2,
			reason: ReasonLowLoad,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			c := cfg
			if tc.cfg != nil {
				tc.cfg(&c)
			}
			got := Decide(tc.in, c)
			if got.Desired != tc.want || got.Reason != tc.reason {
				t.Errorf("Decide() = {%d, %s}, want {%d, %s}", got.Desired, got.Reason, tc.want, tc.reason)
			}
		})
	}
}

// partial marks every sample as partial (some routers did not answer).
func partial(s []Sample) []Sample {
	for i := range s {
		s[i].Partial = true
	}
	return s
}

func queuedOnly(s []Sample, n int) []Sample {
	for i := range s {
		s[i].Inflight = 0
		s[i].Queued = n
	}
	return s
}

// TestNoFlapping simulates demand hovering around a threshold and checks the
// replica count changes at most once. It exercises the hysteresis property
// rather than one rule.
func TestNoFlapping(t *testing.T) {
	cfg := testConfig()
	current := 2
	var samples []Sample
	var lastUp, lastDown time.Time
	changes := 0
	// Demand oscillates between 7 and 9 around the 2-replica threshold (8).
	for i := 0; i < 300; i++ { // 10 minutes at 2s
		now := t0.Add(time.Duration(i) * 2 * time.Second)
		demand := 7
		if i%3 == 0 {
			demand = 9
		}
		samples = append(samples, Sample{At: now, Inflight: demand, HealthyBackends: current})
		d := Decide(Input{Now: now, Current: current, Samples: samples, LastScaleUp: lastUp, LastScaleDown: lastDown}, cfg)
		if d.Desired > current {
			lastUp = now
		} else if d.Desired < current {
			lastDown = now
		}
		if d.Desired != current {
			changes++
			current = d.Desired
		}
	}
	if changes != 0 {
		t.Errorf("replicas changed %d times under oscillating demand, want 0", changes)
	}
}

func TestSince(t *testing.T) {
	s := steady(t0, 10*time.Second, 1, 1) // t0-10s .. t0
	if _, ok := since(s, t0.Add(-20*time.Second)); ok {
		t.Error("history of 10s should not cover a 20s window")
	}
	w, ok := since(s, t0.Add(-10*time.Second))
	if !ok || len(w) != 6 {
		t.Errorf("since(-10s) = %d samples, covered=%v; want 6, true", len(w), ok)
	}
	if _, ok := since(nil, t0); ok {
		t.Error("empty history should not cover anything")
	}
}
