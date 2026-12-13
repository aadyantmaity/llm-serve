package fakellm

import (
	"bufio"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestStreamFormat(t *testing.T) {
	for _, path := range []string{"/v1/completions", "/v1/chat/completions"} {
		t.Run(path, func(t *testing.T) {
			srv := httptest.NewServer(New(Config{Name: "f1"}))
			defer srv.Close()
			resp, err := http.Post(srv.URL+path, "application/json", strings.NewReader(`{"stream":true,"max_tokens":3}`))
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()
			if ct := resp.Header.Get("Content-Type"); ct != "text/event-stream" {
				t.Errorf("Content-Type = %q", ct)
			}
			var events []string
			sc := bufio.NewScanner(resp.Body)
			for sc.Scan() {
				if line := sc.Text(); line != "" {
					events = append(events, line)
				}
			}
			// 3 token events, 1 finish event, [DONE].
			if len(events) != 5 || events[4] != "data: [DONE]" {
				t.Fatalf("events = %q", events)
			}
			var chunk map[string]any
			if err := json.Unmarshal([]byte(strings.TrimPrefix(events[0], "data: ")), &chunk); err != nil {
				t.Fatalf("event is not JSON: %v", err)
			}
		})
	}
}

func TestNonStreamAndHealth(t *testing.T) {
	f := New(Config{StartupDelay: 50 * time.Millisecond})
	srv := httptest.NewServer(f)
	defer srv.Close()

	resp, _ := http.Get(srv.URL + "/health")
	resp.Body.Close()
	if resp.StatusCode != 503 {
		t.Errorf("health during startup = %d, want 503", resp.StatusCode)
	}
	time.Sleep(60 * time.Millisecond)
	resp, _ = http.Get(srv.URL + "/health")
	resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Errorf("health after startup = %d, want 200", resp.StatusCode)
	}

	resp, err := http.Post(srv.URL+"/v1/chat/completions", "application/json", strings.NewReader(`{"max_tokens":2}`))
	if err != nil {
		t.Fatal(err)
	}
	var out struct {
		Choices []struct {
			Message struct{ Content string }
		}
	}
	json.NewDecoder(resp.Body).Decode(&out)
	resp.Body.Close()
	if len(out.Choices) != 1 || out.Choices[0].Message.Content != "tok0 tok1 " {
		t.Errorf("response = %+v", out)
	}
}

func TestFailRate(t *testing.T) {
	f := New(Config{FailRate: 1, FailStatus: 503})
	srv := httptest.NewServer(f)
	defer srv.Close()
	resp, _ := http.Post(srv.URL+"/v1/completions", "application/json", strings.NewReader(`{}`))
	resp.Body.Close()
	if resp.StatusCode != 503 || f.Failed.Load() != 1 {
		t.Errorf("status = %d failed = %d", resp.StatusCode, f.Failed.Load())
	}
}
