package proxy

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/aadyantmaity/llm-serve/router/internal/backend"
)

// errUpstream wraps a failure that happened before any byte of the
// response was sent to the client. Only these failures may be retried.
type errUpstream struct {
	reason string // short label for metrics: "connect", "status_502", ...
	err    error
}

func (e *errUpstream) Error() string { return fmt.Sprintf("upstream %s: %v", e.reason, e.err) }
func (e *errUpstream) Unwrap() error { return e.err }

// forwardResult describes one attempt to serve a request from one backend.
type forwardResult struct {
	// committed is true once the response status line was written to the
	// client. After that point the request can never be retried, because
	// the client has already seen (part of) an answer.
	committed bool
	status    int
	// firstByte is when the first body byte was written to the client.
	// Zero if no body byte was written.
	firstByte time.Time
	// err is an *errUpstream if !committed, else a mid-stream error
	// (backend died or client went away). Nil on a clean finish.
	err error
}

// Timeout kinds, used in errors and as the "kind" metric label.
const (
	timeoutConnect    = "connect"     // TCP connect to the backend
	timeoutFirstByte  = "first_byte"  // stream: no response headers in time
	timeoutRequest    = "request"     // non-stream: no complete answer in time
	timeoutStreamIdle = "stream_idle" // stream: no bytes for too long
)

// timeoutError is the cancel cause of an attempt that a backend timeout
// stopped. It lets forward tell "the backend was too slow" apart from
// "the client went away", which both cancel the same context.
type timeoutError struct{ kind string }

func (e *timeoutError) Error() string { return "backend " + e.kind + " timeout" }

// timeoutCause returns the timeout that cancelled ctx, or nil.
func timeoutCause(ctx context.Context) *timeoutError {
	var te *timeoutError
	if errors.As(context.Cause(ctx), &te) {
		return te
	}
	return nil
}

