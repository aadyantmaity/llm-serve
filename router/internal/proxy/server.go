// Package proxy is the request path of the router: it reads a completion
// request, picks a backend, and streams the backend's answer back.
package proxy

import (
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"strconv"
	"time"

	"github.com/aadyantmaity/llm-serve/router/internal/backend"
	"github.com/aadyantmaity/llm-serve/router/internal/metrics"
)

// maxBodyBytes caps the request body. The router keeps the whole body in
// memory so it can resend it on a retry; a cap stops one client from using
// all of the router's memory. 8 MiB is far above any prompt that fits the
// model's context window.
const maxBodyBytes = 8 << 20

// Server is the router's HTTP handler.
type Server struct {
	backend   *backend.Backend
	policy    string
	transport http.RoundTripper
	metrics   *metrics.Metrics
}

// NewServer returns a Server that sends every request to b.
func NewServer(b *backend.Backend, policy string, m *metrics.Metrics) *Server {
	return &Server{backend: b, policy: policy, transport: NewTransport(), metrics: m}
}

// NewTransport returns the HTTP transport used for backend requests.
func NewTransport() *http.Transport {
	return &http.Transport{
		DialContext: (&net.Dialer{
			// A pod that is gone often makes the TCP connect hang rather
			// than fail. A short connect timeout turns that into a fast,
			// retryable error.
			Timeout:   2 * time.Second,
			KeepAlive: 30 * time.Second,
		}).DialContext,
		// The default of 2 idle connections per host would make the
		// router open and close a TCP connection for most requests under
		// load. Keep enough idle connections for every slot and queue
		// entry of a backend.
		MaxIdleConns:        1024,
		MaxIdleConnsPerHost: 128,
		IdleConnTimeout:     90 * time.Second,
		// Pass the client's Accept-Encoding through unchanged. If the
		// transport asked for gzip itself, it would decompress the body,
		// and a decompressor buffers, which would delay streamed tokens.
		DisableCompression: true,
		// No ResponseHeaderTimeout: for a non-streamed completion the
		// headers arrive only when generation is finished, which can take
		// minutes. The client's context bounds the request instead.
	}
}

// Handler returns the router's HTTP routes.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/completions", s.handleCompletion)
	mux.HandleFunc("POST /v1/chat/completions", s.handleCompletion)
	mux.Handle("GET /metrics", s.metrics.Handler())
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		// Liveness of the router process only. It must not depend on
		// backends: with zero model servers (scale to zero) the router has
		// to stay up to hold requests and report waiting_for_backend.
		w.Write([]byte("ok\n"))
	})
	return mux
}

func (s *Server) handleCompletion(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	s.metrics.InFlight.Inc()
	defer s.metrics.InFlight.Dec()

	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBodyBytes))
	if err != nil {
		var tooBig *http.MaxBytesError
		if errors.As(err, &tooBig) {
			writeError(w, http.StatusRequestEntityTooLarge, "request body too large")
			return
		}
		writeError(w, http.StatusBadRequest, "cannot read request body")
		return
	}

	info := parseRequest(body)
	status, backendAddr, firstByte := s.serve(w, r, body)

	// Record the outcome. A client that hung up is counted as 499, like
	// nginx does, so that client cancellations are not mistaken for
	// router or backend errors.
	if r.Context().Err() != nil {
		status = 499
	}
	stream := strconv.FormatBool(info.Stream)
	s.metrics.Requests.WithLabelValues(strconv.Itoa(status), s.policy, backendAddr).Inc()
	s.metrics.Duration.WithLabelValues(s.policy, stream).Observe(time.Since(start).Seconds())
	if !firstByte.IsZero() {
		s.metrics.TTFB.WithLabelValues(s.policy, stream).Observe(firstByte.Sub(start).Seconds())
	}
}

// serve sends the request to a backend and writes the response. It returns
// the status sent to the client, the backend used ("none" if no backend
// was reached) and the time of the first response body byte.
func (s *Server) serve(w http.ResponseWriter, r *http.Request, body []byte) (status int, backendAddr string, firstByte time.Time) {
	res := s.forward(w, r, body, s.backend)
	if !res.committed {
		slog.Warn("backend failed", "backend", s.backend.Addr, "err", res.err)
		writeError(w, http.StatusBadGateway, "backend unavailable")
		return http.StatusBadGateway, s.backend.Addr, time.Time{}
	}
	return res.status, s.backend.Addr, res.firstByte
}

// writeError writes an error in the OpenAI error shape, so OpenAI client
// libraries can show it.
func writeError(w http.ResponseWriter, status int, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(map[string]any{
		"error": map[string]any{
			"message": msg,
			"type":    http.StatusText(status),
			"code":    status,
		},
	})
}
