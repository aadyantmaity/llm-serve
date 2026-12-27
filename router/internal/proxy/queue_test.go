package proxy

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aadyantmaity/llm-serve/router/internal/backend"
	"github.com/aadyantmaity/llm-serve/router/internal/metrics"
	"github.com/aadyantmaity/llm-serve/router/internal/policy"
)

// TestQueueFullReturns429 fills 2 backends x (1 slot + 1 queue entry) and
// checks that the 5th request gets 429 with Retry-After, and that queued
// requests are served once slots free up.
func TestQueueFullReturns429(t *testing.T) {
	release := make(chan struct{})
	var bes []string
	for i := 0; i < 2; i++ {
		bes = append(bes, newBackend(t, func(w http.ResponseWriter, r *http.Request) {
			<-release
		}).URL)
	}
	pool := backend.NewPool(t.Context(), testHealth, backend.Limits{MaxInflight: 1, MaxQueue: 1})
	pool.Update(bes)
	s := NewServer(Options{Pool: pool, Policy: &policy.RoundRobin{}, Metrics: metrics.New(), PrefixKeyBytes: 512, RetryAfter: 2 * time.Second})
	eventuallyHealthy(t, s, 2)
	router := httptest.NewServer(s.Handler())
	defer router.Close()

	statuses := make(chan int, 4)
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			resp, err := http.Post(router.URL+"/v1/completions", "application/json", strings.NewReader(`{}`))
			if err != nil {
				t.Error(err)
				return
			}
			io.Copy(io.Discard, resp.Body)
			resp.Body.Close()
			statuses <- resp.StatusCode
		}()
	}
	// Wait until both slots and both queue entries are taken.
	deadline := time.Now().Add(2 * time.Second)
	for {
		load := 0
		for _, b := range pool.All() {
			load += b.Load()
		}
		if load == 4 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("load = %d, want 4", load)
		}
		time.Sleep(5 * time.Millisecond)
	}

	resp, err := http.Post(router.URL+"/v1/completions", "application/json", strings.NewReader(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusTooManyRequests || resp.Header.Get("Retry-After") != "2" {
		t.Fatalf("got %d Retry-After=%q, want 429 and 2", resp.StatusCode, resp.Header.Get("Retry-After"))
	}

	close(release)
	wg.Wait()
	close(statuses)
	for st := range statuses {
		if st != http.StatusOK {
			t.Errorf("queued request got %d, want 200", st)
		}
	}
}

// TestFullBackendSpillsOver checks that a full backend does not cause a 429
// while another backend has room.
func TestFullBackendSpillsOver(t *testing.T) {
	release := make(chan struct{})
	defer close(release)
	slow := newBackend(t, func(w http.ResponseWriter, r *http.Request) { <-release })
	fast := newBackend(t, func(w http.ResponseWriter, r *http.Request) {})
	pool := backend.NewPool(t.Context(), testHealth, backend.Limits{MaxInflight: 1, MaxQueue: 0})
	pool.Update([]string{slow.URL, fast.URL})
	s := NewServer(Options{Pool: pool, Policy: &policy.RoundRobin{}, Metrics: metrics.New(), PrefixKeyBytes: 512, RetryAfter: time.Second})
	eventuallyHealthy(t, s, 2)
	router := httptest.NewServer(s.Handler())
	defer router.Close()

	// Occupy the slow backend's only slot.
	var slowB *backend.Backend
	for _, b := range pool.All() {
		if b.Addr == slow.URL {
			slowB = b
		}
	}
	slowB.Acquire(t.Context())
	defer slowB.Release()

	for i := 0; i < 4; i++ { // round-robin picks the slow one half the time
		resp, err := http.Post(router.URL+"/v1/completions", "application/json", strings.NewReader(`{}`))
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK || resp.Header.Get("X-Backend") != fast.URL {
			t.Fatalf("request %d: %d from %q, want 200 from the free backend", i, resp.StatusCode, resp.Header.Get("X-Backend"))
		}
	}
}

// pickAddr is a policy that always picks the backend with one address.
type pickAddr string

func (p pickAddr) Name() string { return "pick-addr" }
func (p pickAddr) Pick(bs []*backend.Backend, _ string) *backend.Backend {
	for _, b := range bs {
		if b.Addr == string(p) {
			return b
		}
	}
	return bs[0]
}

// TestQueuedRequestMovesToIdleBackend: the policy puts the request in the
// queue of a busy backend while another backend is idle. Rebalance moves
// it, the idle backend serves it, and the slot is freed there.
func TestQueuedRequestMovesToIdleBackend(t *testing.T) {
	release := make(chan struct{})
	defer close(release)
	busy := newBackend(t, func(w http.ResponseWriter, r *http.Request) { <-release })
	idle := newBackend(t, func(w http.ResponseWriter, r *http.Request) {})
	pool := backend.NewPool(t.Context(), testHealth, backend.Limits{MaxInflight: 1, MaxQueue: 4})
	pool.Update([]string{busy.URL, idle.URL})
	s := NewServer(Options{Pool: pool, Policy: pickAddr(busy.URL), Metrics: metrics.New(), PrefixKeyBytes: 512, RetryAfter: time.Second})
	eventuallyHealthy(t, s, 2)
	router := httptest.NewServer(s.Handler())
	defer router.Close()

	var busyB, idleB *backend.Backend
	for _, b := range pool.All() {
		if b.Addr == busy.URL {
			busyB = b
		} else {
			idleB = b
		}
	}
	busyB.Acquire(t.Context()) // the running request on busy
	defer busyB.Release()

	got := make(chan *http.Response, 1)
	go func() {
		resp, err := http.Post(router.URL+"/v1/completions", "application/json", strings.NewReader(`{}`))
		if err != nil {
			t.Error(err)
			close(got)
			return
		}
		got <- resp
	}()
	deadline := time.Now().Add(2 * time.Second)
	for busyB.Queued() != 1 {
		if time.Now().After(deadline) {
			t.Fatal("the request did not queue on the busy backend")
		}
		time.Sleep(5 * time.Millisecond)
	}

	if n := pool.Rebalance(); n != 1 {
		t.Fatalf("Rebalance moved %d, want 1", n)
	}
	resp := <-got
	if resp == nil {
		return
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || resp.Header.Get("X-Backend") != idle.URL {
		t.Fatalf("got %d from %q, want 200 from the idle backend", resp.StatusCode, resp.Header.Get("X-Backend"))
	}
	if idleB.Inflight() != 0 || busyB.Inflight() != 1 {
		t.Fatalf("inflight idle %d busy %d, want 0 and 1", idleB.Inflight(), busyB.Inflight())
	}
}
