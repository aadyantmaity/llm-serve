package controller

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/aadyantmaity/llm-serve/scaler/internal/load"
	"github.com/aadyantmaity/llm-serve/scaler/internal/policy"
)

type fakeLoad struct {
	report load.Report
	err    error
}

func (f *fakeLoad) Fetch(context.Context) (load.Report, error) { return f.report, f.err }

type fakeTarget struct {
	replicas int
	getErr   error
	setErr   error
	sets     []int
}

func (f *fakeTarget) Replicas(context.Context) (int, error) { return f.replicas, f.getErr }

func (f *fakeTarget) SetReplicas(_ context.Context, n int) error {
	if f.setErr != nil {
		return f.setErr
	}
	f.sets = append(f.sets, n)
	f.replicas = n
	return nil
}

type harness struct {
	c      *Controller
	load   *fakeLoad
	target *fakeTarget
	m      *Metrics
	now    time.Time
}

func newHarness(replicas int) *harness {
	cfg := policy.Config{
		MaxReplicas:       4,
		TargetPerReplica:  4,
		MaxScaleUpStep:    2,
		ScaleUpWindow:     10 * time.Second,
		ScaleDownCooldown: 60 * time.Second,
		IdleToZero:        5 * time.Minute,
		StartupGrace:      3 * time.Minute,
	}
	h := &harness{
		load:   &fakeLoad{},
		target: &fakeTarget{replicas: replicas},
		m:      NewMetrics(prometheus.NewRegistry()),
		now:    time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC),
	}
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	h.c = New(cfg, h.load, h.target, log, h.m)
	h.c.now = func() time.Time { return h.now }
	return h
}

// run ticks every 2s for d of simulated time.
func (h *harness) run(d time.Duration) {
	for end := h.now.Add(d); h.now.Before(end); h.now = h.now.Add(2 * time.Second) {
		h.c.Tick(context.Background())
	}
}

func TestColdStartIsImmediate(t *testing.T) {
	h := newHarness(0)
	h.load.report = load.Report{WaitingForBackend: 1}
	h.c.Tick(context.Background())
	if h.target.replicas != 1 {
		t.Fatalf("replicas = %d after one tick with a waiting request, want 1", h.target.replicas)
	}
	if got := testutil.ToFloat64(h.m.LastColdStart); got != float64(h.now.Unix()) {
		t.Errorf("last cold start = %v, want %v", got, h.now.Unix())
	}
	if got := testutil.ToFloat64(h.m.Decisions.WithLabelValues("cold_start")); got != 1 {
		t.Errorf("cold_start decisions = %v, want 1", got)
	}
}

// TestLifecycle walks through 0 -> 1 -> up -> down -> 0 with the real policy.
func TestLifecycle(t *testing.T) {
	h := newHarness(0)

	h.load.report = load.Report{WaitingForBackend: 3}
	h.run(2 * time.Second)
	if h.target.replicas != 1 {
		t.Fatalf("cold start: replicas = %d, want 1", h.target.replicas)
	}

	// The pod comes up and is overloaded: 12 requests on 1 replica.
	h.load.report = load.Report{Inflight: 4, Queued: 8, HealthyBackends: 1}
	h.run(12 * time.Second)
	if h.target.replicas != 3 {
		t.Fatalf("scale up: replicas = %d, want 3", h.target.replicas)
	}

	// New pods take a while; the queue stays high but we must not pile on.
	h.run(30 * time.Second)
	if h.target.replicas != 3 {
		t.Fatalf("during cold start: replicas = %d, want 3 (hold)", h.target.replicas)
	}

	// Load drops to 2 requests. Step down one replica per cooldown, to 1.
	h.load.report = load.Report{Inflight: 2, HealthyBackends: 3}
	h.run(62 * time.Second)
	if h.target.replicas != 2 {
		t.Fatalf("first scale down: replicas = %d, want 2", h.target.replicas)
	}
	h.run(62 * time.Second)
	if h.target.replicas != 1 {
		t.Fatalf("second scale down: replicas = %d, want 1", h.target.replicas)
	}

	// Idle: scale to zero after 5 minutes, not before.
	h.load.report = load.Report{HealthyBackends: 1}
	h.run(4 * time.Minute)
	if h.target.replicas != 1 {
		t.Fatalf("after 4m idle: replicas = %d, want 1", h.target.replicas)
	}
	h.run(62 * time.Second)
	if h.target.replicas != 0 {
		t.Fatalf("after 5m idle: replicas = %d, want 0", h.target.replicas)
	}

	want := []int{1, 3, 2, 1, 0}
	if len(h.target.sets) != len(want) {
		t.Fatalf("scale history = %v, want %v", h.target.sets, want)
	}
	for i := range want {
		if h.target.sets[i] != want[i] {
			t.Fatalf("scale history = %v, want %v", h.target.sets, want)
		}
	}
}

