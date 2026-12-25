// Package discovery finds the addresses of the llama-server replicas.
//
// A Discoverer reports the complete current list of backend addresses
// each time it changes. Reporting the full list, rather than "add" and
// "remove" events, keeps the receiver simple: it just makes its set equal
// to the list. It also makes tests easy: a test can implement Discoverer
// in a few lines, or skip discovery and call the receiver directly.
package discovery

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"net/netip"
	"slices"
	"time"
)

// Discoverer reports backend addresses ("http://host:port").
type Discoverer interface {
	// Run calls update with the full address list at start and whenever
	// the list changes. It blocks until ctx is cancelled.
	Run(ctx context.Context, update func(addrs []string))
}

// Static is a fixed list of backends (BACKENDS).
type Static struct {
	Addrs []string
}

// Run reports the list once and waits for ctx.
func (s Static) Run(ctx context.Context, update func([]string)) {
	update(slices.Clone(s.Addrs))
	<-ctx.Done()
}

// DNS re-resolves a hostname on an interval and reports one backend per
// IPv4 address (BACKEND_DNS).
//
// It is meant for a Kubernetes headless Service (clusterIP: None). For a
// headless Service, cluster DNS returns one A record per ready pod instead
// of a single virtual IP. That gives the router the pod list, which it
// needs: per-pod queues, per-pod health, and consistent hashing onto
// specific pods are impossible through one kube-proxy virtual IP.
//
// DNS polling needs no RBAC and no client-go, so it is the default
// outside Kubernetes and the fallback for EndpointSlices. In a cluster,
// prefer EndpointSlices: DNS caches (GKE NodeLocal DNSCache) can return
// answers up to 30s old, so a new pod joins late.
type DNS struct {
	Host     string
	Port     string
	Interval time.Duration
	// Lookup resolves Host to IPv4 addresses. Tests replace it; nil means
	// the system resolver.
	Lookup func(ctx context.Context, host string) ([]netip.Addr, error)
}

// NewDNS parses "host:port" into a DNS discoverer.
func NewDNS(hostport string, interval time.Duration) (*DNS, error) {
	host, port, err := net.SplitHostPort(hostport)
	if err != nil {
		return nil, err
	}
	return &DNS{Host: host, Port: port, Interval: interval}, nil
}

// Run resolves at once and then every Interval.
func (d *DNS) Run(ctx context.Context, update func([]string)) {
	lookup := d.Lookup
	if lookup == nil {
		lookup = func(ctx context.Context, host string) ([]netip.Addr, error) {
			return net.DefaultResolver.LookupNetIP(ctx, "ip4", host)
		}
	}

	var last []string
	first := true
	ticker := time.NewTicker(d.Interval)
	defer ticker.Stop()
	for {
		addrs, err := d.resolve(ctx, lookup)
		switch {
		case err != nil:
			// A failed lookup (DNS timeout, CoreDNS restarting) says
			// nothing about the pods. Keep the last known list instead of
			// dropping every backend.
			slog.Warn("dns lookup failed; keeping previous backends", "host", d.Host, "err", err)
		case first || !slices.Equal(addrs, last):
			slog.Info("dns backends changed", "host", d.Host, "backends", addrs)
			update(addrs)
			last, first = addrs, false
		}

		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// resolve returns sorted backend URLs. "No such host" is not an error:
// that is what a headless Service with zero ready pods returns (after a
// scale to zero), and the correct backend list is then empty.
func (d *DNS) resolve(ctx context.Context, lookup func(context.Context, string) ([]netip.Addr, error)) ([]string, error) {
	ctx, cancel := context.WithTimeout(ctx, d.Interval)
	defer cancel()
	ips, err := lookup(ctx, d.Host)
	var dnsErr *net.DNSError
	if errors.As(err, &dnsErr) && dnsErr.IsNotFound {
		return []string{}, nil
	}
	if err != nil {
		return nil, err
	}
	addrs := make([]string, 0, len(ips))
	for _, ip := range ips {
		addrs = append(addrs, "http://"+net.JoinHostPort(ip.Unmap().String(), d.Port))
	}
	slices.Sort(addrs)
	return slices.Compact(addrs), nil
}
