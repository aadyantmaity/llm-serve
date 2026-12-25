package main

import (
	"testing"
	"time"
)

func env(m map[string]string) func(string) string {
	return func(k string) string { return m[k] }
}

func TestLoadConfigDefaults(t *testing.T) {
	c, err := loadConfig(env(nil))
	if err != nil {
		t.Fatal(err)
	}
	p := c.Policy
	if p.MinReplicas != 0 || p.MaxReplicas != 4 || p.TargetPerReplica != 4 || p.MaxScaleUpStep != 2 {
		t.Errorf("replica defaults = %+v", p)
	}
	if p.ScaleUpWindow != 10*time.Second || p.ScaleDownCooldown != time.Minute ||
		p.IdleToZero != 5*time.Minute || p.StartupGrace != 3*time.Minute {
		t.Errorf("window defaults = %+v", p)
	}
	if c.PollInterval != 2*time.Second || c.Namespace != "llm-serve" || c.Deployment != "llama-server" ||
		c.MetricsAddr != ":9090" ||
		c.RouterLoadURL != "http://router.llm-serve.svc.cluster.local:8000/internal/load" {
		t.Errorf("defaults = %+v", c)
	}
	// Single-URL mode is the default, for compose and old deployments.
	if c.RouterService != "" || c.RouterPortName != "http" {
		t.Errorf("router mode defaults = %q, %q; want single-URL mode", c.RouterService, c.RouterPortName)
	}
}

func TestLoadConfigRouterModes(t *testing.T) {
	c, err := loadConfig(env(map[string]string{"ROUTER_LOAD_URL": "http://localhost:8000/internal/load"}))
	if err != nil {
		t.Fatal(err)
	}
	if c.RouterService != "" || c.RouterLoadURL != "http://localhost:8000/internal/load" {
		t.Errorf("single-URL mode: %+v", c)
	}

	c, err = loadConfig(env(map[string]string{"ROUTER_SERVICE": "router-headless", "ROUTER_PORT_NAME": "web"}))
	if err != nil {
		t.Fatal(err)
	}
	if c.RouterService != "router-headless" || c.RouterPortName != "web" {
		t.Errorf("multi-router mode: %+v", c)
	}

	_, err = loadConfig(env(map[string]string{
		"ROUTER_SERVICE":  "router-headless",
		"ROUTER_LOAD_URL": "http://router:8000/internal/load",
	}))
	if err == nil {
		t.Error("ROUTER_SERVICE and ROUTER_LOAD_URL together: want an error")
	}
}

func TestLoadConfigOverrides(t *testing.T) {
	c, err := loadConfig(env(map[string]string{
		"MIN_REPLICAS":       "1",
		"TARGET_PER_REPLICA": "2.5",
		"IDLE_TO_ZERO":       "30s",
	}))
	if err != nil {
		t.Fatal(err)
	}
	if c.Policy.MinReplicas != 1 || c.Policy.TargetPerReplica != 2.5 || c.Policy.IdleToZero != 30*time.Second {
		t.Errorf("overrides not applied: %+v", c.Policy)
	}
}

func TestLoadConfigErrors(t *testing.T) {
	for _, m := range []map[string]string{
		{"MAX_REPLICAS": "four"},
		{"POLL_INTERVAL": "2"}, // missing unit
		{"MIN_REPLICAS": "5", "MAX_REPLICAS": "2"},
		{"MAX_REPLICAS": "0"},
		{"TARGET_PER_REPLICA": "0"},
		{"MAX_SCALE_UP_STEP": "0"},
		{"POLL_TIMEOUT": "3s"}, // longer than the 2s interval
		{"SCALE_UP_WINDOW": "1s"},
	} {
		if _, err := loadConfig(env(m)); err == nil {
			t.Errorf("loadConfig(%v): expected an error", m)
		}
	}
}
