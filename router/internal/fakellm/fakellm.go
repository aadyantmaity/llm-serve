// Package fakellm is a stand-in for llama-server: same endpoints, same
// SSE format, configurable speed and failures, and no model. It exists to
// test the router and to measure the router's own overhead without the
// cost and noise of real inference.
package fakellm

import (
	"context"
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"net/http"
	"strings"
	"sync/atomic"
	"time"
)

// Config controls the fake's behaviour.
type Config struct {
	// Name appears as the model name and in the X-Fake-Backend header, so
	// tests can see which backend answered.
	Name string
	// TTFT is the delay before the first token, standing in for prompt
	// processing.
	TTFT time.Duration
	// TokensPerSec is the generation speed. 0 means no delay per token.
	TokensPerSec float64
	// DefaultMaxTokens is used when a request has no max_tokens.
	DefaultMaxTokens int
	// FailRate is the fraction (0..1) of completion requests answered
	// with FailStatus before any token.
	FailRate   float64
	FailStatus int
	// StartupDelay makes /health answer 503 ("loading model") for this
	// long after New, like llama-server while it loads the GGUF file.
	StartupDelay time.Duration
	// Parallel limits concurrent generations like llama-server --parallel;
	// extra requests wait. 0 means no limit.
	Parallel int
	// Hang makes completion requests never answer: the server reads the
	// request and then waits until the client leaves. /health still says
	// 200 unless SetHealthy(false). This is a backend that is stuck.
	Hang bool
	// StallAfter, if > 0, makes a stream stop after this many tokens and
	// keep the connection open without sending more.
	StallAfter int
}

// Server is the fake llama-server. It is an http.Handler.
type Server struct {
	cfg     Config
	ready   time.Time
	slots   chan struct{} // nil when Parallel is 0
	mux     *http.ServeMux
	healthy atomic.Bool

	// Counters for tests.
	Requests  atomic.Int64 // completion requests received
	Completed atomic.Int64 // completions that sent every token
	Cancelled atomic.Int64 // completions stopped because the client left
	Failed    atomic.Int64 // completions answered with FailStatus
}

// New returns a fake llama-server.
func New(cfg Config) *Server {
	if cfg.DefaultMaxTokens <= 0 {
		cfg.DefaultMaxTokens = 16
	}
	if cfg.FailStatus == 0 {
		cfg.FailStatus = http.StatusInternalServerError
	}
	if cfg.Name == "" {
		cfg.Name = "fake"
	}
	s := &Server{cfg: cfg, ready: time.Now().Add(cfg.StartupDelay), mux: http.NewServeMux()}
	s.healthy.Store(true)
	if cfg.Parallel > 0 {
		s.slots = make(chan struct{}, cfg.Parallel)
	}
	s.mux.HandleFunc("GET /health", s.handleHealth)
	s.mux.HandleFunc("POST /v1/completions", func(w http.ResponseWriter, r *http.Request) { s.handleCompletion(w, r, false) })
	s.mux.HandleFunc("POST /v1/chat/completions", func(w http.ResponseWriter, r *http.Request) { s.handleCompletion(w, r, true) })
	return s
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) { s.mux.ServeHTTP(w, r) }

// SetHealthy makes /health answer 200 (true) or 503 (false).
func (s *Server) SetHealthy(ok bool) { s.healthy.Store(ok) }

func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	if time.Now().Before(s.ready) || !s.healthy.Load() {
		w.WriteHeader(http.StatusServiceUnavailable)
		fmt.Fprint(w, `{"error":{"code":503,"message":"Loading model","type":"unavailable_error"}}`)
		return
	}
	fmt.Fprint(w, `{"status":"ok"}`)
}

type request struct {
	Stream    bool `json:"stream"`
	MaxTokens int  `json:"max_tokens"`
}

