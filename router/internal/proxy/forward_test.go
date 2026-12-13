package proxy

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/aadyantmaity/llm-serve/router/internal/policy"
)

// sseBackend streams n SSE events, waiting for a value on step before
// each one, so a test can prove the router delivers event i before the
// backend has produced event i+1.
func sseBackend(t *testing.T, n int, step <-chan struct{}, cancelled chan<- struct{}) *httptest.Server {
	t.Helper()
	return newBackend(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		w.(http.Flusher).Flush()
		for i := 0; i < n; i++ {
			select {
			case <-step:
			case <-r.Context().Done():
				if cancelled != nil {
					close(cancelled)
				}
				return
			}
			fmt.Fprintf(w, "data: {\"i\":%d}\n\n", i)
			w.(http.Flusher).Flush()
		}
		io.WriteString(w, "data: [DONE]\n\n")
	})
}

func TestForwardNonStreaming(t *testing.T) {
	var gotPath, gotBody, gotHeader string
	be := newBackend(t, func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		b, _ := io.ReadAll(r.Body)
		gotBody = string(b)
		gotHeader = r.Header.Get("Authorization")
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusTeapot)
		io.WriteString(w, `{"ok":true}`)
	})

	router := httptest.NewServer(newTestServer(t, be.URL).Handler())
	defer router.Close()

	req, _ := http.NewRequest("POST", router.URL+"/v1/chat/completions", strings.NewReader(`{"x":1}`))
	req.Header.Set("Authorization", "Bearer k")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)

	if resp.StatusCode != http.StatusTeapot || string(body) != `{"ok":true}` {
		t.Errorf("got %d %q", resp.StatusCode, body)
	}
	if gotPath != "/v1/chat/completions" || gotBody != `{"x":1}` || gotHeader != "Bearer k" {
		t.Errorf("backend saw path=%q body=%q auth=%q", gotPath, gotBody, gotHeader)
	}
	if resp.Header.Get("X-Backend") != be.URL {
		t.Errorf("X-Backend = %q", resp.Header.Get("X-Backend"))
	}
}

func TestForwardStreamsEachChunkWithoutBuffering(t *testing.T) {
	step := make(chan struct{})
	be := sseBackend(t, 3, step, nil)
	router := httptest.NewServer(newTestServer(t, be.URL).Handler())
	defer router.Close()

	resp, err := http.Post(router.URL+"/v1/completions", "application/json", strings.NewReader(`{"stream":true}`))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	lines := bufio.NewReader(resp.Body)

	for i := 0; i < 3; i++ {
		step <- struct{}{} // let the backend produce exactly one event
		got := readEvent(t, lines)
		if want := fmt.Sprintf(`data: {"i":%d}`, i); got != want {
			t.Fatalf("event %d = %q, want %q", i, got, want)
		}
	}
	if got := readEvent(t, lines); got != "data: [DONE]" {
		t.Fatalf("last event = %q", got)
	}
}

func TestClientCancelReachesBackend(t *testing.T) {
	step := make(chan struct{})
	cancelled := make(chan struct{})
	be := sseBackend(t, 100, step, cancelled)
	router := httptest.NewServer(newTestServer(t, be.URL).Handler())
	defer router.Close()

	ctx, cancel := context.WithCancel(context.Background())
	req, _ := http.NewRequestWithContext(ctx, "POST", router.URL+"/v1/completions", strings.NewReader(`{"stream":true}`))
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	step <- struct{}{}
	readEvent(t, bufio.NewReader(resp.Body))
	cancel() // client hangs up mid-stream

	select {
	case <-cancelled:
	case <-time.After(5 * time.Second):
		t.Fatal("backend never saw the client's cancellation")
	}
}

// TestBackendDownIsEjected: the only backend dies. The connection error
// ejects it, the retry finds no healthy backend and holds the request as a
// cold start, and after the (short) cold-start timeout the client gets 503.
func TestBackendDownIsEjected(t *testing.T) {
	be := newBackend(t, func(w http.ResponseWriter, r *http.Request) {})
	s := newTestServer(t, be.URL)
	s.opts.ColdStartTimeout = 50 * time.Millisecond
	router := httptest.NewServer(s.Handler())
	defer router.Close()

	b := s.pool.Healthy()[0]
	be.CloseClientConnections()
	be.Close() // nothing listens on this port now

	resp, err := http.Post(router.URL+"/v1/completions", "application/json", strings.NewReader(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusServiceUnavailable {
		t.Errorf("status = %d, want 503", resp.StatusCode)
	}
	if s.pool.IsHealthy(b) {
		t.Error("backend should be ejected after a connection error")
	}
}

// readEvent reads one SSE event (a "data: ..." line plus the blank line).
func readEvent(t *testing.T, r *bufio.Reader) string {
	t.Helper()
	line, err := r.ReadString('\n')
	if err != nil {
		t.Fatalf("read event: %v", err)
	}
	if blank, err := r.ReadString('\n'); err != nil || blank != "\n" {
		t.Fatalf("want blank line after event, got %q, %v", blank, err)
	}
	return strings.TrimSuffix(line, "\n")
}

func TestPrefixHashRoutesSessionToSameBackend(t *testing.T) {
	var bes []string
	for i := 0; i < 3; i++ {
		bes = append(bes, newBackend(t, func(w http.ResponseWriter, r *http.Request) {}).URL)
	}
	s := newTestServer(t, bes...)
	s.policy = policy.NewPrefixHash(1.25)
	eventuallyHealthy(t, s, 3)
	router := httptest.NewServer(s.Handler())
	defer router.Close()

	served := map[string]int{}
	for i := 0; i < 5; i++ {
		req, _ := http.NewRequest("POST", router.URL+"/v1/completions", strings.NewReader(`{}`))
		req.Header.Set("X-Session-ID", "abc")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		served[resp.Header.Get("X-Backend")]++
	}
	if len(served) != 1 {
		t.Errorf("one session was served by %d backends: %v", len(served), served)
	}
}