// forward sends one request to backend b and, if the backend answers,
// copies the response to w chunk by chunk.
//
// The attempt context is the client's context plus the backend timeouts.
// When the client disconnects, net/http cancels it, the transport closes
// the backend connection, and llama-server notices the closed socket and
// stops generating tokens. That is how cancellation reaches the model. A
// backend timeout cancels the same way, with a timeoutError as the cause.
//
// Timeouts (each is off when 0):
//   - Streams: llama-server sends the response headers before it processes
//     the prompt, so FirstByte (time to headers) can be short. After the
//     headers, StreamIdle limits the gap between two reads, which covers
//     prompt processing (time to the first token) and every later token.
//   - Non-streamed requests: llama-server sends the headers only after the
//     whole generation, so a short header timeout is impossible. Request
//     limits the whole attempt instead.
func (s *Server) forward(w http.ResponseWriter, r *http.Request, body []byte, b *backend.Backend, stream bool) forwardResult {
	ctx, cancel := context.WithCancelCause(r.Context())
	defer cancel(nil)

	headerKind, headerTimeout := timeoutFirstByte, s.opts.Timeouts.FirstByte
	if !stream {
		headerKind, headerTimeout = timeoutRequest, s.opts.Timeouts.Request
	}
	var headerTimer *time.Timer
	if headerTimeout > 0 {
		headerTimer = time.AfterFunc(headerTimeout, func() { cancel(&timeoutError{headerKind}) })
		defer headerTimer.Stop()
	}

	target := *b.URL
	target.Path = strings.TrimSuffix(target.Path, "/") + r.URL.Path
	target.RawQuery = r.URL.RawQuery

	out, err := http.NewRequestWithContext(ctx, r.Method, target.String(), bytes.NewReader(body))
	if err != nil {
		return forwardResult{err: &errUpstream{reason: "request", err: err}}
	}
	copyHeaders(out.Header, r.Header)
	out.ContentLength = int64(len(body))
	if host, _, err := net.SplitHostPort(r.RemoteAddr); err == nil {
		out.Header.Set("X-Forwarded-For", host)
	}

	// RoundTrip rather than http.Client.Do: a proxy must not follow
	// redirects or add cookies on the client's behalf.
	resp, err := s.transport.RoundTrip(out)
	if err != nil {
		if te := timeoutCause(ctx); te != nil {
			s.metrics.Timeouts.WithLabelValues(te.kind).Inc()
			return forwardResult{err: &errUpstream{reason: "timeout_" + te.kind, err: te}}
		}
		var netErr net.Error
		if errors.As(err, &netErr) && netErr.Timeout() && r.Context().Err() == nil {
			s.metrics.Timeouts.WithLabelValues(timeoutConnect).Inc()
		}
		return forwardResult{err: &errUpstream{reason: "connect", err: err}}
	}
	defer resp.Body.Close()
	if stream && headerTimer != nil {
		headerTimer.Stop() // headers arrived; StreamIdle takes over
	}

	// 502 and 503 mean "this backend cannot serve you right now" (for
	// llama-server, 503 means the model is still loading). Nothing has been
	// sent to the client yet, so another backend may try.
	if resp.StatusCode == http.StatusBadGateway || resp.StatusCode == http.StatusServiceUnavailable {
		// Read a little of the body so the connection can be reused.
		io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		return forwardResult{
			status: resp.StatusCode,
			err:    &errUpstream{reason: "status_" + strconv.Itoa(resp.StatusCode), err: errors.New(resp.Status)},
		}
	}

	// Point of no return: from here on the client sees this backend's answer.
	copyHeaders(w.Header(), resp.Header)
	w.Header().Set("X-Backend", b.Addr)
	w.WriteHeader(resp.StatusCode)
	res := forwardResult{committed: true, status: resp.StatusCode}
	rc := http.NewResponseController(w)
	// Send the headers now, so the client learns at once that the request
	// was accepted, even if the first token takes a while.
	if err := rc.Flush(); err != nil {
		res.err = fmt.Errorf("flush to client: %w", err)
		return res
	}

	// Copy the body and flush after every read. llama-server writes one SSE
	// event ("data: {...}\n\n") per token batch and flushes it, so each Read
	// usually returns exactly the events that are ready. Flushing at once
	// keeps the router from adding latency per token. io.Copy would not
	// flush, and the client would see tokens only when net/http's 4 KiB
	// buffer filled.
	var idleTimer *time.Timer
	if stream && s.opts.Timeouts.StreamIdle > 0 {
		idleTimer = time.AfterFunc(s.opts.Timeouts.StreamIdle, func() { cancel(&timeoutError{timeoutStreamIdle}) })
		defer idleTimer.Stop()
	}
	buf := make([]byte, 32*1024)
	for {
		n, readErr := resp.Body.Read(buf)
		if n > 0 {
			if idleTimer != nil {
				idleTimer.Reset(s.opts.Timeouts.StreamIdle)
			}
			if res.firstByte.IsZero() {
				res.firstByte = time.Now()
			}
			if _, err := w.Write(buf[:n]); err != nil {
				res.err = fmt.Errorf("write to client: %w", err)
				return res
			}
			if err := rc.Flush(); err != nil {
				res.err = fmt.Errorf("flush to client: %w", err)
				return res
			}
		}
		if readErr == io.EOF {
			return res
		}
		if readErr != nil {
			if te := timeoutCause(ctx); te != nil {
				// A timeout after the response started is handled like a
				// backend that died mid-stream: the caller aborts the
				// client connection.
				s.metrics.Timeouts.WithLabelValues(te.kind).Inc()
				readErr = te
			}
			res.err = fmt.Errorf("read from backend: %w", readErr)
			return res
		}
	}
}

// hopHeaders apply to a single connection, not to the end-to-end message,
// so a proxy must not forward them (RFC 9110, section 7.6.1).
var hopHeaders = []string{
	"Connection",
	"Proxy-Connection",
	"Keep-Alive",
	"Proxy-Authenticate",
	"Proxy-Authorization",
	"Te",
	"Trailer",
	"Transfer-Encoding",
	"Upgrade",
}

func copyHeaders(dst, src http.Header) {
	for k, vv := range src {
		for _, v := range vv {
			dst.Add(k, v)
		}
	}
	// Headers named in Connection are hop-by-hop too.
	for _, field := range src.Values("Connection") {
		for _, name := range strings.Split(field, ",") {
			dst.Del(strings.TrimSpace(name))
		}
	}
	for _, h := range hopHeaders {
		dst.Del(h)
	}
}
