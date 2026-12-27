package backend

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

var testLimits = Limits{MaxInflight: 4, MaxQueue: 4}

var fastHealth = HealthConfig{Interval: 10 * time.Millisecond, Timeout: 100 * time.Millisecond}

func addrs(bs []*Backend) []string {
	var out []string
	for _, b := range bs {
		out = append(out, b.Addr)
	}
	return out
}

// healthServer answers /health with 200 while up is true, else 503.
func healthServer(t *testing.T, up *atomic.Bool) *httptest.Server {
	t.Helper()
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/health" && up.Load() {
			return
		}
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	t.Cleanup(s.Close)
	return s
}

// eventually polls cond for up to 2s.
func eventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for: %s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestPoolUpdateKeepsIdentity(t *testing.T) {
	p := NewPool(t.Context(), fastHealth, testLimits)
	p.Update([]string{"http://b:1", "http://a:1"})
	if got := addrs(p.All()); len(got) != 2 || got[0] != "http://a:1" {
		t.Fatalf("All = %q", got)
	}
	a := p.All()[0]

	// a stays, b leaves, c joins; a keeps its identity (and so its state).
	p.Update([]string{"http://a:1", "http://c:1", "not a url"})
	got := p.All()
	if len(got) != 2 || got[0] != a || got[1].Addr != "http://c:1" {
		t.Fatalf("All = %q", addrs(got))
	}
	p.Update(nil)
	if len(p.All()) != 0 {
		t.Fatal("pool should be empty")
	}
}

func TestHealthTransitions(t *testing.T) {
	var up atomic.Bool
	srv := healthServer(t, &up)
	p := NewPool(t.Context(), fastHealth, testLimits)
	p.Update([]string{srv.URL})

	// Starts unhealthy (model "loading").
	time.Sleep(30 * time.Millisecond)
	if h, total := p.Counts(); h != 0 || total != 1 {
		t.Fatalf("counts = %d/%d, want 0/1", h, total)
	}

	up.Store(true)
	eventually(t, "backend becomes healthy", func() bool { return len(p.Healthy()) == 1 })

	up.Store(false)
	eventually(t, "backend leaves after failed probes", func() bool { return len(p.Healthy()) == 0 })

	up.Store(true)
	eventually(t, "backend rejoins", func() bool { return len(p.Healthy()) == 1 })
}

func TestMarkFailedEjectsUntilNextGoodProbe(t *testing.T) {
	var up atomic.Bool
	up.Store(true)
	srv := healthServer(t, &up)
	// Slow probes, so the ejection is observable before the next probe.
	p := NewPool(t.Context(), HealthConfig{Interval: 200 * time.Millisecond, Timeout: time.Second}, testLimits)
	p.Update([]string{srv.URL})
	eventually(t, "healthy", func() bool { return len(p.Healthy()) == 1 })

	b := p.Healthy()[0]
	p.MarkFailed(b)
	if p.IsHealthy(b) {
		t.Fatal("backend still healthy after MarkFailed")
	}
	eventually(t, "rejoin after a good probe", func() bool { return p.IsHealthy(b) })
}

func TestWaitForHealthy(t *testing.T) {
	var up atomic.Bool
	srv := healthServer(t, &up)
	p := NewPool(t.Context(), fastHealth, testLimits)

	// No backends at all: times out.
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	if err := p.WaitForHealthy(ctx); err == nil {
		t.Fatal("want timeout with no backends")
	}

	done := make(chan error, 1)
	go func() { done <- p.WaitForHealthy(t.Context()) }()
	p.Update([]string{srv.URL}) // discovered, but still loading
	time.Sleep(30 * time.Millisecond)
	select {
	case <-done:
		t.Fatal("returned before any backend was healthy")
	default:
	}
	up.Store(true)
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("WaitForHealthy did not wake up")
	}
}

func TestRemovedBackendStopsBeingHealthy(t *testing.T) {
	var up atomic.Bool
	up.Store(true)
	srv := healthServer(t, &up)
	p := NewPool(t.Context(), fastHealth, testLimits)
	p.Update([]string{srv.URL})
	eventually(t, "healthy", func() bool { return len(p.Healthy()) == 1 })
	b := p.Healthy()[0]
	p.Update(nil)
	if p.IsHealthy(b) || len(p.Healthy()) != 0 {
		t.Fatal("removed backend is still routable")
	}
}

func TestEjectionWakesQueuedRequests(t *testing.T) {
	var up atomic.Bool
	up.Store(true)
	srv := healthServer(t, &up)
	p := NewPool(t.Context(), HealthConfig{Interval: time.Hour, Timeout: time.Second}, Limits{MaxInflight: 1, MaxQueue: 4})
	p.Update([]string{srv.URL})
	eventually(t, "healthy", func() bool { return len(p.Healthy()) == 1 })
	b := p.Healthy()[0]
	b.Acquire(context.Background())

	got := make(chan error, 1)
	go func() { _, err := b.Acquire(context.Background()); got <- err }()
	eventually(t, "queued", func() bool { return b.Queued() == 1 })

	p.MarkFailed(b)
	if err := <-got; !errors.Is(err, ErrBackendGone) {
		t.Fatalf("queued request got %v, want ErrBackendGone", err)
	}
	b.Release()

	// Removal by discovery has the same effect.
	p2 := NewPool(t.Context(), HealthConfig{Interval: time.Hour, Timeout: time.Second}, Limits{MaxInflight: 1, MaxQueue: 4})
	p2.Update([]string{srv.URL})
	eventually(t, "healthy", func() bool { return len(p2.Healthy()) == 1 })
	b2 := p2.Healthy()[0]
	b2.Acquire(context.Background())
	go func() { _, err := b2.Acquire(context.Background()); got <- err }()
	eventually(t, "queued", func() bool { return b2.Queued() == 1 })
	p2.Update(nil)
	if err := <-got; !errors.Is(err, ErrBackendGone) {
		t.Fatalf("queued request got %v after removal, want ErrBackendGone", err)
	}
}

