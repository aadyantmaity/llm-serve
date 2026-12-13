package proxy

import (
	"bufio"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/prometheus/client_golang/prometheus/testutil"
)

// failingBackend answers every completion with status and counts calls.
func failingBackend(t *testing.T, status int, calls *atomic.Int32) *httptest.Server {
	return newBackend(t, func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.WriteHeader(status)
	})
}

func TestRetryOn503GoesToAnotherBackend(t *testing.T) {
	var badCalls, goodCalls atomic.Int32
	bad := failingBackend(t, http.StatusServiceUnavailable, &badCalls)
	good := newBackend(t, func(w http.ResponseWriter, r *http.Request) {
		goodCalls.Add(1)
		body, _ := io.ReadAll(r.Body)
		w.Write(body) // echo, to prove the body is resent intact
	})
	s := newTestServer(t, bad.URL, good.URL)
	eventuallyHealthy(t, s, 2)
	router := httptest.NewServer(s.Handler())
	defer router.Close()

	for i := 0; i < 4; i++ {
		resp, err := http.Post(router.URL+"/v1/completions", "application/json", strings.NewReader(`{"prompt":"hi"}`))
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != 200 || string(body) != `{"prompt":"hi"}` {
			t.Fatalf("got %d %q", resp.StatusCode, body)
		}
	}
	if badCalls.Load() == 0 {
		t.Fatal("test did not exercise the failing backend")
	}
	if got := testutil.ToFloat64(s.metrics.Retries.WithLabelValues("status_503")); got != float64(badCalls.Load()) {
		t.Errorf("retries_total{status_503} = %v, want %d", got, badCalls.Load())
	}
}

func TestRetryOnConnectionRefused(t *testing.T) {
	dead := newBackend(t, func(w http.ResponseWriter, r *http.Request) {})
	good := newBackend(t, func(w http.ResponseWriter, r *http.Request) {})
	s := newTestServer(t, dead.URL, good.URL)
	eventuallyHealthy(t, s, 2)
	dead.CloseClientConnections()
	dead.Close()
	router := httptest.NewServer(s.Handler())
	defer router.Close()

	for i := 0; i < 4; i++ {
		resp, err := http.Post(router.URL+"/v1/completions", "application/json", strings.NewReader(`{}`))
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != 200 || resp.Header.Get("X-Backend") != good.URL {
			t.Fatalf("request %d: %d from %q", i, resp.StatusCode, resp.Header.Get("X-Backend"))
		}
	}
}

func TestNoRetryWhenNotRetryable(t *testing.T) {
	var calls atomic.Int32
	be := failingBackend(t, http.StatusBadRequest, &calls)
	other := failingBackend(t, http.StatusBadRequest, &calls)
	s := newTestServer(t, be.URL, other.URL)
	eventuallyHealthy(t, s, 2)
	router := httptest.NewServer(s.Handler())
	defer router.Close()

	resp, err := http.Post(router.URL+"/v1/completions", "application/json", strings.NewReader(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 400 || calls.Load() != 1 {
		t.Errorf("got %d after %d calls, want the 400 passed through after 1 call", resp.StatusCode, calls.Load())
	}
}

func TestAllBackendsFail(t *testing.T) {
	var calls atomic.Int32
	a := failingBackend(t, http.StatusBadGateway, &calls)
	b := failingBackend(t, http.StatusBadGateway, &calls)
	s := newTestServer(t, a.URL, b.URL)
	eventuallyHealthy(t, s, 2)
	router := httptest.NewServer(s.Handler())
	defer router.Close()

	resp, err := http.Post(router.URL+"/v1/completions", "application/json", strings.NewReader(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	// MaxRetries is 2, but there are only 2 backends: each is tried once.
	if resp.StatusCode != http.StatusBadGateway || calls.Load() != 2 {
		t.Errorf("got %d after %d calls, want 502 after 2", resp.StatusCode, calls.Load())
	}
}

// TestNoRetryAfterStreamStarted: the backend sends one event and then dies.
// The client must get the first event and then a connection error (not a
// clean end), and no other backend may be called (that would splice a
// second answer onto the first).
func TestNoRetryAfterStreamStarted(t *testing.T) {
	var calls atomic.Int32
	crash := func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, "data: {\"i\":0}\n\n")
		w.(http.Flusher).Flush()
		panic(http.ErrAbortHandler) // drop the connection mid-stream
	}
	a, b := newBackend(t, crash), newBackend(t, crash)
	s := newTestServer(t, a.URL, b.URL)
	eventuallyHealthy(t, s, 2)
	router := httptest.NewServer(s.Handler())
	defer router.Close()

	resp, err := http.Post(router.URL+"/v1/completions", "application/json", strings.NewReader(`{"stream":true}`))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(bufio.NewReader(resp.Body))
	if resp.StatusCode != 200 || string(body) != "data: {\"i\":0}\n\n" {
		t.Errorf("got %d %q, want 200 and exactly the first event", resp.StatusCode, body)
	}
	if err == nil {
		t.Error("truncated stream ended cleanly; want a read error")
	}
	if calls.Load() != 1 {
		t.Errorf("backend calls = %d, want 1 (no retry after streaming began)", calls.Load())
	}
}
