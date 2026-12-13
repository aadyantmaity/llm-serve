package proxy

import (
	"bufio"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/aadyantmaity/llm-serve/router/internal/fakellm"
)

func newFake(t *testing.T, cfg fakellm.Config) (*httptest.Server, *fakellm.Server) {
	t.Helper()
	f := fakellm.New(cfg)
	s := httptest.NewServer(f)
	t.Cleanup(s.Close)
	return s, f
}

// TestHungBackendFirstByteTimeout: one backend accepts requests and never
// answers. A streamed request that lands on it times out before the first
// byte, is retried on the other backend and succeeds; the hung backend is
// ejected.
func TestHungBackendFirstByteTimeout(t *testing.T) {
	hung, hungFake := newFake(t, fakellm.Config{Hang: true})
	good, _ := newFake(t, fakellm.Config{})
	// Probe only once (at discovery), so a good /health from the hung
	// backend cannot add it back during the test.
	s := newTestServerHealth(t, slowHealth, hung.URL, good.URL)
	s.opts.Timeouts = Timeouts{FirstByte: 200 * time.Millisecond}
	eventuallyHealthy(t, s, 2)
	router := httptest.NewServer(s.Handler())
	defer router.Close()

	// Round-robin: of two requests, one picks the hung backend first.
	for i := 0; i < 2; i++ {
		start := time.Now()
		resp, err := http.Post(router.URL+"/v1/completions", "application/json", strings.NewReader(`{"stream":true,"max_tokens":2}`))
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != 200 || !strings.Contains(string(body), "[DONE]") || resp.Header.Get("X-Backend") != good.URL {
			t.Fatalf("request %d: %d from %q: %q", i, resp.StatusCode, resp.Header.Get("X-Backend"), body)
		}
		if took := time.Since(start); took > 2*time.Second {
			t.Errorf("request %d took %v; the timeout did not work", i, took)
		}
	}
	if hungFake.Requests.Load() != 1 {
		t.Errorf("hung backend got %d requests, want 1 (then ejected)", hungFake.Requests.Load())
	}
	if got := testutil.ToFloat64(s.metrics.Timeouts.WithLabelValues("first_byte")); got != 1 {
		t.Errorf("timeouts_total{first_byte} = %v, want 1", got)
	}
	if got := testutil.ToFloat64(s.metrics.Retries.WithLabelValues("timeout_first_byte")); got != 1 {
		t.Errorf("retries_total{timeout_first_byte} = %v, want 1", got)
	}
	// The hung backend still passes /health, so only passive ejection
	// can have removed it.
	if h, _ := s.pool.Counts(); h != 1 {
		t.Errorf("healthy backends = %d, want 1 (hung one ejected)", h)
	}
}

// TestNonStreamRequestTimeout: a non-streamed request gets its headers only
// at the end, so it is limited by the total request timeout instead.
func TestNonStreamRequestTimeout(t *testing.T) {
	hung, _ := newFake(t, fakellm.Config{Hang: true})
	good, _ := newFake(t, fakellm.Config{})
	s := newTestServerHealth(t, slowHealth, hung.URL, good.URL)
	// A first-byte timeout must not apply to non-streamed requests.
	s.opts.Timeouts = Timeouts{FirstByte: time.Millisecond, Request: 200 * time.Millisecond}
	eventuallyHealthy(t, s, 2)
	router := httptest.NewServer(s.Handler())
	defer router.Close()

	for i := 0; i < 2; i++ {
		resp, err := http.Post(router.URL+"/v1/completions", "application/json", strings.NewReader(`{"max_tokens":2}`))
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != 200 || resp.Header.Get("X-Backend") != good.URL {
			t.Fatalf("request %d: %d from %q", i, resp.StatusCode, resp.Header.Get("X-Backend"))
		}
	}
	if got := testutil.ToFloat64(s.metrics.Timeouts.WithLabelValues("request")); got != 1 {
		t.Errorf("timeouts_total{request} = %v, want 1", got)
	}
	if got := testutil.ToFloat64(s.metrics.Timeouts.WithLabelValues("first_byte")); got != 0 {
		t.Errorf("timeouts_total{first_byte} = %v, want 0 for non-streamed requests", got)
	}
}

// TestStreamIdleTimeout: a stream that stops mid-way is aborted after the
// idle timeout, and it is not retried.
func TestStreamIdleTimeout(t *testing.T) {
	stall, stallFake := newFake(t, fakellm.Config{StallAfter: 2})
	other, otherFake := newFake(t, fakellm.Config{StallAfter: 2})
	s := newTestServer(t, stall.URL, other.URL)
	s.opts.Timeouts = Timeouts{FirstByte: time.Second, StreamIdle: 200 * time.Millisecond}
	eventuallyHealthy(t, s, 2)
	router := httptest.NewServer(s.Handler())
	defer router.Close()

	start := time.Now()
	resp, err := http.Post(router.URL+"/v1/completions", "application/json", strings.NewReader(`{"stream":true,"max_tokens":10}`))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	events := 0
	sc := bufio.NewScanner(resp.Body)
	for sc.Scan() {
		if strings.HasPrefix(sc.Text(), "data: ") {
			events++
		}
	}
	if sc.Err() == nil {
		t.Error("stalled stream ended cleanly; want a connection error")
	}
	if events != 2 {
		t.Errorf("got %d events, want the 2 sent before the stall", events)
	}
	if took := time.Since(start); took > 2*time.Second {
		t.Errorf("abort took %v", took)
	}
	if n := stallFake.Requests.Load() + otherFake.Requests.Load(); n != 1 {
		t.Errorf("backend requests = %d, want 1 (no retry after the first byte)", n)
	}
	if got := testutil.ToFloat64(s.metrics.Timeouts.WithLabelValues("stream_idle")); got != 1 {
		t.Errorf("timeouts_total{stream_idle} = %v, want 1", got)
	}
}
