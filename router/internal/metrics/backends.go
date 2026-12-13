package metrics

import "github.com/prometheus/client_golang/prometheus"

// BackendStat is the state of one backend at scrape time.
type BackendStat struct {
	Addr     string
	Healthy  bool
	Inflight int
	Queued   int
}

// backendCollector reads backend state when Prometheus scrapes, instead of
// keeping gauges in sync on every change. The state already exists in the
// limiters and the pool; copying it into gauges at each change would be a
// second source of truth that can drift (and removed backends would leave
// stale series behind).
type backendCollector struct {
	stats    func() []BackendStat
	inflight *prometheus.Desc
	queued   *prometheus.Desc
	healthy  *prometheus.Desc
}

// RegisterBackendStats exports per-backend in-flight requests, queue depth
// and health, read from stats at every scrape.
func (m *Metrics) RegisterBackendStats(stats func() []BackendStat) {
	m.Registry.MustRegister(&backendCollector{
		stats: stats,
		inflight: prometheus.NewDesc("router_backend_inflight_requests",
			"Requests currently being served by the backend (holding a slot).", []string{"backend"}, nil),
		queued: prometheus.NewDesc("router_backend_queue_depth",
			"Requests waiting in the router for a slot on the backend.", []string{"backend"}, nil),
		healthy: prometheus.NewDesc("router_backend_healthy",
			"1 if the backend is in the routing set, else 0.", []string{"backend"}, nil),
	})
}

func (c *backendCollector) Describe(ch chan<- *prometheus.Desc) {
	ch <- c.inflight
	ch <- c.queued
	ch <- c.healthy
}

func (c *backendCollector) Collect(ch chan<- prometheus.Metric) {
	for _, s := range c.stats() {
		healthy := 0.0
		if s.Healthy {
			healthy = 1
		}
		ch <- prometheus.MustNewConstMetric(c.inflight, prometheus.GaugeValue, float64(s.Inflight), s.Addr)
		ch <- prometheus.MustNewConstMetric(c.queued, prometheus.GaugeValue, float64(s.Queued), s.Addr)
		ch <- prometheus.MustNewConstMetric(c.healthy, prometheus.GaugeValue, healthy, s.Addr)
	}
}

// RegisterWaitingForBackend exports the number of requests held because no
// backend is healthy (cold start).
func (m *Metrics) RegisterWaitingForBackend(f func() float64) {
	m.Registry.MustRegister(prometheus.NewGaugeFunc(prometheus.GaugeOpts{
		Name: "router_waiting_for_backend",
		Help: "Requests held because no backend is healthy (cold start / scale from zero).",
	}, f))
}
