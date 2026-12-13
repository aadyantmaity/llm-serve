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
	go func() { got <- b.Acquire(context.Background()) }()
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
	go func() { got <- b2.Acquire(context.Background()) }()
	eventually(t, "queued", func() bool { return b2.Queued() == 1 })
	p2.Update(nil)
	if err := <-got; !errors.Is(err, ErrBackendGone) {
		t.Fatalf("queued request got %v after removal, want ErrBackendGone", err)
	}
}
