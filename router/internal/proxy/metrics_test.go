package proxy

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/prometheus/client_golang/prometheus/testutil"
)

func TestMetricsRecorded(t *testing.T) {
	be := newBackend(t, func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, "data: {}\n\ndata: [DONE]\n\n")
	})
	s := newTestServer(t, be.URL)
	router := httptest.NewServer(s.Handler())
	defer router.Close()

	for i := 0; i < 3; i++ {
		resp, err := http.Post(router.URL+"/v1/completions", "application/json", strings.NewReader(`{"stream":true}`))
		if err != nil {
			t.Fatal(err)
		}
		io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
	}

	if got := testutil.ToFloat64(s.metrics.Requests.WithLabelValues("200", "round-robin", be.URL)); got != 3 {
		t.Errorf("requests_total{200} = %v, want 3", got)
	}
	if got := testutil.CollectAndCount(s.metrics.TTFB); got != 1 {
		t.Errorf("TTFB series = %d, want 1", got)
	}

	// The /metrics endpoint serves the same registry.
	resp, err := http.Get(router.URL + "/metrics")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	text, _ := io.ReadAll(resp.Body)
	for _, name := range []string{"router_requests_total", "router_request_duration_seconds_bucket", "router_time_to_first_byte_seconds", "router_requests_in_progress", "router_backend_queue_depth", "router_backend_inflight_requests", "router_backend_healthy", "router_queue_wait_seconds"} {
		if !strings.Contains(string(text), name) {
			t.Errorf("/metrics lacks %s", name)
		}
	}
}
