package proxy

import (
	"bytes"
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
	// ttfb is the time from the start of the attempt to the first body
	// byte written to the client. Zero if no body byte was written.
	ttfb time.Duration
	// err is an *errUpstream if !committed, else a mid-stream error
	// (backend died or client went away). Nil on a clean finish.
	err error
}

// forward sends one request to backend b and, if the backend answers,
// copies the response to w chunk by chunk.
//
// The request context is the client's context. When the client
// disconnects, net/http cancels it, the transport closes the backend
// connection, and llama-server notices the closed socket and stops
// generating tokens. That is how cancellation reaches the model.
func (s *Server) forward(w http.ResponseWriter, r *http.Request, body []byte, b *backend.Backend) forwardResult {
	start := time.Now()

	target := *b.URL
	target.Path = strings.TrimSuffix(target.Path, "/") + r.URL.Path
	target.RawQuery = r.URL.RawQuery

	out, err := http.NewRequestWithContext(r.Context(), r.Method, target.String(), bytes.NewReader(body))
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
		return forwardResult{err: &errUpstream{reason: "connect", err: err}}
	}
	defer resp.Body.Close()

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
	buf := make([]byte, 32*1024)
	for {
		n, readErr := resp.Body.Read(buf)
		if n > 0 {
			if res.ttfb == 0 {
				res.ttfb = time.Since(start)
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
