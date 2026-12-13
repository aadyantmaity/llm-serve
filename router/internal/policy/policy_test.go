package policy

import (
	"context"
	"fmt"
	"math"
	"testing"

	"github.com/aadyantmaity/llm-serve/router/internal/backend"
)

func backends(t *testing.T, n int) []*backend.Backend {
	t.Helper()
	var out []*backend.Backend
	for i := 0; i < n; i++ {
		b, err := backend.New(fmt.Sprintf("http://10.0.0.%d:8080", i+1), backend.Limits{MaxInflight: 1000})
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, b)
	}
	return out
}

func setLoad(b *backend.Backend, n int) {
	for b.Load() < n {
		b.Acquire(context.Background())
	}
	for b.Load() > n {
		b.Release()
	}
}

func TestRoundRobin(t *testing.T) {
	bs := backends(t, 3)
	p := &RoundRobin{}
	for i := 0; i < 9; i++ {
		if got := p.Pick(bs, ""); got != bs[i%3] {
			t.Fatalf("pick %d = %s, want %s", i, got.Addr, bs[i%3].Addr)
		}
	}
}

func TestLeastOutstanding(t *testing.T) {
	bs := backends(t, 3)
	p := &LeastOutstanding{}
	setLoad(bs[0], 3)
	setLoad(bs[1], 1)
	setLoad(bs[2], 2)
	for i := 0; i < 5; i++ {
		if got := p.Pick(bs, ""); got != bs[1] {
			t.Fatalf("picked %s, want the least loaded", got.Addr)
		}
	}

	// Ties rotate instead of always hitting the first backend.
	for _, b := range bs {
		setLoad(b, 0)
	}
	seen := map[*backend.Backend]bool{}
	for i := 0; i < 3; i++ {
		seen[p.Pick(bs, "")] = true
	}
	if len(seen) != 3 {
		t.Errorf("ties went to %d backends, want 3", len(seen))
	}
}

func TestPrefixHashDistribution(t *testing.T) {
	bs := backends(t, 5)
	p := NewPrefixHash(1.25)
	counts := map[string]int{}
	const keys = 20000
	for i := 0; i < keys; i++ {
		// Zero load everywhere, so this measures the ring alone.
		counts[p.Pick(bs, fmt.Sprintf("session-%d", i)).Addr]++
	}
	want := keys / len(bs)
	for addr, n := range counts {
		if dev := math.Abs(float64(n-want)) / float64(want); dev > 0.30 {
			t.Errorf("%s got %d keys, %.0f%% off the mean %d", addr, n, dev*100, want)
		}
	}
	if len(counts) != len(bs) {
		t.Errorf("only %d of %d backends got keys", len(counts), len(bs))
	}
}

func TestPrefixHashIsSticky(t *testing.T) {
	bs := backends(t, 4)
	p := NewPrefixHash(1.25)
	for i := 0; i < 100; i++ {
		key := fmt.Sprintf("conversation-%d", i)
		home := p.Pick(bs, key)
		for j := 0; j < 5; j++ {
			if got := p.Pick(bs, key); got != home {
				t.Fatalf("key %q moved from %s to %s", key, home.Addr, got.Addr)
			}
		}
	}
	// A different PrefixHash (another router replica) agrees on the home.
	other := NewPrefixHash(1.25)
	if p.Pick(bs, "x") != other.Pick(bs, "x") {
		t.Error("two router replicas disagree on a key's home")
	}
}

func TestPrefixHashBoundedLoad(t *testing.T) {
	bs := backends(t, 4)
	c := 1.25
	p := NewPrefixHash(c)

	// Every request has the same key (one hot session, or a system prompt
	// shared by all users). Requests are never finished, so load only grows.
	home := p.Pick(bs, "hot")
	total := 0
	for i := 0; i < 200; i++ {
		b := p.Pick(bs, "hot")
		b.Acquire(context.Background())
		total++
		limit := int(math.Ceil(c * float64(total) / float64(len(bs))))
		for _, x := range bs {
			if x.Load() > limit {
				t.Fatalf("after %d requests %s has load %d > bound %d", total, x.Addr, x.Load(), limit)
			}
		}
	}
	// The home backend still got its fair (bounded) share, not nothing.
	if home.Load() < 200/len(bs) {
		t.Errorf("home load = %d, want at least %d", home.Load(), 200/len(bs))
	}
}

func TestPrefixHashSkipsOverloadedHome(t *testing.T) {
	bs := backends(t, 3)
	p := NewPrefixHash(1.25)
	home := p.Pick(bs, "k")
	setLoad(home, 10) // others are idle: capacity = ceil(1.25*11/3) = 5
	if got := p.Pick(bs, "k"); got == home {
		t.Fatal("overloaded home backend was chosen")
	}
	// The spill-over target is stable too: the next backend on the ring.
	second := p.Pick(bs, "k")
	if p.Pick(bs, "k") != second {
		t.Error("spill-over target changed between picks")
	}
	setLoad(home, 0)
	if p.Pick(bs, "k") != home {
		t.Error("key did not return home after its load dropped")
	}
}

// keyOwners maps each key to its home backend address at zero load.
func keyOwners(p *PrefixHash, bs []*backend.Backend, keys int) map[string]string {
	out := make(map[string]string, keys)
	for i := 0; i < keys; i++ {
		k := fmt.Sprintf("user-%d", i)
		out[k] = p.Pick(bs, k).Addr
	}
	return out
}

func TestPrefixHashMinimalRemapping(t *testing.T) {
	const keys = 10000
	all := backends(t, 6)
	p := NewPrefixHash(1.25)
	before := keyOwners(p, all[:5], keys)

	// Scale up 5 -> 6: only keys that now belong to the new backend move.
	after := keyOwners(p, all, keys)
	moved := 0
	for k, owner := range after {
		if owner != before[k] {
			moved++
			if owner != all[5].Addr {
				t.Fatalf("key %s moved between two old backends (%s -> %s)", k, before[k], owner)
			}
		}
	}
	// The ideal is 1/6 of the keys; allow for ring imbalance.
	if frac := float64(moved) / keys; frac < 0.10 || frac > 0.25 {
		t.Errorf("adding 1 of 6 backends moved %.1f%% of keys, want about 16.7%%", frac*100)
	}

	// Scale down 6 -> 5 by removing backend 2: only its keys move.
	without := append(append([]*backend.Backend{}, all[:2]...), all[3:]...)
	afterRemove := keyOwners(p, without, keys)
	for k, owner := range afterRemove {
		if after[k] != all[2].Addr && owner != after[k] {
			t.Fatalf("key %s moved although its backend %s stayed", k, after[k])
		}
	}
}

func TestPrefixHashEmptyKeyFallsBack(t *testing.T) {
	bs := backends(t, 3)
	p := NewPrefixHash(1.25)
	seen := map[*backend.Backend]bool{}
	for i := 0; i < 3; i++ {
		seen[p.Pick(bs, "")] = true
	}
	if len(seen) != 3 {
		t.Errorf("keyless requests went to %d backends, want spread over 3", len(seen))
	}
}

func TestNew(t *testing.T) {
	for _, name := range []string{"round-robin", "least-outstanding", "prefix-hash"} {
		p, err := New(name, 1.25)
		if err != nil || p.Name() != name {
			t.Errorf("New(%q) = %v, %v", name, p, err)
		}
	}
	if _, err := New("random", 1.25); err == nil {
		t.Error("want error for unknown policy")
	}
}