func (s *Server) handleCompletion(w http.ResponseWriter, r *http.Request, chat bool) {
	s.Requests.Add(1)
	w.Header().Set("X-Fake-Backend", s.cfg.Name)

	var req request
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, `{"error":{"code":400,"message":"invalid JSON"}}`, http.StatusBadRequest)
		return
	}
	if s.cfg.Hang {
		<-r.Context().Done()
		s.Cancelled.Add(1)
		return
	}
	if s.cfg.FailRate > 0 && rand.Float64() < s.cfg.FailRate {
		s.Failed.Add(1)
		http.Error(w, `{"error":{"code":500,"message":"injected failure"}}`, s.cfg.FailStatus)
		return
	}
	n := req.MaxTokens
	if n <= 0 {
		n = s.cfg.DefaultMaxTokens
	}

	ctx := r.Context()
	if s.slots != nil {
		select {
		case s.slots <- struct{}{}:
			defer func() { <-s.slots }()
		case <-ctx.Done():
			s.Cancelled.Add(1)
			return
		}
	}
	if !sleep(ctx, s.cfg.TTFT) {
		s.Cancelled.Add(1)
		return
	}

	var perToken time.Duration
	if s.cfg.TokensPerSec > 0 {
		perToken = time.Duration(float64(time.Second) / s.cfg.TokensPerSec)
	}
	id := fmt.Sprintf("fake-%d", rand.Int64())
	created := time.Now().Unix()

	if !req.Stream {
		var text strings.Builder
		for i := 0; i < n; i++ {
			if i > 0 && !sleep(ctx, perToken) {
				s.Cancelled.Add(1)
				return
			}
			text.WriteString(token(i))
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(s.fullResponse(id, created, chat, text.String(), n))
		s.Completed.Add(1)
		return
	}

	// Streaming: one SSE event per token, flushed at once, then [DONE],
	// like llama-server.
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	flusher := w.(http.Flusher)
	for i := 0; i < n; i++ {
		if s.cfg.StallAfter > 0 && i == s.cfg.StallAfter {
			<-ctx.Done() // stuck mid-stream
			s.Cancelled.Add(1)
			return
		}
		if i > 0 && !sleep(ctx, perToken) {
			s.Cancelled.Add(1)
			return
		}
		if !writeEvent(w, flusher, s.chunk(id, created, chat, i, token(i), "")) {
			s.Cancelled.Add(1)
			return
		}
	}
	writeEvent(w, flusher, s.chunk(id, created, chat, n, "", "length"))
	fmt.Fprint(w, "data: [DONE]\n\n")
	flusher.Flush()
	s.Completed.Add(1)
}

func token(i int) string { return fmt.Sprintf("tok%d ", i) }

func (s *Server) chunk(id string, created int64, chat bool, i int, text, finish string) map[string]any {
	var finishReason any
	if finish != "" {
		finishReason = finish
	}
	if chat {
		delta := map[string]any{}
		if i == 0 {
			delta["role"] = "assistant"
		}
		if text != "" {
			delta["content"] = text
		}
		return map[string]any{
			"id": id, "object": "chat.completion.chunk", "created": created, "model": s.cfg.Name,
			"choices": []any{map[string]any{"index": 0, "delta": delta, "finish_reason": finishReason}},
		}
	}
	return map[string]any{
		"id": id, "object": "text_completion", "created": created, "model": s.cfg.Name,
		"choices": []any{map[string]any{"index": 0, "text": text, "logprobs": nil, "finish_reason": finishReason}},
	}
}

func (s *Server) fullResponse(id string, created int64, chat bool, text string, n int) map[string]any {
	usage := map[string]any{"prompt_tokens": 1, "completion_tokens": n, "total_tokens": n + 1}
	if chat {
		return map[string]any{
			"id": id, "object": "chat.completion", "created": created, "model": s.cfg.Name,
			"choices": []any{map[string]any{
				"index": 0, "finish_reason": "length",
				"message": map[string]any{"role": "assistant", "content": text},
			}},
			"usage": usage,
		}
	}
	return map[string]any{
		"id": id, "object": "text_completion", "created": created, "model": s.cfg.Name,
		"choices": []any{map[string]any{"index": 0, "text": text, "logprobs": nil, "finish_reason": "length"}},
		"usage":   usage,
	}
}

func writeEvent(w http.ResponseWriter, f http.Flusher, v any) bool {
	b, _ := json.Marshal(v)
	if _, err := fmt.Fprintf(w, "data: %s\n\n", b); err != nil {
		return false
	}
	f.Flush()
	return true
}

// sleep waits for d or until ctx ends; it reports whether d passed.
func sleep(ctx context.Context, d time.Duration) bool {
	if d <= 0 {
		return ctx.Err() == nil
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return true
	case <-ctx.Done():
		return false
	}
}