func TestPollErrorNeverScalesDown(t *testing.T) {
	h := newHarness(3)
	h.load.report = load.Report{HealthyBackends: 3}
	h.run(50 * time.Second) // almost a full cooldown of idle data

	h.load.err = errors.New("router down")
	h.run(30 * time.Second)
	if h.target.replicas != 3 {
		t.Fatalf("replicas changed to %d while the router was down", h.target.replicas)
	}
	if len(h.c.history) != 0 {
		t.Errorf("history has %d samples after a poll error, want 0", len(h.c.history))
	}
	if got := testutil.ToFloat64(h.m.PollErrors); got != 15 {
		t.Errorf("poll errors = %v, want 15", got)
	}

	// Router recovers with idle load. The 50s collected before the outage
	// must not count: we need a fresh full cooldown before scaling down.
	h.load.err = nil
	h.run(58 * time.Second)
	if h.target.replicas != 3 {
		t.Fatalf("scaled down %ds after recovery using pre-outage data", 58)
	}
	h.run(4 * time.Second)
	if h.target.replicas != 2 {
		t.Fatalf("replicas = %d after a full fresh cooldown, want 2", h.target.replicas)
	}
}

func TestKubeErrors(t *testing.T) {
	t.Run("read failure skips the tick", func(t *testing.T) {
		h := newHarness(0)
		h.target.getErr = errors.New("apiserver unavailable")
		h.load.report = load.Report{WaitingForBackend: 1}
		h.c.Tick(context.Background())
		if len(h.target.sets) != 0 {
			t.Errorf("scaled without knowing current replicas: %v", h.target.sets)
		}
		if got := testutil.ToFloat64(h.m.APIErrors); got != 1 {
			t.Errorf("api errors = %v, want 1", got)
		}
	})
	t.Run("write failure is retried on the next tick", func(t *testing.T) {
		h := newHarness(0)
		h.target.setErr = errors.New("conflict")
		h.load.report = load.Report{WaitingForBackend: 1}
		h.c.Tick(context.Background())
		if !h.c.lastScaleUp.IsZero() {
			t.Error("lastScaleUp set although the write failed")
		}
		h.target.setErr = nil
		h.now = h.now.Add(2 * time.Second)
		h.c.Tick(context.Background())
		if h.target.replicas != 1 {
			t.Errorf("replicas = %d after retry, want 1", h.target.replicas)
		}
	})
}

func TestHistoryIsBounded(t *testing.T) {
	h := newHarness(1)
	h.load.report = load.Report{Inflight: 1, HealthyBackends: 1}
	h.run(30 * time.Minute)
	// 5 min window at 2s = 151 samples, plus the one just before the window.
	if n := len(h.c.history); n > 152 {
		t.Errorf("history has %d samples, want <= 152", n)
	}
}

func TestRunStopsOnCancel(t *testing.T) {
	h := newHarness(1)
	h.c.now = time.Now
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		h.c.Run(ctx, 10*time.Millisecond)
		close(done)
	}()
	time.Sleep(50 * time.Millisecond)
	cancel()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("Run did not return after cancel")
	}
}
