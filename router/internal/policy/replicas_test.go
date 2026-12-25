package policy

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
	"time"

	"github.com/aadyantmaity/llm-serve/router/internal/backend"
)

// Several router replicas must send a key to the same home backend, or a
// session's KV cache is split between pods. Each replica has its own
// discovery, so the replicas can learn the backends in different orders.
// The ring must depend only on the set of backends.

func TestPrefixHashIgnoresCandidateOrder(t *testing.T) {
	bs := backends(t, 5)
	reversed := slices.Clone(bs)
	slices.Reverse(reversed)
	shuffled := []*backend.Backend{bs[2], bs[4], bs[0], bs[3], bs[1]}

	// One PrefixHash per router replica, each with its own ring cache.
	a, b, c := NewPrefixHash(1.25), NewPrefixHash(1.25), NewPrefixHash(1.25)
	for i := 0; i < 2000; i++ {
		key := fmt.Sprintf("session-%d", i)
		home := a.Pick(bs, key).Addr
		if got := b.Pick(reversed, key).Addr; got != home {
			t.Fatalf("key %q: %s with sorted candidates, %s with reversed", key, home, got)
		}
		if got := c.Pick(shuffled, key).Addr; got != home {
			t.Fatalf("key %q: %s with sorted candidates, %s with shuffled", key, home, got)
		}
	}
}

// TestTwoPoolsLearnInDifferentOrders runs the real Pool, as two router
// replicas would: one pool finds the backends one at a time, the other finds
// all of them at once in the reverse order. Both must give the same mapping.
func TestTwoPoolsLearnInDifferentOrders(t *testing.T) {
	var addrs []string
	for range 4 {
		s := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
		t.Cleanup(s.Close)
		addrs = append(addrs, s.URL)
	}
	hc := backend.HealthConfig{Interval: 10 * time.Millisecond, Timeout: time.Second}
	limits := backend.Limits{MaxInflight: 4, MaxQueue: 4}

	first := backend.NewPool(t.Context(), hc, limits)
	for i := range addrs {
		first.Update(addrs[:i+1]) // scale-up, one backend at a time
	}
	second := backend.NewPool(t.Context(), hc, limits)
	second.Update([]string{addrs[3], addrs[1], addrs[2], addrs[0]})

	deadline := time.Now().Add(2 * time.Second)
	for len(first.Healthy()) < 4 || len(second.Healthy()) < 4 {
		if time.Now().After(deadline) {
			t.Fatal("backends did not become healthy")
		}
		time.Sleep(5 * time.Millisecond)
	}

	pa, pb := NewPrefixHash(1.25), NewPrefixHash(1.25)
	// Warm pa's ring cache with a smaller set first, as the first router
	// did during its scale-up. The cache must not keep an old ring.
	pa.Pick(first.Healthy()[:2], "warm-up")
	for i := 0; i < 2000; i++ {
		key := fmt.Sprintf("user-%d", i)
		got1 := pa.Pick(first.Healthy(), key).Addr
		got2 := pb.Pick(second.Healthy(), key).Addr
		if got1 != got2 {
			t.Fatalf("key %q: router 1 picks %s, router 2 picks %s", key, got1, got2)
		}
	}
}
