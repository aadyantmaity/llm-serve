// Package metrics defines the router's Prometheus metrics.
//
// All metrics live in a Registry owned by the Metrics value instead of the
// global default registry. That lets every test build a fresh router
// without "duplicate metrics collector registration" panics.
package metrics

import (
	"net/http"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"
	"github.com/prometheus/client_golang/prometheus/promhttp"
)

// Bucket choices.
//
// The Prometheus default buckets (5ms to 10s) suit web APIs, not LLMs. A
// completion from a small CPU model takes from ~100ms (a few tokens) to a
// minute or more (hundreds of tokens, or a wait in the queue), and requests
// held during a cold start can wait up to COLD_START_TIMEOUT (180s).
// Buckets roughly double, so the relative error of a quantile estimate is
// about the same at every scale, and there are few enough of them (13) that
// the cost per label set stays small.
var (
	// DurationBuckets is for end-to-end request latency: 100ms to 5min.
	DurationBuckets = []float64{0.1, 0.25, 0.5, 1, 2.5, 5, 10, 20, 30, 60, 120, 180, 300}

	// TTFBBuckets is for time to first byte, which for a stream is time to
	// first token: queue wait plus prompt processing. It is the latency a
	// chat user feels, so it gets finer buckets at the low end (25ms).
	TTFBBuckets = []float64{0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10, 30, 60, 180}

	// WaitBuckets is for time spent in a per-backend queue.
	WaitBuckets = []float64{0.001, 0.01, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10, 30, 60}
)

// Metrics holds the router's metrics.
type Metrics struct {
	Registry *prometheus.Registry

	// Requests counts finished requests. status is the HTTP status sent to
	// the client ("499" when the client went away first, nginx style);
	// backend is the backend that served the last attempt, or "none".
	Requests *prometheus.CounterVec
	// Duration is end-to-end latency as seen by the router, including any
	// queue and cold-start wait. stream is "true" or "false".
	Duration *prometheus.HistogramVec
	// TTFB is the time from request arrival to the first response body
	// byte sent to the client.
	TTFB *prometheus.HistogramVec
	// QueueWait is the time a request waited for a slot on its backend.
	QueueWait prometheus.Histogram
	// InFlight counts requests inside the router (any stage).
	InFlight prometheus.Gauge
	// Retries counts attempts on another backend, by failure reason.
	Retries *prometheus.CounterVec
	// Rerouted counts queued requests that were routed again because
	// their backend left the routing set.
	Rerouted prometheus.Counter
	// Moved counts queued requests that moved to an idle backend
	// (Pool.Rebalance).
	Moved prometheus.Counter
	// Timeouts counts backend timeouts by kind: connect, first_byte,
	// request or stream_idle.
	Timeouts *prometheus.CounterVec
	// Rejected counts requests the router refused itself: reason is
	// "queue_full" (429) or "cold_start_timeout" (503).
	Rejected *prometheus.CounterVec
}

// New creates and registers the metrics.
func New() *Metrics {
	m := &Metrics{
		Registry: prometheus.NewRegistry(),
		Requests: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "router_requests_total",
			Help: "Completion requests by final HTTP status, routing policy and backend.",
		}, []string{"status", "policy", "backend"}),
		Duration: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Name:    "router_request_duration_seconds",
			Help:    "End-to-end request latency, including queue and cold-start waits.",
			Buckets: DurationBuckets,
		}, []string{"policy", "stream"}),
		TTFB: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Name:    "router_time_to_first_byte_seconds",
			Help:    "Time from request arrival to the first response body byte (time to first token for streams).",
			Buckets: TTFBBuckets,
		}, []string{"policy", "stream"}),
		QueueWait: prometheus.NewHistogram(prometheus.HistogramOpts{
			Name:    "router_queue_wait_seconds",
			Help:    "Time spent waiting for a free slot in a backend's queue.",
			Buckets: WaitBuckets,
		}),
		InFlight: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "router_requests_in_progress",
			Help: "Completion requests currently inside the router, at any stage.",
		}),
		Retries: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "router_retries_total",
			Help: "Requests retried on another backend before any response byte was sent, by reason.",
		}, []string{"reason"}),
		Rerouted: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "router_rerouted_total",
			Help: "Queued requests routed again because their backend was ejected, became unhealthy or was removed.",
		}),
		Moved: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "router_queue_moves_total",
			Help: "Queued requests moved to a backend with a free slot and no queue.",
		}),
		Timeouts: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "router_backend_timeouts_total",
			Help: "Backend attempts stopped by a router timeout, by kind: connect, first_byte, request, stream_idle.",
		}, []string{"kind"}),
		Rejected: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "router_rejected_total",
			Help: "Requests refused by the router: queue_full (429) or cold_start_timeout (503).",
		}, []string{"reason"}),
	}
	m.Registry.MustRegister(
		m.Requests, m.Duration, m.TTFB, m.QueueWait, m.InFlight, m.Retries, m.Rerouted, m.Moved, m.Timeouts, m.Rejected,
		collectors.NewGoCollector(),
		collectors.NewProcessCollector(collectors.ProcessCollectorOpts{}),
	)
	return m
}

// Handler serves the metrics in the Prometheus text format.
func (m *Metrics) Handler() http.Handler {
	return promhttp.HandlerFor(m.Registry, promhttp.HandlerOpts{})
}
