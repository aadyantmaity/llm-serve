package main

import (
	"errors"
	"fmt"
	"strconv"
	"time"

	"github.com/aadyantmaity/llm-serve/scaler/internal/policy"
)

// Config is everything the scaler reads from the environment.
//
// The scaler reads the router load in one of two modes:
//   - one URL (ROUTER_LOAD_URL): one router, or a test. This is the default.
//   - every router replica (ROUTER_SERVICE): the scaler lists the
//     EndpointSlices of that Service in NAMESPACE, polls each router and
//     adds the counts. Use it when the router has more than one replica.
type Config struct {
	RouterLoadURL  string
	RouterService  string // headless Service of the routers; set = multi-router mode
	RouterPortName string // port of that Service that serves /internal/load
	PollInterval   time.Duration
	PollTimeout    time.Duration
	Namespace      string
	Deployment     string
	Kubeconfig     string // optional; only used outside a cluster
	MetricsAddr    string
	LogLevel       string
	Policy         policy.Config
}

// loadConfig reads the configuration from getenv (os.Getenv in production, a
// map in tests). Every setting has a default, so the scaler runs with no env
// at all inside the cluster.
func loadConfig(getenv func(string) string) (Config, error) {
	p := parser{getenv: getenv}
	c := Config{
		RouterLoadURL:  p.str("ROUTER_LOAD_URL", "http://router.llm-serve.svc.cluster.local:8000/internal/load"),
		RouterService:  p.str("ROUTER_SERVICE", ""),
		RouterPortName: p.str("ROUTER_PORT_NAME", "http"),
		PollInterval:   p.duration("POLL_INTERVAL", 2*time.Second),
		PollTimeout:    p.duration("POLL_TIMEOUT", time.Second),
		Namespace:      p.str("NAMESPACE", "llm-serve"),
		Deployment:     p.str("DEPLOYMENT", "llama-server"),
		Kubeconfig:     p.str("KUBECONFIG", ""),
		MetricsAddr:    p.str("METRICS_ADDR", ":9090"),
		LogLevel:       p.str("LOG_LEVEL", "info"),
		Policy: policy.Config{
			// 0 by default: an idle CPU node running a model costs money and
			// does nothing. The price is a cold start for the first request.
			MinReplicas: p.integer("MIN_REPLICAS", 0),
			MaxReplicas: p.integer("MAX_REPLICAS", 4),
			// llama-server's --parallel slots per replica (see the model
			// server image). Demand beyond this queues inside one replica.
			TargetPerReplica:  p.float("TARGET_PER_REPLICA", 4),
			MaxScaleUpStep:    p.integer("MAX_SCALE_UP_STEP", 2),
			ScaleUpWindow:     p.duration("SCALE_UP_WINDOW", 10*time.Second),
			ScaleDownCooldown: p.duration("SCALE_DOWN_COOLDOWN", 60*time.Second),
			IdleToZero:        p.duration("IDLE_TO_ZERO", 5*time.Minute),
			// Matches the router's COLD_START_TIMEOUT: if a pod isn't ready by
			// then, the requests waiting for it have failed anyway.
			StartupGrace: p.duration("STARTUP_GRACE", 3*time.Minute),
		},
	}
	if p.err != nil {
		return Config{}, p.err
	}
	// Two sources of load would be ambiguous: refuse, do not guess.
	if c.RouterService != "" && getenv("ROUTER_LOAD_URL") != "" {
		return Config{}, errors.New("set only one of ROUTER_LOAD_URL and ROUTER_SERVICE")
	}
	return c, c.validate()
}

func (c Config) validate() error {
	p := c.Policy
	var errs []error
	check := func(ok bool, msg string) {
		if !ok {
			errs = append(errs, errors.New(msg))
		}
	}
	check(p.MinReplicas >= 0, "MIN_REPLICAS must be >= 0")
	check(p.MaxReplicas >= 1, "MAX_REPLICAS must be >= 1")
	check(p.MinReplicas <= p.MaxReplicas, "MIN_REPLICAS must be <= MAX_REPLICAS")
	check(p.TargetPerReplica > 0, "TARGET_PER_REPLICA must be > 0")
	check(p.MaxScaleUpStep >= 1, "MAX_SCALE_UP_STEP must be >= 1")
	check(c.PollInterval > 0, "POLL_INTERVAL must be > 0")
	// A poll that can outlast the interval would make ticks pile up behind
	// a hung router.
	check(c.PollTimeout > 0 && c.PollTimeout < c.PollInterval, "POLL_TIMEOUT must be > 0 and < POLL_INTERVAL")
	// Windows shorter than a poll interval would be judged on one sample.
	check(p.ScaleUpWindow >= c.PollInterval, "SCALE_UP_WINDOW must be >= POLL_INTERVAL")
	check(p.ScaleDownCooldown >= c.PollInterval, "SCALE_DOWN_COOLDOWN must be >= POLL_INTERVAL")
	check(p.IdleToZero >= c.PollInterval, "IDLE_TO_ZERO must be >= POLL_INTERVAL")
	check(p.StartupGrace >= 0, "STARTUP_GRACE must be >= 0")
	return errors.Join(errs...)
}

// parser reads typed values and remembers the first error, so loadConfig can
// stay a flat list of settings instead of an if-err after every line.
type parser struct {
	getenv func(string) string
	err    error
}

func (p *parser) str(key, def string) string {
	if v := p.getenv(key); v != "" {
		return v
	}
	return def
}

func (p *parser) integer(key string, def int) int {
	return parse(p, key, def, strconv.Atoi)
}

func (p *parser) float(key string, def float64) float64 {
	return parse(p, key, def, func(s string) (float64, error) { return strconv.ParseFloat(s, 64) })
}

func (p *parser) duration(key string, def time.Duration) time.Duration {
	return parse(p, key, def, time.ParseDuration)
}

func parse[T any](p *parser, key string, def T, conv func(string) (T, error)) T {
	v := p.getenv(key)
	if v == "" {
		return def
	}
	x, err := conv(v)
	if err != nil && p.err == nil {
		p.err = fmt.Errorf("%s=%q: %w", key, v, err)
	}
	return x
}
