package proxy

import (
	"encoding/json"
	"net/http"
	"strings"
)

// requestInfo is the little the router needs to know about a request.
// The router does not validate the body: llama-server does that and
// returns a proper 400, which the router passes through.
type requestInfo struct {
	Stream bool
	// Key is the routing key for prefix-hash ("" if none).
	Key string
}

// completionBody lists the OpenAI request fields the router reads. Other
// fields are ignored and forwarded untouched (the router forwards the
// original bytes, not this struct).
type completionBody struct {
	Stream bool   `json:"stream"`
	User   string `json:"user"`
	// /v1/completions: a string, or an array of strings or tokens.
	Prompt json.RawMessage `json:"prompt"`
	// /v1/chat/completions.
	Messages []struct {
		Role string `json:"role"`
		// A string, or an array of content parts.
		Content json.RawMessage `json:"content"`
	} `json:"messages"`
}

// parseRequest extracts the stream flag and the routing key.
//
// Routing key, in order of preference:
//  1. The X-Session-ID header. The client knows best which requests
//     belong together.
//  2. The OpenAI "user" field, which identifies an end user.
//  3. For chat: the messages up to and including the first user message
//     (the system prompt and the opening question), cut to prefixBytes.
//     Later turns of the same chat repeat these messages unchanged, so the
//     key stays the same for the whole conversation. Keying on the whole
//     message list would change the key on every turn.
//  4. For completions: the first prefixBytes of the prompt. Requests that
//     share this prefix also share that much KV cache.
//
// Parsing JSON costs microseconds, so it is done for every policy, which
// also gives the stream flag for metrics.
func parseRequest(r *http.Request, body []byte, prefixBytes int) requestInfo {
	var b completionBody
	// A body that is not valid JSON is still forwarded; the backend
	// rejects it with a clear error.
	_ = json.Unmarshal(body, &b)
	info := requestInfo{Stream: b.Stream}

	switch {
	case r.Header.Get("X-Session-ID") != "":
		info.Key = "session:" + r.Header.Get("X-Session-ID")
	case b.User != "":
		info.Key = "user:" + b.User
	case len(b.Messages) > 0:
		var sb strings.Builder
		for _, m := range b.Messages {
			sb.WriteString(m.Role)
			sb.WriteByte(':')
			sb.WriteString(rawText(m.Content))
			sb.WriteByte('\n')
			if m.Role == "user" || sb.Len() >= prefixBytes {
				break
			}
		}
		info.Key = "chat:" + truncate(sb.String(), prefixBytes)
	case len(b.Prompt) > 0:
		info.Key = "prompt:" + truncate(rawText(b.Prompt), prefixBytes)
	}
	return info
}

// rawText returns a JSON string's value, or the raw JSON for any other
// value (an array of content parts or tokens). Either is a fine hash input.
func rawText(raw json.RawMessage) string {
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s
	}
	return string(raw)
}

func truncate(s string, n int) string {
	if len(s) > n {
		return s[:n]
	}
	return s
}
