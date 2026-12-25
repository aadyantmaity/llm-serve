package policy

import (
	"crypto/sha256"
	"encoding/binary"
	"math"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/aadyantmaity/llm-serve/router/internal/backend"
	"github.com/aadyantmaity/llm-serve/router/internal/config"
)

// VirtualNodes is the number of points each backend has on the hash ring.
//
// With one point per backend, the arcs between points have very unequal
// lengths, so one backend could own half of the key space. With v points
// per backend the share of each backend has a standard deviation of about
// 1/sqrt(v) of the mean: 100 points gives roughly +/-10%, which the
// bounded-load rule then evens out. Building the ring costs
// O(n*v*log(n*v)), which is microseconds for tens of backends, and it is
// rebuilt only when the backend set changes.
const VirtualNodes = 100

// PrefixHash is consistent hashing with bounded loads (Mirrokni, Thorup and
// Zadimoghaddam, "Consistent Hashing with Bounded Loads", Google, 2016).
//
// Goal: cache locality. llama-server keeps the KV cache of the last
// prompt in each slot and reuses the longest common prefix for the next
// request ("prompt caching"). If all turns of one chat, or all requests
// with the same long system prompt, land on the same pod, the shared
// prefix is not computed again, which saves most of the prompt-processing
// time (time to first token).
//
// How it works:
//   - Each backend owns VirtualNodes points on a ring of 64-bit hashes.
//   - A request's key (session id, or a prefix of its prompt) is hashed to
//     a point; the first backend clockwise from it is the key's "home".
//   - Bounded load: a backend may take the request only if its load is
//     below ceil(c * (total load + 1) / n). If the home backend is full, the
//     walk continues clockwise to the next backend on the ring. So a hot
//     key (one very busy session or a system prompt shared by everyone)
//     spills over to a few neighbours instead of overloading one pod, and
//     the spill-over target is itself stable.
//   - Adding or removing a backend only moves the keys on the arcs next to
//     its points: about 1/n of the keys, not almost all of them as with
//     hash(key) % n. Warm caches on the other pods stay useful.
type PrefixHash struct {
	// LoadFactor is c: 1.25 allows 25% above the average load. Smaller
	// values balance better but move more requests off their home (fewer
	// cache hits); c = 1 is plain least-loaded, c = infinity is plain
	// consistent hashing.
	LoadFactor float64

	fallback LeastOutstanding // for requests without a key

	mu      sync.Mutex
	ringKey string // the backend set the cached ring was built for
	ringPts []point
}

type point struct {
	hash uint64
	addr string
}

// NewPrefixHash returns a PrefixHash with load factor c.
func NewPrefixHash(c float64) *PrefixHash {
	return &PrefixHash{LoadFactor: c}
}

func (*PrefixHash) Name() string { return config.PolicyPrefixHash }

func (p *PrefixHash) Pick(candidates []*backend.Backend, key string) *backend.Backend {
	if key == "" {
		// Nothing to be sticky on: hashing "" would send every such
		// request to the same home.
		return p.fallback.Pick(candidates, key)
	}

	byAddr := make(map[string]*backend.Backend, len(candidates))
	total := 0
	for _, b := range candidates {
		byAddr[b.Addr] = b
		total += b.Load()
	}
	// The +1 counts the request being placed, as in the paper: with total
	// load m after placement, every backend may hold ceil(c*m/n). Since the
	// sum of all capacities is at least m, some backend always has room.
	capacity := int(math.Ceil(p.LoadFactor * float64(total+1) / float64(len(candidates))))

	pts := p.ring(candidates)
	h := hashString(key)
	start, _ := slices.BinarySearchFunc(pts, h, func(pt point, h uint64) int {
		switch {
		case pt.hash < h:
			return -1
		case pt.hash > h:
			return 1
		}
		return 0
	})
	for i := range pts {
		b := byAddr[pts[(start+i)%len(pts)].addr]
		if b.Load() < capacity {
			return b
		}
	}
	// Loads change while we read them (other requests run concurrently),
	// so in rare races every backend can look full. Fall back to the least
	// loaded one rather than fail.
	return p.fallback.Pick(candidates, key)
}

// ring returns the sorted ring points for the candidate set, rebuilding
// the cached ring only when the set changed. Points hold addresses rather
// than *Backend so a cached ring stays valid when a backend object is
// replaced by a new one with the same address.
//
// The ring depends only on the SET of addresses, never on their order:
// the addresses are sorted, and the points are sorted by (hash, addr).
// So every router replica builds the same ring, whatever order its
// discovery found the backends in, and sends a key to the same home.
func (p *PrefixHash) ring(candidates []*backend.Backend) []point {
	addrs := make([]string, len(candidates))
	for i, b := range candidates {
		addrs[i] = b.Addr
	}
	slices.Sort(addrs)
	key := strings.Join(addrs, ",")

	p.mu.Lock()
	defer p.mu.Unlock()
	if key == p.ringKey && p.ringPts != nil {
		return p.ringPts
	}
	pts := make([]point, 0, len(addrs)*VirtualNodes)
	for _, a := range addrs {
		for v := 0; v < VirtualNodes; v++ {
			pts = append(pts, point{hash: hashString(a + "#" + strconv.Itoa(v)), addr: a})
		}
	}
	slices.SortFunc(pts, func(x, y point) int {
		switch {
		case x.hash < y.hash:
			return -1
		case x.hash > y.hash:
			return 1
		}
		return strings.Compare(x.addr, y.addr)
	})
	p.ringKey, p.ringPts = key, pts
	return pts
}

// hashString maps s to a point on the ring.
//
// It must give the same result in every router replica and after every
// restart, or two replicas would send the same session to different pods.
// That rules out hash/maphash, which is seeded randomly per process.
// SHA-256 is deterministic and spreads similar inputs ("pod#1", "pod#2")
// evenly. It is slower than FNV, but hashing 512 bytes takes about a
// microsecond, which is nothing next to model inference.
func hashString(s string) uint64 {
	sum := sha256.Sum256([]byte(s))
	return binary.BigEndian.Uint64(sum[:8])
}
