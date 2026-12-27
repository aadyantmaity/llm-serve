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
	"strings"
	"sync/atomic"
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
	// MaxRetries is the number of extra attempts on other backends.
	MaxRetries int
	// ColdStartTimeout is how long a request waits when no backend is
	// healthy before it gets a 503.
	ColdStartTimeout time.Duration
	// Timeouts limit how long the router waits for a backend.
	Timeouts Timeouts
}

// Timeouts limit how long one attempt may wait for a backend. A zero value
// turns that timeout off (Connect: the default of 2s is used).
type Timeouts struct {
	// Connect limits the TCP connect. A pod that is gone often makes the
	// connect hang rather than fail.
	Connect time.Duration
	// FirstByte limits the time to the response headers of a streamed
	// request.
	FirstByte time.Duration
	// Request limits a whole non-streamed attempt.
	Request time.Duration
	// StreamIdle limits the time between two reads of a stream.
	StreamIdle time.Duration
}

// Server is the router's HTTP handler.
type Server struct {
	opts      Options
	pool      *backend.Pool
	policy    policy.Policy
	metrics   *metrics.Metrics
	transport http.RoundTripper

	// waiting counts requests held because no backend is healthy.
	waiting atomic.Int64
}

// NewServer returns a Server.
func NewServer(opts Options) *Server {
	s := &Server{
		opts:      opts,
		pool:      opts.Pool,
		policy:    opts.Policy,
		metrics:   opts.Metrics,
		transport: NewTransport(opts.Timeouts.Connect),
	}
	s.metrics.RegisterBackendStats(s.backendStats)
	s.metrics.RegisterWaitingForBackend(func() float64 { return float64(s.waiting.Load()) })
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
// connectTimeout limits the TCP connect (0 means 2s).
func NewTransport(connectTimeout time.Duration) *http.Transport {
	if connectTimeout <= 0 {
		connectTimeout = 2 * time.Second
	}
	return &http.Transport{
		DialContext: (&net.Dialer{
			// A pod that is gone often makes the TCP connect hang rather
			// than fail. A short connect timeout turns that into a fast,
			// retryable error.
			Timeout:   connectTimeout,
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
		// No ResponseHeaderTimeout here: it would apply to every request,
		// but a non-streamed completion gets its headers only when the
		// generation is finished. forward sets a timeout per attempt that
		// depends on the request type instead.
	}
}

// Handler returns the router's HTTP routes.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/completions", s.handleCompletion)
	mux.HandleFunc("POST /v1/chat/completions", s.handleCompletion)
	mux.Handle("GET /metrics", s.metrics.Handler())
	mux.HandleFunc("GET /internal/load", s.handleLoad)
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
	out := s.serve(w, r, body, info)

	// Record the outcome. A client that hung up is counted as 499, like
	// nginx does, so that client cancellations are not mistaken for
	// router or backend errors.
	if r.Context().Err() != nil {
		out.status = 499
	}
	stream := strconv.FormatBool(info.Stream)
	pol := s.policy.Name()
	s.metrics.Requests.WithLabelValues(strconv.Itoa(out.status), pol, out.backend).Inc()
	s.metrics.Duration.WithLabelValues(pol, stream).Observe(time.Since(start).Seconds())
	if !out.firstByte.IsZero() {
		s.metrics.TTFB.WithLabelValues(pol, stream).Observe(out.firstByte.Sub(start).Seconds())
	}

	if out.abort {
		// The backend broke mid-response. Ending the handler normally
		// would close a chunked response cleanly, and the client could
		// take a truncated answer for a complete one. Aborting resets the
		// connection, so the client sees an error. httputil.ReverseProxy
		// does the same.
		panic(http.ErrAbortHandler)
	}
}

// outcome is the result of serving one request.
type outcome struct {
	status    int       // status sent to the client
	backend   string    // backend of the last attempt, or "none"
	firstByte time.Time // first response body byte; zero if none
	abort     bool      // the backend failed after the response started
}

// serve sends the request to a backend and writes the response, retrying
// on another backend when that is safe. It returns the status sent to the
// client, the backend of the last attempt and the time of the first
// response body byte.
//
// Retry rules:
//   - Retry only if the attempt failed before anything was written to the
//     client: connection refused or reset, or a 502/503 from the backend.
//     Once the status line is written the client has (part of) an answer,
//     and a second attempt would send a second, different answer after
//     it. So a stream that breaks midway is never retried; the client
//     sees a truncated stream (no "data: [DONE]") and can decide.
//   - Retrying is safe because a completion has no side effects: running
//     the same prompt twice only costs compute. The only cost of a retry
//     after an early failure is that the failed backend may have started
//     prompt processing before the connection broke.
//   - Each retry goes to a backend not yet tried for this request, so a
//     dead backend is not hit twice. At most MaxRetries retries.
//   - Never retry when the client is gone.
func (s *Server) serve(w http.ResponseWriter, r *http.Request, body []byte, info requestInfo) outcome {
	ctx := r.Context()
	var tried []*backend.Backend
	var last *errUpstream
	lastBackend := "none"

	attempts := 0 // attempts that reached a backend and failed
	for attempts <= s.opts.MaxRetries {
		healthy := s.pool.Healthy()
		if len(healthy) == 0 {
			// Cold start: no backend at all (scaled to zero, or all
			// still loading the model). Hold the request instead of
			// failing it; the scaler sees waiting_for_backend > 0 and
			// starts a replica.
			if err := s.holdForBackend(ctx); err != nil {
				if ctx.Err() != nil {
					return outcome{status: 499, backend: lastBackend}
				}
				s.metrics.Rejected.WithLabelValues("cold_start_timeout").Inc()
				writeError(w, http.StatusServiceUnavailable, "no backend became ready in time")
				return outcome{status: http.StatusServiceUnavailable, backend: lastBackend}
			}
			healthy = s.pool.Healthy()
		}
		candidates := exclude(healthy, tried)
		if len(candidates) == 0 {
			if len(tried) == 0 {
				writeError(w, http.StatusServiceUnavailable, "no healthy backends")
				return outcome{status: http.StatusServiceUnavailable, backend: "none"}
			}
			break // every healthy backend failed already
		}

		b, err := s.acquire(ctx, candidates, info.Key)
		if errors.Is(err, backend.ErrBackendGone) {
			// The backend left the routing set (ejected, unhealthy or
			// removed by discovery) while this request waited in its
			// queue. Nothing was sent, so route it again: through the
			// policy to a healthy backend, or into the cold-start hold
			// if none is left. This is not a failed attempt. It cannot
			// loop without end: each pass needs a backend to leave the
			// routing set again.
			s.metrics.Rerouted.Inc()
			continue
		}
		if errors.Is(err, backend.ErrQueueFull) {
			s.metrics.Rejected.WithLabelValues("queue_full").Inc()
			s.writeTooBusy(w)
			return outcome{status: http.StatusTooManyRequests, backend: "none"}
		}
		if err != nil {
			return outcome{status: 499, backend: "none"} // client went away while queued
		}
		if last != nil {
			s.metrics.Retries.WithLabelValues(last.reason).Inc()
			slog.Info("retrying on another backend", "after", last.reason, "attempt", attempts+1)
		}
		res := s.forward(w, r, body, b, info.Stream)
		b.Release()

		if res.committed {
			out := outcome{status: res.status, backend: b.Addr, firstByte: res.firstByte}
			if res.err != nil && ctx.Err() == nil {
				slog.Warn("backend failed after the response started; not retrying", "backend", b.Addr, "err", res.err)
				out.abort = true
			}
			return out
		}
		if ctx.Err() != nil {
			return outcome{status: 499, backend: b.Addr}
		}

		slog.Warn("backend attempt failed", "backend", b.Addr, "err", res.err)
		errors.As(res.err, &last)
		if last.reason == "connect" || strings.HasPrefix(last.reason, "timeout_") {
			// Passive ejection: stop routing to it until a probe passes.
			// A backend that times out before the first byte is treated
			// like one that refuses connections: it may hang for all
			// requests, and the health probe needs 2 failures to notice.
			s.pool.MarkFailed(b)
		}
		tried = append(tried, b)
		lastBackend = b.Addr
		attempts++
	}

	if last != nil && last.reason == "status_503" {
		writeError(w, http.StatusServiceUnavailable, "backends unavailable")
		return outcome{status: http.StatusServiceUnavailable, backend: lastBackend}
	}
	writeError(w, http.StatusBadGateway, "backends failed")
	return outcome{status: http.StatusBadGateway, backend: lastBackend}
}

// holdForBackend waits until some backend is healthy, for at most
// ColdStartTimeout. While it waits the request counts as
// waiting_for_backend in /internal/load.
func (s *Server) holdForBackend(ctx context.Context) error {
	s.waiting.Add(1)
	defer s.waiting.Add(-1)
	ctx, cancel := context.WithTimeout(ctx, s.opts.ColdStartTimeout)
	defer cancel()
	return s.pool.WaitForHealthy(ctx)
}

// exclude returns the backends in bs that are not in skip.
func exclude(bs, skip []*backend.Backend) []*backend.Backend {
	out := make([]*backend.Backend, 0, len(bs))
	for _, b := range bs {
		if !slices.Contains(skip, b) {
			out = append(out, b)
		}
	}
	return out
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
	// Acquire returns the backend that gave the slot. It is not always the
	// picked one: Pool.Rebalance can move a queued request to an idle backend.
	picked := s.policy.Pick(candidates, key)
	b, err := picked.Acquire(ctx)
	// ErrBackendGone (the backend left the routing set before or while
	// the request waited) goes back to serve, which routes the request
	// again through the policy. ErrQueueFull overflows to the others.
	if errors.Is(err, backend.ErrQueueFull) {
		others := make([]*backend.Backend, 0, len(candidates))
		for _, c := range candidates {
			if c != picked {
				others = append(others, c)
			}
		}
		slices.SortStableFunc(others, func(x, y *backend.Backend) int { return x.Load() - y.Load() })
		// Stop at the first backend that does not say "full". If it says
		// ErrBackendGone, serve routes the request again.
		for _, o := range others {
			if b, err = o.Acquire(ctx); !errors.Is(err, backend.ErrQueueFull) {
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
