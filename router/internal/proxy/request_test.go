package proxy

import (
	"net/http/httptest"
	"strings"
	"testing"
)

func TestParseRequestKey(t *testing.T) {
	long := strings.Repeat("a", 100)
	tests := []struct {
		name, header, body string
		prefixBytes        int
		want               string
	}{
		{"session header wins", "s1", `{"user":"u","prompt":"p"}`, 512, "session:s1"},
		{"user field", "", `{"user":"u","prompt":"p"}`, 512, "user:u"},
		{"prompt prefix", "", `{"prompt":"` + long + `"}`, 16, "prompt:" + long[:16]},
		{"prompt array", "", `{"prompt":[1,2,3]}`, 512, "prompt:[1,2,3]"},
		{"chat up to first user message", "", `{"messages":[{"role":"system","content":"be nice"},{"role":"user","content":"hi"},{"role":"assistant","content":"hello"}]}`, 512, "chat:system:be nice\nuser:hi\n"},
		{"chat cut to prefix", "", `{"messages":[{"role":"system","content":"` + long + `"},{"role":"user","content":"hi"}]}`, 16, "chat:system:" + long[:9]},
		{"not json", "", `{oops`, 512, ""},
		{"no key", "", `{"max_tokens":5}`, 512, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := httptest.NewRequest("POST", "/v1/completions", nil)
			if tt.header != "" {
				r.Header.Set("X-Session-ID", tt.header)
			}
			info := parseRequest(r, []byte(tt.body), tt.prefixBytes)
			if info.Key != tt.want {
				t.Errorf("key = %q, want %q", info.Key, tt.want)
			}
		})
	}
}

func TestChatKeyStableAcrossTurns(t *testing.T) {
	r := httptest.NewRequest("POST", "/v1/chat/completions", nil)
	turn1 := `{"stream":true,"messages":[{"role":"system","content":"S"},{"role":"user","content":"Q1"}]}`
	turn2 := `{"messages":[{"role":"system","content":"S"},{"role":"user","content":"Q1"},{"role":"assistant","content":"A1"},{"role":"user","content":"Q2"}]}`
	a, b := parseRequest(r, []byte(turn1), 512), parseRequest(r, []byte(turn2), 512)
	if a.Key != b.Key {
		t.Errorf("turn keys differ: %q vs %q", a.Key, b.Key)
	}
	if !a.Stream || b.Stream {
		t.Error("stream flag not parsed")
	}
}
