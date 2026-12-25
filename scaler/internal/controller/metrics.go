package controller

import "github.com/prometheus/client_golang/prometheus"

// Metrics are the scaler's own Prometheus metrics, served on :9090/metrics.
// They answer "what did the scaler decide, and why" next to the router's
// metrics, which answer "what was the load".
type Metrics struct {
	DesiredReplicas prometheus.Gauge
	CurrentReplicas prometheus.Gauge
	Demand          prometheus.Gauge
	Decisions       *prometheus.CounterVec // label: reason
	ScaleEvents     *prometheus.CounterVec // label: direction (up, down)
	PollErrors      prometheus.Counter
	PartialPolls    prometheus.Counter
	RoutersAnswered prometheus.Gauge
	RoutersMissing  prometheus.Gauge
	APIErrors       prometheus.Counter
	LastColdStart   prometheus.Gauge
}

// NewMetrics creates the metrics and registers them with reg. Taking a
// registry (instead of using the global default) lets each test use a fresh one.
func NewMetrics(reg prometheus.Registerer) *Metrics {
	m := &Metrics{
		DesiredReplicas: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "scaler_desired_replicas",
			Help: "Replica count chosen by the last decision.",
		}),
		CurrentReplicas: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "scaler_current_replicas",
			Help: "spec.replicas of the llama-server Deployment at the last tick.",
		}),
		Demand: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "scaler_observed_demand",
			Help: "queued + inflight + waiting_for_backend at the last successful poll.",
		}),
		Decisions: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "scaler_decisions_total",
			Help: "Decisions taken, by reason (one per tick).",
		}, []string{"reason"}),
		ScaleEvents: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "scaler_scale_events_total",
			Help: "Successful replica changes, by direction.",
		}, []string{"direction"}),
		PollErrors: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "scaler_poll_errors_total",
			Help: "Failed polls of the router's /internal/load.",
		}),
		PartialPolls: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "scaler_partial_polls_total",
			Help: "Polls where some routers answered and some did not (no scale-down on this data).",
		}),
		RoutersAnswered: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "scaler_routers_answered",
			Help: "Routers that answered at the last poll.",
		}),
		RoutersMissing: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "scaler_routers_missing",
			Help: "Known routers that did not answer at the last poll with data.",
		}),
		APIErrors: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "scaler_kube_api_errors_total",
			Help: "Failed reads or writes of the Deployment scale subresource.",
		}),
		LastColdStart: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "scaler_last_cold_start_timestamp_seconds",
			Help: "Unix time of the last 0 -> 1 scale-up.",
		}),
	}
	reg.MustRegister(m.DesiredReplicas, m.CurrentReplicas, m.Demand, m.Decisions,
		m.ScaleEvents, m.PollErrors, m.PartialPolls, m.RoutersAnswered, m.RoutersMissing,
		m.APIErrors, m.LastColdStart)
	return m
}
