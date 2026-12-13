// Package integration runs the real router handler against several fake
// llama-servers over real HTTP connections.
package integration

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/aadyantmaity/llm-serve/router/internal/backend"
	"github.com/aadyantmaity/llm-serve/router/internal/fakellm"
	"github.com/aadyantmaity/llm-serve/router/internal/metrics"
	"github.com/aadyantmaity/llm-serve/router/internal/policy"
	"github.com/aadyantmaity/llm-serve/router/internal/proxy"
)

func TestMain(m *testing.M) {
	// Router logs are useful in production but noise here.
	slog.SetDefault(slog.New(slog.NewTextHandler(io.Discard, nil)))
	os.Exit(m.Run())
}

type harness struct {
	t       *testing.T
	pool    *backend.Pool
	server  *proxy.Server
	metrics *metrics.Metrics
	url     string
}

func newHarness(t *testing.T, pol policy.Policy, limits backend.Limits, coldStart time.Duration, addrs ...string) *harness {
	t.Helper()
	pool := backend.NewPool(t.Context(), backend.HealthConfig{Interval: 50 * time.Millisecond, Timeout: 200 * time.Millisecond}, limits)
	pool.Update(addrs)
	m := metrics.New()
	s := proxy.NewServer(proxy.Options{
		Pool: pool, Policy: pol, Metrics: m,
		PrefixKeyBytes: 512, RetryAfter: time.Second, MaxRetries: 2, ColdStartTimeout: coldStart,
	})
	srv := httptest.NewServer(s.Handler())
	t.Cleanup(srv.Close)
	return &harness{t: t, pool: pool, server: s, metrics: m, url: srv.URL}
}

