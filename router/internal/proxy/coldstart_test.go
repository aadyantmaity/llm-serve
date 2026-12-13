package proxy

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aadyantmaity/llm-serve/router/internal/backend"
	"github.com/aadyantmaity/llm-serve/router/internal/metrics"
	"github.com/aadyantmaity/llm-serve/router/internal/policy"
)

func getLoad(t *testing.T, url string) Load {
	t.Helper()
	resp, err := http.Get(url + "/internal/load")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var l Load
	if err := json.NewDecoder(resp.Body).Decode(&l); err != nil {
		t.Fatal(err)
	}
	return l
}

func TestLoadJSONShape(t *testing.T) {
	s := newTestServer(t)
	router := httptest.NewServer(s.Handler())
	defer router.Close()
	resp, err := http.Get(router.URL + "/internal/load")
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	want := `{"queued":0,"inflight":0,"waiting_for_backend":0,"healthy_backends":0,"total_backends":0}` + "\n"
	if string(body) != want {
		t.Errorf("body = %s, want %s", body, want)
	}
}

// TestColdStartHold: with zero healthy backends the request is held and
// counted in waiting_for_backend; when a backend becomes healthy it is
// served.
func TestColdStartHold(t *testing.T) {
	var ready atomic.Bool
	be := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !ready.Load() {
			w.WriteHeader(http.StatusServiceUnavailable) // model loading
			return
		}
		io.WriteString(w, "ok")
	}))
	defer be.Close()

	s := newTestServer(t, be.URL)
	router := httptest.NewServer(s.Handler())
	defer router.Close()

	type result struct {
		status int
		body   string
	}
	done := make(chan result, 1)
	go func() {
		resp, err := http.Post(router.URL+"/v1/completions", "application/json", strings.NewReader(`{}`))
		if err != nil {
			t.Error(err)
			done <- result{}
			return
		}
		b, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		done <- result{resp.StatusCode, string(b)}
	}()

	deadline := time.Now().Add(time.Second)
	for getLoad(t, router.URL).WaitingForBackend != 1 {
		if time.Now().After(deadline) {
			t.Fatalf("load = %+v, want waiting_for_backend 1", getLoad(t, router.URL))
		}
		time.Sleep(5 * time.Millisecond)
	}
	if l := getLoad(t, router.URL); l.HealthyBackends != 0 || l.TotalBackends != 1 {
		t.Fatalf("load = %+v", l)
	}

	ready.Store(true) // the model finished loading
	select {
	case r := <-done:
		if r.status != 200 || r.body != "ok" {
			t.Fatalf("held request got %d %q", r.status, r.body)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("held request was not released")
	}
	if l := getLoad(t, router.URL); l.WaitingForBackend != 0 || l.HealthyBackends != 1 {
		t.Errorf("load after = %+v", l)
	}
}

func TestColdStartTimeout(t *testing.T) {
	pool := backend.NewPool(t.Context(), testHealth, backend.Limits{MaxInflight: 1, MaxQueue: 1})
	s := NewServer(Options{
		Pool: pool, Policy: &policy.LeastOutstanding{}, Metrics: metrics.New(),
		PrefixKeyBytes: 512, ColdStartTimeout: 100 * time.Millisecond,
	})
	router := httptest.NewServer(s.Handler())
	defer router.Close()

	start := time.Now()
	resp, err := http.Post(router.URL+"/v1/completions", "application/json", strings.NewReader(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusServiceUnavailable {
		t.Errorf("status = %d, want 503", resp.StatusCode)
	}
	if waited := time.Since(start); waited < 100*time.Millisecond {
		t.Errorf("returned after %v, before the cold-start timeout", waited)
	}
	if l := s.CurrentLoad(); l.WaitingForBackend != 0 {
		t.Errorf("waiting_for_backend = %d after timeout", l.WaitingForBackend)
	}
}

func TestLoadCountsInflightAndQueued(t *testing.T) {
	release := make(chan struct{})
	be := newBackend(t, func(w http.ResponseWriter, r *http.Request) { <-release })
	pool := backend.NewPool(t.Context(), testHealth, backend.Limits{MaxInflight: 2, MaxQueue: 5})
	pool.Update([]string{be.URL})
	s := NewServer(Options{Pool: pool, Policy: &policy.LeastOutstanding{}, Metrics: metrics.New(), PrefixKeyBytes: 512, ColdStartTimeout: time.Second})
	eventuallyHealthy(t, s, 1)
	router := httptest.NewServer(s.Handler())
	defer router.Close()

	done := make(chan struct{})
	for i := 0; i < 5; i++ {
		go func() {
			resp, err := http.Post(router.URL+"/v1/completions", "application/json", strings.NewReader(`{}`))
			if err == nil {
				resp.Body.Close()
			}
			done <- struct{}{}
		}()
	}
	deadline := time.Now().Add(2 * time.Second)
	for {
		l := getLoad(t, router.URL)
		if l.Inflight == 2 && l.Queued == 3 && l.HealthyBackends == 1 && l.TotalBackends == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("load = %+v, want inflight 2, queued 3", l)
		}
		time.Sleep(5 * time.Millisecond)
	}
	close(release)
	for i := 0; i < 5; i++ {
		<-done
	}
}
