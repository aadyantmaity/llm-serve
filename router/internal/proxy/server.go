// Package proxy is the request path of the router: it reads a completion
// request, picks a backend, and streams the backend's answer back.
package proxy

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"math"
	"net"
	"net/http"
	"slices"
	"strconv"
	"time"

	"github.com/aadyantmaity/llm-serve/router/internal/backend"
	"github.com/aadyantmaity/llm-serve/router/internal/metrics"
	"github.com/aadyantmaity/llm-serve/router/internal/policy"
)

// maxBodyBytes caps the request body. The router keeps the whole body in
// memory so it can resend it on a retry; a cap stops one client from using
// all of the router's memory. 8 MiB is far above any prompt that fits the
// model's context window.
const maxBodyBytes = 8 << 20

// Options configures a Server.
type Options struct {
	Pool    *backend.Pool
	Policy  policy.Policy
	Metrics *metrics.Metrics
	// PrefixKeyBytes is the prompt prefix length used as routing key.
	PrefixKeyBytes int
	// RetryAfter is sent with 429 responses (rounded up to whole seconds).
	RetryAfter time.Duration
}

// Server is the router's HTTP handler.
type Server struct {
	opts      Options
	pool      *backend.Pool
	policy    policy.Policy
	metrics   *metrics.Metrics
	transport http.RoundTripper
}

// NewServer returns a Server.
func NewServer(opts Options) *Server {
	s := &Server{
		opts:      opts,
		pool:      opts.Pool,
		policy:    opts.Policy,
		metrics:   opts.Metrics,
		transport: NewTransport(),
	}
	s.metrics.RegisterBackendStats(s.backendStats)
	return s
}

func (s *Server) backendStats() []metrics.BackendStat {
	var out []metrics.BackendStat
	for _, b := range s.pool.All() {
		out = append(out, metrics.BackendStat{
			Addr:     b.Addr,
			Healthy:  s.pool.IsHealthy(b),
			Inflight: b.Inflight(),
			Queued:   b.Queued(),
		})
	}
	return out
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

	info := parseRequest(r, body, s.opts.PrefixKeyBytes)
	status, backendAddr, firstByte := s.serve(w, r, body, info)

	// Record the outcome. A client that hung up is counted as 499, like
	// nginx does, so that client cancellations are not mistaken for
	// router or backend errors.
	if r.Context().Err() != nil {
		status = 499
	}
	stream := strconv.FormatBool(info.Stream)
	pol := s.policy.Name()
	s.metrics.Requests.WithLabelValues(strconv.Itoa(status), pol, backendAddr).Inc()
	s.metrics.Duration.WithLabelValues(pol, stream).Observe(time.Since(start).Seconds())
	if !firstByte.IsZero() {
		s.metrics.TTFB.WithLabelValues(pol, stream).Observe(firstByte.Sub(start).Seconds())
	}
}

// serve sends the request to a backend and writes the response. It returns
// the status sent to the client, the backend used ("none" if no backend
// was reached) and the time of the first response body byte.
func (s *Server) serve(w http.ResponseWriter, r *http.Request, body []byte, info requestInfo) (status int, backendAddr string, firstByte time.Time) {
	candidates := s.pool.Healthy()
	if len(candidates) == 0 {
		writeError(w, http.StatusServiceUnavailable, "no healthy backends")
		return http.StatusServiceUnavailable, "none", time.Time{}
	}
	b, err := s.acquire(r.Context(), candidates, info.Key)
	if errors.Is(err, backend.ErrQueueFull) {
		s.metrics.Rejected.WithLabelValues("queue_full").Inc()
		s.writeTooBusy(w)
		return http.StatusTooManyRequests, "none", time.Time{}
	}
	if err != nil {
		return 499, "none", time.Time{} // client went away while queued
	}
	defer b.Release()
	res := s.forward(w, r, body, b)
	if !res.committed {
		slog.Warn("backend failed", "backend", b.Addr, "err", res.err)
		var ue *errUpstream
		if errors.As(res.err, &ue) && ue.reason == "connect" && r.Context().Err() == nil {
			s.pool.MarkFailed(b)
		}
		writeError(w, http.StatusBadGateway, "backend unavailable")
		return http.StatusBadGateway, b.Addr, time.Time{}
	}
	return res.status, b.Addr, res.firstByte
}

// acquire picks a backend with the routing policy and takes a slot on it,
// waiting in its queue if needed.
//
// If the chosen backend's queue is full, the request spills over to the
// other candidates, least loaded first. So 429 means "every backend is
// full", never "this one backend is full while others are idle". This
// matters for round-robin and prefix-hash, which do not always choose the
// least loaded backend.
func (s *Server) acquire(ctx context.Context, candidates []*backend.Backend, key string) (*backend.Backend, error) {
	start := time.Now()
	b := s.policy.Pick(candidates, key)
	err := b.Acquire(ctx)
	if errors.Is(err, backend.ErrQueueFull) {
		others := make([]*backend.Backend, 0, len(candidates))
		for _, c := range candidates {
			if c != b {
				others = append(others, c)
			}
		}
		slices.SortStableFunc(others, func(x, y *backend.Backend) int { return x.Load() - y.Load() })
		for _, o := range others {
			if err = o.Acquire(ctx); !errors.Is(err, backend.ErrQueueFull) {
				b = o
				break
			}
		}
	}
	if err != nil {
		return nil, err
	}
	s.metrics.QueueWait.Observe(time.Since(start).Seconds())
	return b, nil
}

// writeTooBusy answers 429 with a Retry-After header. A bounded queue
// plus 429 is deliberate: an unbounded queue only turns overload into
// ever-growing latency (requests time out on the client after waiting,
// wasting the work), while a fast 429 tells the client to back off and
// tells the autoscaler, through queue depth, that more replicas are needed.
func (s *Server) writeTooBusy(w http.ResponseWriter) {
	secs := int(math.Ceil(s.opts.RetryAfter.Seconds()))
	w.Header().Set("Retry-After", strconv.Itoa(max(secs, 1)))
	writeError(w, http.StatusTooManyRequests, "all backends are busy; retry later")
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
