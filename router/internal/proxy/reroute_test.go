package proxy

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/aadyantmaity/llm-serve/router/internal/backend"
	"github.com/aadyantmaity/llm-serve/router/internal/metrics"
	"github.com/aadyantmaity/llm-serve/router/internal/policy"
)

// preferPolicy always picks the backend with address addr if it is a
// candidate, so a test can fill the queue of one chosen backend.
type preferPolicy struct{ addr string }

func (preferPolicy) Name() string { return "prefer" }

func (p preferPolicy) Pick(cands []*backend.Backend, _ string) *backend.Backend {
	for _, b := range cands {
		if b.Addr == p.addr {
			return b
		}
	}
	return cands[0]
}

func findBackend(t *testing.T, pool *backend.Pool, addr string) *backend.Backend {
	t.Helper()
	for _, b := range pool.All() {
		if b.Addr == addr {
			return b
		}
	}
	t.Fatalf("backend %s not in pool", addr)
	return nil
}

type reply struct {
	status  int
	backend string
}

func postAsync(url string, out chan<- reply) {
	resp, err := http.Post(url+"/v1/completions", "application/json", strings.NewReader(`{}`))
	if err != nil {
		out <- reply{}
		return
	}
	io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	out <- reply{resp.StatusCode, resp.Header.Get("X-Backend")}
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for: %s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// TestQueuedRequestsMoveOffEjectedBackend: three requests wait in the queue
// of backend A. A is ejected. The three must complete on B, not fail and
// not wait for A.
func TestQueuedRequestsMoveOffEjectedBackend(t *testing.T) {
	release := make(chan struct{})
	var once sync.Once
	a := newBackend(t, func(w http.ResponseWriter, r *http.Request) { <-release })
	bSrv := newBackend(t, func(w http.ResponseWriter, r *http.Request) {})
	defer once.Do(func() { close(release) })

	pool := backend.NewPool(t.Context(), slowHealth, backend.Limits{MaxInflight: 1, MaxQueue: 4})
	pool.Update([]string{a.URL, bSrv.URL})
	s := NewServer(Options{Pool: pool, Policy: preferPolicy{a.URL}, Metrics: metrics.New(), PrefixKeyBytes: 512, ColdStartTimeout: 2 * time.Second})
	eventuallyHealthy(t, s, 2)
	router := httptest.NewServer(s.Handler())
	defer router.Close()
	backA := findBackend(t, pool, a.URL)

	replies := make(chan reply, 4)
	go postAsync(router.URL, replies) // takes A's only slot and blocks
	waitFor(t, "A busy", func() bool { return backA.Inflight() == 1 })
	for i := 0; i < 3; i++ {
		go postAsync(router.URL, replies)
	}
	waitFor(t, "3 queued on A", func() bool { return backA.Queued() == 3 })

	pool.MarkFailed(backA) // for example after a timeout on A

	for i := 0; i < 3; i++ {
		select {
		case r := <-replies:
			if r.status != 200 || r.backend != bSrv.URL {
				t.Fatalf("moved request got %d from %q, want 200 from B", r.status, r.backend)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("queued requests did not move to B")
		}
	}
	if got := testutil.ToFloat64(s.metrics.Rerouted); got != 3 {
		t.Errorf("rerouted_total = %v, want 3", got)
	}

	once.Do(func() { close(release) }) // the running request on A finishes
	if r := <-replies; r.status != 200 || r.backend != a.URL {
		t.Errorf("running request got %d from %q, want 200 from A", r.status, r.backend)
	}
	waitFor(t, "no slot leaked", func() bool {
		l := s.CurrentLoad()
		return l.Inflight == 0 && l.Queued == 0
	})
}

// TestQueuedRequestsGoToColdStartHold: the only backend is ejected while
// requests wait in its queue. They move to the cold-start hold and are
// served when a new backend appears.
func TestQueuedRequestsGoToColdStartHold(t *testing.T) {
	release := make(chan struct{})
	var once sync.Once
	a := newBackend(t, func(w http.ResponseWriter, r *http.Request) { <-release })
	defer once.Do(func() { close(release) })

	pool := backend.NewPool(t.Context(), slowHealth, backend.Limits{MaxInflight: 1, MaxQueue: 4})
	pool.Update([]string{a.URL})
	s := NewServer(Options{Pool: pool, Policy: &policy.LeastOutstanding{}, Metrics: metrics.New(), PrefixKeyBytes: 512, ColdStartTimeout: 5 * time.Second})
	eventuallyHealthy(t, s, 1)
	router := httptest.NewServer(s.Handler())
	defer router.Close()
	backA := findBackend(t, pool, a.URL)

	replies := make(chan reply, 3)
	go postAsync(router.URL, replies)
	waitFor(t, "A busy", func() bool { return backA.Inflight() == 1 })
	go postAsync(router.URL, replies)
	go postAsync(router.URL, replies)
	waitFor(t, "2 queued", func() bool { return backA.Queued() == 2 })

	pool.MarkFailed(backA)
	waitFor(t, "2 held", func() bool { return s.CurrentLoad().WaitingForBackend == 2 })

	// The scaler starts a new pod; discovery finds it.
	bSrv := newBackend(t, func(w http.ResponseWriter, r *http.Request) {})
	pool.Update([]string{a.URL, bSrv.URL})
	for i := 0; i < 2; i++ {
		select {
		case r := <-replies:
			if r.status != 200 || r.backend != bSrv.URL {
				t.Fatalf("held request got %d from %q, want 200 from B", r.status, r.backend)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("held requests were not served")
		}
	}
	once.Do(func() { close(release) })
	<-replies
	waitFor(t, "no slot leaked", func() bool {
		l := s.CurrentLoad()
		return l.Inflight == 0 && l.Queued == 0 && l.WaitingForBackend == 0
	})
}
