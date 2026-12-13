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
