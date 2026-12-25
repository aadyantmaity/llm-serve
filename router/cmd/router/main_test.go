package main

import (
	"testing"

	"github.com/aadyantmaity/llm-serve/router/internal/config"
	"github.com/aadyantmaity/llm-serve/router/internal/discovery"
)

// The tests run outside a cluster, so the in-cluster client cannot be made.
func TestNewDiscoverer(t *testing.T) {
	es := config.Config{DiscoveryMode: config.DiscoveryEndpointSlices, Namespace: "ns", BackendService: "svc", BackendPortName: "http"}

	if _, err := newDiscoverer(es); err == nil {
		t.Error("endpointslices outside a cluster with no fallback: want an error")
	}

	es.BackendDNS = "svc.ns.svc.cluster.local:8080"
	if d, err := newDiscoverer(es); err != nil {
		t.Errorf("want the DNS fallback, got error %v", err)
	} else if _, ok := d.(*discovery.DNS); !ok {
		t.Errorf("want *discovery.DNS, got %T", d)
	}

	if d, _ := newDiscoverer(config.Config{DiscoveryMode: config.DiscoveryDNS, Backends: []string{"http://a:1"}}); d == nil {
		t.Error("static: got nil")
	} else if _, ok := d.(discovery.Static); !ok {
		t.Errorf("want discovery.Static, got %T", d)
	}
}
