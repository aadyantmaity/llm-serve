package config

import (
	"testing"
	"time"
)

func TestLoadDefaults(t *testing.T) {
	t.Setenv("BACKENDS", "http://a:8080, http://b:8080/")
	c, err := Load(nil)
	if err != nil {
		t.Fatal(err)
	}
	if c.ListenAddr != ":8000" {
		t.Errorf("ListenAddr = %q", c.ListenAddr)
	}
	if len(c.Backends) != 2 || c.Backends[1] != "http://b:8080" {
		t.Errorf("Backends = %q", c.Backends)
	}
	if c.ColdStartTimeout != 180*time.Second {
		t.Errorf("ColdStartTimeout = %v", c.ColdStartTimeout)
	}
	if c.Policy != PolicyLeastOutstanding {
		t.Errorf("Policy = %q", c.Policy)
	}
	if c.ConnectTimeout != 2*time.Second || c.FirstByteTimeout != 30*time.Second ||
		c.RequestTimeout != 300*time.Second || c.StreamIdleTimeout != 30*time.Second {
		t.Errorf("timeouts = %v %v %v %v", c.ConnectTimeout, c.FirstByteTimeout, c.RequestTimeout, c.StreamIdleTimeout)
	}
}

func TestFlagsOverrideEnv(t *testing.T) {
	t.Setenv("BACKENDS", "http://a:8080")
	t.Setenv("ROUTING_POLICY", "round-robin")
	t.Setenv("COLD_START_TIMEOUT", "60") // bare seconds
	c, err := Load([]string{"-policy", "prefix-hash"})
	if err != nil {
		t.Fatal(err)
	}
	if c.Policy != PolicyPrefixHash {
		t.Errorf("Policy = %q, want flag value", c.Policy)
	}
	if c.ColdStartTimeout != time.Minute {
		t.Errorf("ColdStartTimeout = %v", c.ColdStartTimeout)
	}
}

func TestLoadErrors(t *testing.T) {
	tests := []struct {
		name string
		env  map[string]string
	}{
		{"no backends", map[string]string{}},
		{"both sources", map[string]string{"BACKENDS": "http://a:1", "BACKEND_DNS": "svc:8080"}},
		{"bad scheme", map[string]string{"BACKENDS": "a:8080"}},
		{"bad policy", map[string]string{"BACKENDS": "http://a:1", "ROUTING_POLICY": "random"}},
		{"bad duration", map[string]string{"BACKENDS": "http://a:1", "COLD_START_TIMEOUT": "soon"}},
		{"bad int", map[string]string{"BACKENDS": "http://a:1", "MAX_QUEUE_PER_BACKEND": "x"}},
		{"negative timeout", map[string]string{"BACKENDS": "http://a:1", "BACKEND_STREAM_IDLE_TIMEOUT": "-1s"}},
		{"zero connect timeout", map[string]string{"BACKENDS": "http://a:1", "BACKEND_CONNECT_TIMEOUT": "0"}},
		{"zero inflight", map[string]string{"BACKENDS": "http://a:1", "MAX_INFLIGHT_PER_BACKEND": "0"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			for _, k := range []string{"BACKENDS", "BACKEND_DNS"} {
				t.Setenv(k, "")
			}
			for k, v := range tt.env {
				t.Setenv(k, v)
			}
			if _, err := Load(nil); err == nil {
				t.Error("expected an error")
			}
		})
	}
}