func (h *harness) waitHealthy(n int) {
	h.t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for len(h.pool.Healthy()) != n {
		if time.Now().After(deadline) {
			h.t.Fatalf("healthy backends = %d, want %d", len(h.pool.Healthy()), n)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// result of one streamed request.
type result struct {
	status   int
	backend  string
	tokens   int
	done     bool  // saw "data: [DONE]"
	err      error // transport or read error
	retryAft string
}

func (h *harness) stream(ctx context.Context, maxTokens int) result {
	body := fmt.Sprintf(`{"stream":true,"max_tokens":%d,"messages":[{"role":"user","content":"hello"}]}`, maxTokens)
	req, _ := http.NewRequestWithContext(ctx, "POST", h.url+"/v1/chat/completions", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return result{err: err}
	}
	defer resp.Body.Close()
	r := result{status: resp.StatusCode, backend: resp.Header.Get("X-Backend"), retryAft: resp.Header.Get("Retry-After")}
	sc := bufio.NewScanner(resp.Body)
	for sc.Scan() {
		line := sc.Text()
		switch {
		case line == "data: [DONE]":
			r.done = true
		case strings.Contains(line, `"content"`):
			r.tokens++
		}
	}
	r.err = sc.Err()
	return r
}

func startFakes(t *testing.T, n int, cfg fakellm.Config) ([]*httptest.Server, []*fakellm.Server) {
	t.Helper()
	var srvs []*httptest.Server
	var fakes []*fakellm.Server
	for i := 0; i < n; i++ {
		c := cfg
		c.Name = fmt.Sprintf("fake%d", i)
		f := fakellm.New(c)
		s := httptest.NewServer(f)
		t.Cleanup(s.Close)
		srvs = append(srvs, s)
		fakes = append(fakes, f)
	}
	return srvs, fakes
}

func urls(srvs []*httptest.Server) []string {
	var out []string
	for _, s := range srvs {
		out = append(out, s.URL)
	}
	return out
}

func getLoad(t *testing.T, url string) proxy.Load {
	t.Helper()
	resp, err := http.Get(url + "/internal/load")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var l proxy.Load
	if err := json.NewDecoder(resp.Body).Decode(&l); err != nil {
		t.Fatal(err)
	}
	return l
}

// TestConcurrentStreaming sends many concurrent streams through the router
// and checks that every one completes intact and the load is spread.
func TestConcurrentStreaming(t *testing.T) {
	srvs, _ := startFakes(t, 3, fakellm.Config{TTFT: 20 * time.Millisecond, TokensPerSec: 500})
	h := newHarness(t, &policy.LeastOutstanding{}, backend.Limits{MaxInflight: 4, MaxQueue: 16}, time.Second, urls(srvs)...)
	h.waitHealthy(3)

	const n = 36
	results := make([]result, n)
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			results[i] = h.stream(context.Background(), 10)
		}()
	}
	wg.Wait()

	perBackend := map[string]int{}
	for i, r := range results {
		if r.err != nil || r.status != 200 || !r.done || r.tokens != 10 {
			t.Fatalf("request %d: %+v", i, r)
		}
		perBackend[r.backend]++
	}
	if len(perBackend) != 3 {
		t.Errorf("requests went to %d backends, want 3: %v", len(perBackend), perBackend)
	}
	if l := getLoad(t, h.url); l.Inflight != 0 || l.Queued != 0 {
		t.Errorf("load after all requests finished = %+v", l)
	}
}

// TestBackendKilledMidRun kills one of three backends while streams are
// running on it. Streams already started on it fail (and are not
// retried); requests after the kill are retried onto healthy backends and
// succeed; the dead backend leaves the routing set.
func TestBackendKilledMidRun(t *testing.T) {
	srvs, fakes := startFakes(t, 3, fakellm.Config{TTFT: 10 * time.Millisecond, TokensPerSec: 20})
	// Long health interval, so that it is passive ejection (a request's
	// connection error) that notices the dead backend, not a probe.
	pool := backend.NewPool(t.Context(), backend.HealthConfig{Interval: time.Hour, Timeout: time.Second}, backend.Limits{MaxInflight: 4, MaxQueue: 16})
	pool.Update(urls(srvs))
	m := metrics.New()
	s := proxy.NewServer(proxy.Options{Pool: pool, Policy: &policy.RoundRobin{}, Metrics: m, PrefixKeyBytes: 512, RetryAfter: time.Second, MaxRetries: 2, ColdStartTimeout: time.Second})
	router := httptest.NewServer(s.Handler())
	defer router.Close()
	h := &harness{t: t, pool: pool, server: s, metrics: m, url: router.URL}
	h.waitHealthy(3)

	// 6 long streams (40 tokens at 20 tok/s = 2s): 2 per backend.
	var wg sync.WaitGroup
	long := make([]result, 6)
	for i := range long {
		wg.Add(1)
		go func() {
			defer wg.Done()
			long[i] = h.stream(context.Background(), 40)
		}()
	}
	// Wait until all 6 are generating.
	deadline := time.Now().Add(2 * time.Second)
	for fakes[0].Requests.Load()+fakes[1].Requests.Load()+fakes[2].Requests.Load() < 6 {
		if time.Now().After(deadline) {
			t.Fatal("streams did not start")
		}
		time.Sleep(5 * time.Millisecond)
	}
	time.Sleep(100 * time.Millisecond) // a few tokens in

	dead := srvs[0]
	dead.CloseClientConnections() // kill in-flight connections ...
	dead.Close()                  // ... and stop listening

	// New requests after the kill: round-robin sends some to the dead
	// backend first; they must be retried and succeed.
	for i := 0; i < 9; i++ {
		r := h.stream(context.Background(), 3)
		if r.err != nil || r.status != 200 || !r.done {
			t.Fatalf("request %d after kill: %+v", i, r)
		}
		if r.backend == dead.URL {
			t.Fatalf("request %d served by the dead backend", i)
		}
	}
	wg.Wait()

	broken, ok := 0, 0
	for _, r := range long {
		switch {
		case r.backend == dead.URL:
			// Started on the dead backend: must end with an error, never
			// with a clean [DONE] and never spliced with another answer.
			if r.done || r.err == nil {
				t.Errorf("stream on killed backend ended cleanly: %+v", r)
			}
			broken++
		case r.done && r.tokens == 40:
			ok++
		default:
			t.Errorf("stream on a live backend failed: %+v", r)
		}
	}
	if broken != 2 || ok != 4 {
		t.Errorf("broken=%d ok=%d, want 2 and 4", broken, ok)
	}
	if got := testutil.ToFloat64(m.Retries.WithLabelValues("connect")); got < 1 {
		t.Errorf("retries_total{connect} = %v, want >= 1", got)
	}
	if l := getLoad(t, h.url); l.HealthyBackends != 2 || l.TotalBackends != 3 {
		t.Errorf("load = %+v, want 2 of 3 healthy", l)
	}
}

// TestOverloadReturns429 sends more concurrent requests than the fleet can
// run or queue. The excess gets 429 with Retry-After; the rest succeed.
func TestOverloadReturns429(t *testing.T) {
	srvs, _ := startFakes(t, 3, fakellm.Config{TTFT: 500 * time.Millisecond})
	// Capacity: 3 backends x (2 running + 2 queued) = 12.
	h := newHarness(t, &policy.LeastOutstanding{}, backend.Limits{MaxInflight: 2, MaxQueue: 2}, time.Second, urls(srvs)...)
	h.waitHealthy(3)

	const n = 20
	results := make([]result, n)
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			results[i] = h.stream(context.Background(), 2)
		}()
	}
	wg.Wait()

	ok, tooMany := 0, 0
	for _, r := range results {
		switch r.status {
		case 200:
			if !r.done {
				t.Errorf("accepted request did not finish: %+v", r)
			}
			ok++
		case 429:
			if r.retryAft != "1" {
				t.Errorf("429 without Retry-After: %+v", r)
			}
			tooMany++
		default:
			t.Errorf("unexpected result %+v", r)
		}
	}
	if ok != 12 || tooMany != 8 {
		t.Errorf("200s=%d 429s=%d, want 12 and 8", ok, tooMany)
	}
	if got := testutil.ToFloat64(h.metrics.Rejected.WithLabelValues("queue_full")); got != 8 {
		t.Errorf("rejected_total{queue_full} = %v, want 8", got)
	}
}

