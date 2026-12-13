package proxy

import "encoding/json"

// requestInfo is the little the router needs to know about a request body.
// The router does not validate the body: llama-server does that and
// returns a proper 400, which the router passes through.
type requestInfo struct {
	Stream bool
}

// completionBody lists the OpenAI request fields the router reads. Other
// fields are ignored and forwarded untouched (the router forwards the
// original bytes, not this struct).
type completionBody struct {
	Stream bool `json:"stream"`
}

func parseRequest(body []byte) requestInfo {
	var b completionBody
	// A body that is not valid JSON is still forwarded; the backend
	// rejects it with a clear error.
	_ = json.Unmarshal(body, &b)
	return requestInfo{Stream: b.Stream}
}
