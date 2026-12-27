// Package config loads the router's settings from environment variables,
// with command-line flags as overrides.
//
// Environment variables are the primary interface because that is how
// Kubernetes and docker compose configure containers. Flags exist for local
// runs and take precedence: each flag's default value is read from its
// environment variable, so "flag if given, else env, else built-in default"
// falls out of the standard flag package with no extra code.
package config

import (
	"errors"
	"flag"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"
)

// Routing policy names accepted by ROUTING_POLICY.
const (
	PolicyRoundRobin       = "round-robin"
	PolicyLeastOutstanding = "least-outstanding"
	PolicyPrefixHash       = "prefix-hash"
)

// Discovery modes accepted by DISCOVERY_MODE. They apply only when the
// router does not use a static BACKENDS list.
const (
	DiscoveryDNS            = "dns"
	DiscoveryEndpointSlices = "endpointslices"
)

// Config holds every tunable of the router.
type Config struct {
	// ListenAddr serves the API, /healthz, /internal/load and /metrics.
	ListenAddr string

	// Exactly one of Backends (static list) or BackendDNS (headless Service
	// name with port) must be set, except in endpointslices mode, where
	// BackendDNS is optional and only a fallback.
	Backends    []string
	BackendDNS  string
	DNSInterval time.Duration

	// DiscoveryMode is "dns" (poll BackendDNS) or "endpointslices" (watch
	// the EndpointSlices of BackendService in Namespace with client-go).
	DiscoveryMode   string
	BackendService  string
	BackendPortName string
	Namespace       string

	Policy string

	// MaxInflightPerBackend should match llama-server's --parallel (number
	// of slots). Requests beyond that wait in a FIFO queue of at most
	// MaxQueuePerBackend; beyond that the router answers 429.
	MaxInflightPerBackend int
	MaxQueuePerBackend    int
	// RebalanceInterval is how often queued requests move to idle
	// backends (Pool.Rebalance). 0 turns it off.
	RebalanceInterval time.Duration
	RetryAfter        time.Duration

	// ColdStartTimeout is how long a request is held when there are zero
	// healthy backends (scale-from-zero) before the router gives up with 503.
	ColdStartTimeout time.Duration

	HealthInterval time.Duration
	HealthTimeout  time.Duration

	// Backend timeouts, per attempt. 0 turns FirstByte, Request and
	// StreamIdle off.
	ConnectTimeout    time.Duration // TCP connect
	FirstByteTimeout  time.Duration // streams: time to response headers
	RequestTimeout    time.Duration // non-streamed: whole attempt
	StreamIdleTimeout time.Duration // streams: longest gap between reads

	// MaxRetries is the number of extra attempts on a different backend
	// when a backend fails before any response byte reached the client.
	MaxRetries int

	// PrefixHashKeyBytes is how many bytes of the prompt (or of the chat
	// messages) form the routing key when no session id is given.
	PrefixHashKeyBytes int
	// PrefixHashLoadFactor is c in "consistent hashing with bounded loads":
	// no backend may carry more than ceil(c * average load).
	PrefixHashLoadFactor float64

	ShutdownTimeout time.Duration
}