// TestScaleFromZero starts with no backends at all, as after a scale to
// zero. Requests are held and reported as waiting_for_backend; when a
// backend appears (discovery) and finishes loading (health), they are
// served.
func TestScaleFromZero(t *testing.T) {
	h := newHarness(t, policy.NewPrefixHash(1.25), backend.Limits{MaxInflight: 4, MaxQueue: 16}, 10*time.Second)

	const n = 3
	results := make(chan result, n)
	for i := 0; i < n; i++ {
		go func() { results <- h.stream(context.Background(), 3) }()
	}
	deadline := time.Now().Add(2 * time.Second)
	for {
		l := getLoad(t, h.url)
		if l.WaitingForBackend == n && l.TotalBackends == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("load = %+v, want %d waiting", l, n)
		}
		time.Sleep(10 * time.Millisecond)
	}

	// The scaler starts a pod: discovery sees it at once, but the model
	// takes 300ms to load, so it must not get traffic before that.
	srvs, fakes := startFakes(t, 1, fakellm.Config{StartupDelay: 300 * time.Millisecond})
	h.pool.Update(urls(srvs))
	time.Sleep(100 * time.Millisecond)
	if l := getLoad(t, h.url); l.WaitingForBackend != n || l.HealthyBackends != 0 || l.TotalBackends != 1 {
		t.Errorf("while loading: load = %+v", l)
	}
	if fakes[0].Requests.Load() != 0 {
		t.Error("a loading backend received traffic")
	}

	for i := 0; i < n; i++ {
		select {
		case r := <-results:
			if r.status != 200 || !r.done {
				t.Errorf("held request: %+v", r)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("held requests were not released")
		}
	}
	if l := getLoad(t, h.url); l.WaitingForBackend != 0 || l.HealthyBackends != 1 {
		t.Errorf("after: load = %+v", l)
	}
}

