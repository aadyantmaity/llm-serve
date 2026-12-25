package discovery

import (
	"slices"
	"testing"

	discoveryv1 "k8s.io/api/discovery/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// Test helpers that build EndpointSlice objects.

func ptr[T any](v T) *T { return &v }

func port(name string, n int32) discoveryv1.EndpointPort {
	return discoveryv1.EndpointPort{Name: ptr(name), Port: ptr(n)}
}

func slice(name string, ports []discoveryv1.EndpointPort, eps ...discoveryv1.Endpoint) *discoveryv1.EndpointSlice {
	return &discoveryv1.EndpointSlice{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: "llm-serve",
			Labels:    map[string]string{discoveryv1.LabelServiceName: "llama-server-headless"},
		},
		AddressType: discoveryv1.AddressTypeIPv4,
		Ports:       ports,
		Endpoints:   eps,
	}
}

// ep makes an endpoint. ready and terminating are nil when not given.
func ep(ip string, ready, terminating *bool) discoveryv1.Endpoint {
	return discoveryv1.Endpoint{
		Addresses:  []string{ip},
		Conditions: discoveryv1.EndpointConditions{Ready: ready, Terminating: terminating},
	}
}

var (
	yes      = ptr(true)
	no       = ptr(false)
	httpPort = []discoveryv1.EndpointPort{port("http", 8080)}
)

func TestAddrsFromSlices(t *testing.T) {
	ipv6 := slice("v6", httpPort, ep("fd00::1", yes, nil))
	ipv6.AddressType = discoveryv1.AddressTypeIPv6
	fqdn := slice("fqdn", httpPort, ep("pod.example", yes, nil))
	fqdn.AddressType = discoveryv1.AddressTypeFQDN

	tests := []struct {
		name   string
		slices []*discoveryv1.EndpointSlice
		want   []string
	}{
		{"no slices", nil, []string{}},
		{"ready", []*discoveryv1.EndpointSlice{
			slice("a", httpPort, ep("10.0.0.2", yes, nil), ep("10.0.0.1", yes, no)),
		}, []string{"http://10.0.0.1:8080", "http://10.0.0.2:8080"}},
		{"ready nil means ready", []*discoveryv1.EndpointSlice{
			slice("a", httpPort, ep("10.0.0.1", nil, nil)),
		}, []string{"http://10.0.0.1:8080"}},
		{"not ready is skipped", []*discoveryv1.EndpointSlice{
			slice("a", httpPort, ep("10.0.0.1", no, nil), ep("10.0.0.2", yes, nil)),
		}, []string{"http://10.0.0.2:8080"}},
		{"terminating is skipped", []*discoveryv1.EndpointSlice{
			slice("a", httpPort, ep("10.0.0.1", no, yes), ep("10.0.0.2", yes, nil)),
		}, []string{"http://10.0.0.2:8080"}},
		{"terminating is skipped even when ready", []*discoveryv1.EndpointSlice{
			slice("a", httpPort, ep("10.0.0.1", yes, yes)),
		}, []string{}},
		{"multiple slices are merged, sorted and deduplicated", []*discoveryv1.EndpointSlice{
			slice("b", httpPort, ep("10.0.0.3", yes, nil), ep("10.0.0.1", yes, nil)),
			slice("a", httpPort, ep("10.0.0.2", yes, nil), ep("10.0.0.1", yes, nil)),
		}, []string{"http://10.0.0.1:8080", "http://10.0.0.2:8080", "http://10.0.0.3:8080"}},
		{"port is found by name", []*discoveryv1.EndpointSlice{
			slice("a", []discoveryv1.EndpointPort{port("metrics", 9090), port("http", 8081)}, ep("10.0.0.1", yes, nil)),
		}, []string{"http://10.0.0.1:8081"}},
		{"slice without the port is skipped", []*discoveryv1.EndpointSlice{
			slice("a", []discoveryv1.EndpointPort{port("metrics", 9090)}, ep("10.0.0.1", yes, nil)),
			slice("b", nil, ep("10.0.0.2", yes, nil)),
		}, []string{}},
		{"endpoint without addresses is skipped", []*discoveryv1.EndpointSlice{
			slice("a", httpPort, discoveryv1.Endpoint{Conditions: discoveryv1.EndpointConditions{Ready: yes}}),
		}, []string{}},
		{"IPv6 gets brackets, FQDN is skipped", []*discoveryv1.EndpointSlice{ipv6, fqdn},
			[]string{"http://[fd00::1]:8080"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := addrsFromSlices(tt.slices, "http")
			if !slices.Equal(got, tt.want) {
				t.Errorf("got %q, want %q", got, tt.want)
			}
		})
	}
}

func TestAddrsFromSlicesUnnamedPort(t *testing.T) {
	s := slice("a", []discoveryv1.EndpointPort{{Port: ptr(int32(8080))}}, ep("10.0.0.1", yes, nil))
	if got := addrsFromSlices([]*discoveryv1.EndpointSlice{s}, ""); !slices.Equal(got, []string{"http://10.0.0.1:8080"}) {
		t.Errorf("got %q", got)
	}
	if got := addrsFromSlices([]*discoveryv1.EndpointSlice{s}, "http"); len(got) != 0 {
		t.Errorf("named lookup matched an unnamed port: %q", got)
	}
}