// Load parses flags from args (normally os.Args[1:]) with defaults taken
// from the environment, then validates the result.
func Load(args []string) (Config, error) {
	var c Config
	var backends string
	var err error

	// env reports the first parse error and returns the fallback, so that a
	// typo like COLD_START_TIMEOUT=3 minutes fails loudly at startup
	// instead of silently using a default.
	envDur := func(key string, def time.Duration) time.Duration {
		d, e := durationEnv(key, def)
		if e != nil && err == nil {
			err = e
		}
		return d
	}
	envInt := func(key string, def int) int {
		n, e := intEnv(key, def)
		if e != nil && err == nil {
			err = e
		}
		return n
	}
	envFloat := func(key string, def float64) float64 {
		f, e := floatEnv(key, def)
		if e != nil && err == nil {
			err = e
		}
		return f
	}

	fs := flag.NewFlagSet("router", flag.ContinueOnError)
	fs.StringVar(&c.ListenAddr, "listen", stringEnv("LISTEN_ADDR", ":8000"), "address to listen on (env LISTEN_ADDR)")
	fs.StringVar(&backends, "backends", stringEnv("BACKENDS", ""), "comma-separated static backend URLs (env BACKENDS)")
	fs.StringVar(&c.BackendDNS, "backend-dns", stringEnv("BACKEND_DNS", ""), "host:port of a headless Service to resolve (env BACKEND_DNS)")
	fs.DurationVar(&c.DNSInterval, "dns-interval", envDur("DNS_REFRESH_INTERVAL", 2*time.Second), "how often to re-resolve BACKEND_DNS (env DNS_REFRESH_INTERVAL)")
	fs.StringVar(&c.DiscoveryMode, "discovery-mode", stringEnv("DISCOVERY_MODE", DiscoveryDNS), "dns | endpointslices (env DISCOVERY_MODE)")
	fs.StringVar(&c.BackendService, "backend-service", stringEnv("BACKEND_SERVICE", ""), "headless Service whose EndpointSlices to watch (env BACKEND_SERVICE)")
	fs.StringVar(&c.BackendPortName, "backend-port-name", stringEnv("BACKEND_PORT_NAME", "http"), "EndpointSlice port name of the backends; empty matches an unnamed port (env BACKEND_PORT_NAME)")
	fs.StringVar(&c.Namespace, "namespace", stringEnv("POD_NAMESPACE", ""), "namespace of the backend Service; set it with the downward API (env POD_NAMESPACE)")
	fs.StringVar(&c.Policy, "policy", stringEnv("ROUTING_POLICY", PolicyLeastOutstanding), "round-robin | least-outstanding | prefix-hash (env ROUTING_POLICY)")
	fs.IntVar(&c.MaxInflightPerBackend, "max-inflight", envInt("MAX_INFLIGHT_PER_BACKEND", 4), "concurrent requests per backend; match llama-server --parallel (env MAX_INFLIGHT_PER_BACKEND)")
	fs.IntVar(&c.MaxQueuePerBackend, "max-queue", envInt("MAX_QUEUE_PER_BACKEND", 16), "waiting requests per backend before 429 (env MAX_QUEUE_PER_BACKEND)")
	fs.DurationVar(&c.RebalanceInterval, "rebalance-interval", envDur("REBALANCE_INTERVAL", 100*time.Millisecond), "how often queued requests move to idle backends; 0 = off (env REBALANCE_INTERVAL)")
	fs.DurationVar(&c.RetryAfter, "retry-after", envDur("RETRY_AFTER", time.Second), "Retry-After sent with 429 (env RETRY_AFTER)")
	fs.DurationVar(&c.ColdStartTimeout, "cold-start-timeout", envDur("COLD_START_TIMEOUT", 180*time.Second), "hold time when no backend is healthy (env COLD_START_TIMEOUT)")
	fs.DurationVar(&c.HealthInterval, "health-interval", envDur("HEALTH_CHECK_INTERVAL", time.Second), "backend /health poll interval (env HEALTH_CHECK_INTERVAL)")
	fs.DurationVar(&c.HealthTimeout, "health-timeout", envDur("HEALTH_CHECK_TIMEOUT", time.Second), "backend /health timeout (env HEALTH_CHECK_TIMEOUT)")
	fs.DurationVar(&c.ConnectTimeout, "connect-timeout", envDur("BACKEND_CONNECT_TIMEOUT", 2*time.Second), "TCP connect timeout to a backend (env BACKEND_CONNECT_TIMEOUT)")
	fs.DurationVar(&c.FirstByteTimeout, "first-byte-timeout", envDur("BACKEND_FIRST_BYTE_TIMEOUT", 30*time.Second), "streams: time to backend response headers; 0 = off (env BACKEND_FIRST_BYTE_TIMEOUT)")
	fs.DurationVar(&c.RequestTimeout, "request-timeout", envDur("BACKEND_REQUEST_TIMEOUT", 300*time.Second), "non-streamed requests: whole backend attempt; 0 = off (env BACKEND_REQUEST_TIMEOUT)")
	fs.DurationVar(&c.StreamIdleTimeout, "stream-idle-timeout", envDur("BACKEND_STREAM_IDLE_TIMEOUT", 30*time.Second), "streams: longest time without bytes from the backend; 0 = off (env BACKEND_STREAM_IDLE_TIMEOUT)")
	fs.IntVar(&c.MaxRetries, "max-retries", envInt("MAX_RETRIES", 2), "retries on another backend before the first response byte (env MAX_RETRIES)")
	fs.IntVar(&c.PrefixHashKeyBytes, "prefix-bytes", envInt("PREFIX_HASH_KEY_BYTES", 512), "prompt prefix length used as the prefix-hash key (env PREFIX_HASH_KEY_BYTES)")
	fs.Float64Var(&c.PrefixHashLoadFactor, "load-factor", envFloat("PREFIX_HASH_LOAD_FACTOR", 1.25), "bounded-load factor c for prefix-hash (env PREFIX_HASH_LOAD_FACTOR)")
	fs.DurationVar(&c.ShutdownTimeout, "shutdown-timeout", envDur("SHUTDOWN_TIMEOUT", 30*time.Second), "grace period for in-flight requests on SIGTERM (env SHUTDOWN_TIMEOUT)")

	if err != nil {
		return Config{}, err
	}
	if err := fs.Parse(args); err != nil {
		return Config{}, err
	}
	c.Backends = splitList(backends)
	return c, c.Validate()
}