// TestClientCancelStopsGeneration checks end to end that a client hang-up
// stops the backend's generation (the slot is freed, not wasted).
func TestClientCancelStopsGeneration(t *testing.T) {
	srvs, fakes := startFakes(t, 1, fakellm.Config{TokensPerSec: 10})
	h := newHarness(t, &policy.RoundRobin{}, backend.Limits{MaxInflight: 1, MaxQueue: 1}, time.Second, urls(srvs)...)
	h.waitHealthy(1)

	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	h.stream(ctx, 1000) // would take 100s

	deadline := time.Now().Add(2 * time.Second)
	for fakes[0].Cancelled.Load() != 1 {
		if time.Now().After(deadline) {
			t.Fatal("backend kept generating after the client left")
		}
		time.Sleep(10 * time.Millisecond)
	}
	for getLoad(t, h.url).Inflight != 0 {
		if time.Now().After(deadline) {
			t.Fatalf("slot not freed: %+v", getLoad(t, h.url))
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// TestHungBackendUnderLoad: one of three backends accepts requests and
// never answers, but still passes /health. Under a burst of concurrent
// streams, its running requests hit the first-byte timeout and are
// retried, its queued requests are routed again when it is ejected, and
// every client gets a complete answer. No slot leaks.
func TestHungBackendUnderLoad(t *testing.T) {
	hung, hungFake := func() (*httptest.Server, *fakellm.Server) {
		f := fakellm.New(fakellm.Config{Name: "hung", Hang: true})
		s := httptest.NewServer(f)
		t.Cleanup(s.Close)
		return s, f
	}()
	good, _ := startFakes(t, 2, fakellm.Config{TTFT: 20 * time.Millisecond, TokensPerSec: 200})
	addrs := append(urls(good), hung.URL)

	pool := backend.NewPool(t.Context(), backend.HealthConfig{Interval: 50 * time.Millisecond, Timeout: 200 * time.Millisecond},
		backend.Limits{MaxInflight: 2, MaxQueue: 8})
	pool.Update(addrs)
	m := metrics.New()
	s := proxy.NewServer(proxy.Options{
		Pool: pool, Policy: &policy.LeastOutstanding{}, Metrics: m,
		PrefixKeyBytes: 512, RetryAfter: time.Second, MaxRetries: 2, ColdStartTimeout: 5 * time.Second,
		Timeouts: proxy.Timeouts{FirstByte: 300 * time.Millisecond, StreamIdle: time.Second},
	})
	router := httptest.NewServer(s.Handler())
	defer router.Close()
	h := &harness{t: t, pool: pool, server: s, metrics: m, url: router.URL}
	h.waitHealthy(3)

	const n = 24
	results := make([]result, n)
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			results[i] = h.stream(context.Background(), 5)
		}()
	}
	wg.Wait()

	for i, r := range results {
		if r.err != nil || r.status != 200 || !r.done || r.tokens != 5 || r.backend == hung.URL {
			t.Errorf("request %d: %+v", i, r)
		}
	}
	if hungFake.Requests.Load() == 0 {
		t.Fatal("the hung backend got no requests; the test did not exercise it")
	}
	if got := testutil.ToFloat64(m.Timeouts.WithLabelValues("first_byte")); got < 1 {
		t.Errorf("timeouts_total{first_byte} = %v, want >= 1", got)
	}
	if got := testutil.ToFloat64(m.Rerouted); got < 1 {
		t.Errorf("rerouted_total = %v, want >= 1 (queued requests moved off the hung backend)", got)
	}
	t.Logf("hung backend requests=%d, first_byte timeouts=%v, rerouted=%v",
		hungFake.Requests.Load(), testutil.ToFloat64(m.Timeouts.WithLabelValues("first_byte")), testutil.ToFloat64(m.Rerouted))

	deadline := time.Now().Add(2 * time.Second)
	for {
		l := getLoad(t, h.url)
		if l.Inflight == 0 && l.Queued == 0 && l.WaitingForBackend == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("slots leaked: %+v", l)
		}
		time.Sleep(10 * time.Millisecond)
	}
}
