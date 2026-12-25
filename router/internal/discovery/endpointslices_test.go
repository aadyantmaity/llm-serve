package discovery

import (
	"context"
	"errors"
	"slices"
	"sync"
	"testing"
	"time"

	discoveryv1 "k8s.io/api/discovery/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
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

// watchUpdates runs d and returns a function that waits for the next
// update and compares it with want.
func watchUpdates(t *testing.T, d Discoverer) func(want ...string) {
	t.Helper()
	updates := make(chan []string, 100)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		d.Run(ctx, func(a []string) { updates <- a })
		close(done)
	}()
	t.Cleanup(func() {
		cancel()
		<-done // Run must stop its informer and return
	})
	return func(want ...string) {
		t.Helper()
		if want == nil {
			want = []string{}
		}
		select {
		case got := <-updates:
			if !slices.Equal(got, want) {
				t.Fatalf("update = %q, want %q", got, want)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("no update, want %q", want)
		}
	}
}

func TestEndpointSlicesWatch(t *testing.T) {
	ctx := context.Background()
	a := slice("llama-a", httpPort, ep("10.0.0.1", yes, nil))
	other := slice("other", httpPort, ep("10.9.9.9", yes, nil))
	other.Labels[discoveryv1.LabelServiceName] = "other-service"
	elsewhere := slice("elsewhere", httpPort, ep("10.8.8.8", yes, nil))
	elsewhere.Namespace = "default"

	client := fake.NewClientset(a, other, elsewhere)
	// The fake clientset drops events that happen between the informer's
	// list and its watch. So wait until the watch is open before the test
	// changes anything.
	watching := make(chan struct{})
	var once sync.Once
	client.PrependWatchReactor("endpointslices", func(k8stesting.Action) (bool, watch.Interface, error) {
		once.Do(func() { close(watching) })
		return false, nil, nil // let the default reactor make the watch
	})
	api := client.DiscoveryV1().EndpointSlices("llm-serve")
	expect := watchUpdates(t, &EndpointSlices{
		Client: client, Namespace: "llm-serve", Service: "llama-server-headless", PortName: "http",
	})

	// The first update is the initial list: only our Service, only our
	// namespace.
	expect("http://10.0.0.1:8080")
	<-watching

	// Scale up: a second slice appears.
	b := slice("llama-b", httpPort, ep("10.0.0.2", no, nil))
	if _, err := api.Create(ctx, b, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	// The new pod is not ready yet: no update. Then it becomes ready.
	b.Endpoints[0].Conditions.Ready = yes
	if _, err := api.Update(ctx, b, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	expect("http://10.0.0.1:8080", "http://10.0.0.2:8080")

	// A pod starts to terminate: it leaves at once.
	a.Endpoints[0].Conditions = discoveryv1.EndpointConditions{Ready: no, Terminating: yes}
	if _, err := api.Update(ctx, a, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	expect("http://10.0.0.2:8080")

	// Scale to zero: every slice is deleted.
	for _, name := range []string{"llama-a", "llama-b"} {
		if err := api.Delete(ctx, name, metav1.DeleteOptions{}); err != nil {
			t.Fatal(err)
		}
	}
	expect()
}

func TestEndpointSlicesFallback(t *testing.T) {
	// The API server refuses the list, as with a missing RBAC rule.
	client := fake.NewClientset()
	client.PrependReactor("list", "endpointslices", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, apierrors.NewForbidden(discoveryv1.Resource("endpointslices"), "", errors.New("no RBAC"))
	})
	expect := watchUpdates(t, &EndpointSlices{
		Client: client, Namespace: "llm-serve", Service: "llama-server-headless", PortName: "http",
		Fallback:    Static{Addrs: []string{"http://10.0.0.7:8080"}},
		SyncTimeout: 200 * time.Millisecond,
	})
	expect("http://10.0.0.7:8080")
}
