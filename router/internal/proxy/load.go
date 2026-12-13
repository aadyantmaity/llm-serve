package proxy

import (
	"encoding/json"
	"net/http"
)

// Load is the JSON document served at GET /internal/load (see
// docs/CONTRACT.md). The scaler polls it every 2s.
type Load struct {
	// Queued is the number of requests waiting in per-backend queues.
	Queued int `json:"queued"`
	// Inflight is the number of requests holding a backend slot, that is,
	// being processed by a model server now.
	Inflight int `json:"inflight"`
	// WaitingForBackend is the number of requests held because no backend
	// is healthy. Above 0 it means "scale from zero now".
	WaitingForBackend int `json:"waiting_for_backend"`
	// HealthyBackends is the size of the routing set.
	HealthyBackends int `json:"healthy_backends"`
	// TotalBackends counts every discovered backend, healthy or not.
	TotalBackends int `json:"total_backends"`
}

// CurrentLoad computes the load report from the live router state.
//
// Queued and Inflight are summed over backends currently known to
// discovery. A request still finishing on a backend that discovery has
// already removed is no longer counted. That only happens during a scale
// down, when the count is about to reach zero anyway.
func (s *Server) CurrentLoad() Load {
	var l Load
	for _, b := range s.pool.All() {
		l.Queued += b.Queued()
		l.Inflight += b.Inflight()
	}
	l.WaitingForBackend = int(s.waiting.Load())
	l.HealthyBackends, l.TotalBackends = s.pool.Counts()
	return l
}

func (s *Server) handleLoad(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	json.NewEncoder(w).Encode(s.CurrentLoad())
}