// Two healthy backends, one slot each. a is busy with 1 running and 2
// queued requests; b is idle. Rebalance moves the oldest queued request
// of a to b, and only one: then b has no free slot.
func TestRebalanceMovesOldestQueuedRequestToIdleBackend(t *testing.T) {
	var up atomic.Bool
	up.Store(true)
	srvA, srvB := healthServer(t, &up), healthServer(t, &up)
	p := NewPool(t.Context(), HealthConfig{Interval: time.Hour, Timeout: time.Second}, Limits{MaxInflight: 1, MaxQueue: 4})
	p.Update([]string{srvA.URL, srvB.URL})
	eventually(t, "healthy", func() bool { return len(p.Healthy()) == 2 })
	a, b := p.Healthy()[0], p.Healthy()[1]

	a.Acquire(context.Background()) // the running request on a
	type result struct {
		got *Backend
		err error
	}
	first, second := make(chan result, 1), make(chan result, 1)
	go func() { got, err := a.Acquire(context.Background()); first <- result{got, err} }()
	eventually(t, "first queued", func() bool { return a.Queued() == 1 })
	go func() { got, err := a.Acquire(context.Background()); second <- result{got, err} }()
	eventually(t, "second queued", func() bool { return a.Queued() == 2 })

	if n := p.Rebalance(); n != 1 {
		t.Fatalf("Rebalance moved %d requests, want 1", n)
	}
	r := <-first
	if r.err != nil || r.got != b {
		t.Fatalf("oldest queued request got (%v, %v), want a slot on b", r.got, r.err)
	}
	if a.Queued() != 1 || a.Inflight() != 1 || b.Inflight() != 1 {
		t.Fatalf("after move: a queued %d inflight %d, b inflight %d; want 1, 1, 1", a.Queued(), a.Inflight(), b.Inflight())
	}

	// b is full now: nothing more moves. When b finishes, the next
	// Rebalance moves the second request.
	if n := p.Rebalance(); n != 0 {
		t.Fatalf("Rebalance moved %d with no free slot, want 0", n)
	}
	b.Release()
	if n := p.Rebalance(); n != 1 {
		t.Fatalf("Rebalance moved %d after b finished, want 1", n)
	}
	if r := <-second; r.err != nil || r.got != b {
		t.Fatalf("second queued request got (%v, %v), want a slot on b", r.got, r.err)
	}
}

// With no queue anywhere, Rebalance moves nothing and leaves no slot
// taken.
func TestRebalanceWithoutQueuesDoesNothing(t *testing.T) {
	var up atomic.Bool
	up.Store(true)
	srvA, srvB := healthServer(t, &up), healthServer(t, &up)
	p := NewPool(t.Context(), HealthConfig{Interval: time.Hour, Timeout: time.Second}, Limits{MaxInflight: 2, MaxQueue: 4})
	p.Update([]string{srvA.URL, srvB.URL})
	eventually(t, "healthy", func() bool { return len(p.Healthy()) == 2 })
	a, b := p.Healthy()[0], p.Healthy()[1]
	a.Acquire(context.Background())
	if n := p.Rebalance(); n != 0 {
		t.Fatalf("Rebalance moved %d, want 0", n)
	}
	if a.Inflight() != 1 || b.Inflight() != 0 {
		t.Fatalf("inflight a %d b %d, want 1 and 0", a.Inflight(), b.Inflight())
	}
}

// A request that gives up (context ends) at the moment it is moved must
// free the slot on the new backend, not on the old one.
func TestMovedRequestThatGivesUpFreesTheNewSlot(t *testing.T) {
	from, to := NewLimiter(1, 4), NewLimiter(1, 4)
	acq(from, context.Background()) // running
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- acq(from, ctx) }()
	eventually(t, "queued", func() bool { return from.Queued() == 1 })

	// Cancel and move at the same moment. Either the waiter leaves the
	// queue first (handOff finds nobody), or it is moved and sees the
	// cancel too (the race path in Acquire). Both must leave no slot.
	if !to.reserve() {
		t.Fatal("reserve on an idle limiter failed")
	}
	cancel()
	if !from.handOff(to) {
		to.Release() // nobody to move: free the reserved slot
	}
	if err := <-done; err == nil {
		to.Release() // the request got the slot before the cancel
	}
	if to.Inflight() != 0 || from.Inflight() != 1 {
		t.Fatalf("inflight to %d from %d, want 0 and 1", to.Inflight(), from.Inflight())
	}
}