// Validate checks that the configuration is usable.
func (c Config) Validate() error {
	var errs []error
	switch c.DiscoveryMode {
	case DiscoveryDNS:
		switch {
		case len(c.Backends) == 0 && c.BackendDNS == "":
			errs = append(errs, errors.New("set BACKENDS or BACKEND_DNS"))
		case len(c.Backends) > 0 && c.BackendDNS != "":
			errs = append(errs, errors.New("set only one of BACKENDS and BACKEND_DNS"))
		}
	case DiscoveryEndpointSlices:
		// BACKEND_DNS is optional here: it is the fallback.
		if len(c.Backends) > 0 {
			errs = append(errs, errors.New("DISCOVERY_MODE=endpointslices does not use BACKENDS"))
		}
		if c.BackendService == "" {
			errs = append(errs, errors.New("DISCOVERY_MODE=endpointslices needs BACKEND_SERVICE"))
		}
		if c.Namespace == "" {
			errs = append(errs, errors.New("DISCOVERY_MODE=endpointslices needs POD_NAMESPACE"))
		}
	default:
		errs = append(errs, fmt.Errorf("unknown DISCOVERY_MODE %q (want dns or endpointslices)", c.DiscoveryMode))
	}
	for _, b := range c.Backends {
		if !strings.HasPrefix(b, "http://") && !strings.HasPrefix(b, "https://") {
			errs = append(errs, fmt.Errorf("backend %q must start with http:// or https://", b))
		}
	}
	switch c.Policy {
	case PolicyRoundRobin, PolicyLeastOutstanding, PolicyPrefixHash:
	default:
		errs = append(errs, fmt.Errorf("unknown ROUTING_POLICY %q", c.Policy))
	}
	if c.MaxInflightPerBackend < 1 {
		errs = append(errs, errors.New("MAX_INFLIGHT_PER_BACKEND must be >= 1"))
	}
	if c.RebalanceInterval < 0 {
		errs = append(errs, errors.New("REBALANCE_INTERVAL must be >= 0"))
	}
	if c.MaxQueuePerBackend < 0 {
		errs = append(errs, errors.New("MAX_QUEUE_PER_BACKEND must be >= 0"))
	}
	if c.MaxRetries < 0 {
		errs = append(errs, errors.New("MAX_RETRIES must be >= 0"))
	}
	if c.PrefixHashLoadFactor < 1 {
		errs = append(errs, errors.New("PREFIX_HASH_LOAD_FACTOR must be >= 1"))
	}
	if c.PrefixHashKeyBytes < 1 {
		errs = append(errs, errors.New("PREFIX_HASH_KEY_BYTES must be >= 1"))
	}
	for name, d := range map[string]time.Duration{
		"DNS_REFRESH_INTERVAL":    c.DNSInterval,
		"HEALTH_CHECK_INTERVAL":   c.HealthInterval,
		"HEALTH_CHECK_TIMEOUT":    c.HealthTimeout,
		"BACKEND_CONNECT_TIMEOUT": c.ConnectTimeout,
	} {
		if d <= 0 {
			errs = append(errs, fmt.Errorf("%s must be > 0", name))
		}
	}
	for name, d := range map[string]time.Duration{
		"BACKEND_FIRST_BYTE_TIMEOUT":  c.FirstByteTimeout,
		"BACKEND_REQUEST_TIMEOUT":     c.RequestTimeout,
		"BACKEND_STREAM_IDLE_TIMEOUT": c.StreamIdleTimeout,
	} {
		if d < 0 {
			errs = append(errs, fmt.Errorf("%s must be >= 0 (0 = off)", name))
		}
	}
	return errors.Join(errs...)
}

func stringEnv(key, def string) string {
	if v, ok := os.LookupEnv(key); ok && v != "" {
		return v
	}
	return def
}

// durationEnv accepts Go durations ("180s", "3m") and, for convenience,
// a bare number of seconds ("180").
func durationEnv(key string, def time.Duration) (time.Duration, error) {
	v := stringEnv(key, "")
	if v == "" {
		return def, nil
	}
	if secs, err := strconv.Atoi(v); err == nil {
		return time.Duration(secs) * time.Second, nil
	}
	d, err := time.ParseDuration(v)
	if err != nil {
		return def, fmt.Errorf("%s=%q: %w", key, v, err)
	}
	return d, nil
}

func intEnv(key string, def int) (int, error) {
	v := stringEnv(key, "")
	if v == "" {
		return def, nil
	}
	n, err := strconv.Atoi(v)
	if err != nil {
		return def, fmt.Errorf("%s=%q: %w", key, v, err)
	}
	return n, nil
}

func floatEnv(key string, def float64) (float64, error) {
	v := stringEnv(key, "")
	if v == "" {
		return def, nil
	}
	f, err := strconv.ParseFloat(v, 64)
	if err != nil {
		return def, fmt.Errorf("%s=%q: %w", key, v, err)
	}
	return f, nil
}

func splitList(s string) []string {
	var out []string
	for _, part := range strings.Split(s, ",") {
		if p := strings.TrimSpace(part); p != "" {
			out = append(out, strings.TrimSuffix(p, "/"))
		}
	}
	return out
}
