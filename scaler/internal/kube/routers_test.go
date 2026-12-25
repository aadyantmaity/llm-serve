package kube

import (
	"context"
	"errors"
	"slices"
	"testing"

	discoveryv1 "k8s.io/api/discovery/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
)

// slice returns an EndpointSlice of service with one endpoint for each
// address. ready=false marks the endpoints as not ready (for example, a
// terminating router).
func slice(name, service, portName string, port int32, ready bool, addrs ...string) *discoveryv1.EndpointSlice {
	s := &discoveryv1.EndpointSlice{
		ObjectMeta: metav1.ObjectMeta{
			Name: name, Namespace: ns,
			Labels: map[string]string{discoveryv1.LabelServiceName: service},
		},
		AddressType: discoveryv1.AddressTypeIPv4,
		Ports:       []discoveryv1.EndpointPort{{Name: ptrTo(portName), Port: ptrTo(port)}},
	}
	for _, a := range addrs {
		s.Endpoints = append(s.Endpoints, discoveryv1.Endpoint{
			Addresses:  []string{a},
			Conditions: discoveryv1.EndpointConditions{Ready: ptrTo(ready)},
		})
	}
	return s
}

func TestRouterLister(t *testing.T) {
	c := fake.NewClientset(
		slice("router-headless-abc", "router-headless", "http", 8000, true, "10.0.0.2", "10.0.0.1"),
		// A second slice of the same Service: a terminating router, and a
		// duplicate of a pod that the controller moves between slices.
		slice("router-headless-def", "router-headless", "http", 8000, false, "10.0.0.3", "10.0.0.1"),
		// Slices of other Services are not routers.
		slice("router-xyz", "router", "http", 8000, true, "10.0.0.1", "10.0.0.2"),
		slice("llama-server-headless-xyz", "llama-server-headless", "http", 8080, true, "10.0.1.1"),
	)
	got, err := NewRouterLister(c, ns, "router-headless", "http").Routers(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"http://10.0.0.1:8000", "http://10.0.0.2:8000", "http://10.0.0.3:8000"}
	if !slices.Equal(got, want) {
		t.Errorf("Routers() = %v, want %v", got, want)
	}
}

func TestRouterListerIPv6(t *testing.T) {
	s := slice("router-headless-v6", "router-headless", "http", 8000, true, "fd00::1")
	s.AddressType = discoveryv1.AddressTypeIPv6
	got, err := NewRouterLister(fake.NewClientset(s), ns, "router-headless", "http").Routers(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"http://[fd00::1]:8000"}; !slices.Equal(got, want) {
		t.Errorf("Routers() = %v, want %v", got, want)
	}
}

func TestRouterListerNoRouters(t *testing.T) {
	// No slices at all, and a slice with no endpoints (and no ports), as
	// the controller writes when the Deployment has 0 pods.
	empty := &discoveryv1.EndpointSlice{
		ObjectMeta: metav1.ObjectMeta{
			Name: "router-headless-0", Namespace: ns,
			Labels: map[string]string{discoveryv1.LabelServiceName: "router-headless"},
		},
		AddressType: discoveryv1.AddressTypeIPv4,
	}
	for _, c := range []*fake.Clientset{fake.NewClientset(), fake.NewClientset(empty)} {
		got, err := NewRouterLister(c, ns, "router-headless", "http").Routers(context.Background())
		if err != nil || len(got) != 0 {
			t.Errorf("Routers() = %v, %v; want empty, nil", got, err)
		}
	}
}

func TestRouterListerWrongPortName(t *testing.T) {
	c := fake.NewClientset(slice("router-headless-abc", "router-headless", "web", 8000, true, "10.0.0.1"))
	if _, err := NewRouterLister(c, ns, "router-headless", "http").Routers(context.Background()); err == nil {
		t.Fatal("a slice without the port must be an error, not zero routers")
	}
}

func TestRouterListerAPIError(t *testing.T) {
	c := fake.NewClientset()
	c.PrependReactor("list", "endpointslices", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, errors.New("forbidden")
	})
	if _, err := NewRouterLister(c, ns, "router-headless", "http").Routers(context.Background()); err == nil {
		t.Fatal("want the API error")
	}
}

// The RBAC Role grants only "list" on endpointslices. Check that the lister
// makes no other call (no get, no watch).
func TestRouterListerOnlyLists(t *testing.T) {
	c := fake.NewClientset(slice("router-headless-abc", "router-headless", "http", 8000, true, "10.0.0.1"))
	if _, err := NewRouterLister(c, ns, "router-headless", "http").Routers(context.Background()); err != nil {
		t.Fatal(err)
	}
	for _, a := range c.Actions() {
		if a.GetVerb() != "list" || a.GetResource().Resource != "endpointslices" || a.GetNamespace() != ns {
			t.Errorf("unexpected API call: %s %s in %q", a.GetVerb(), a.GetResource().Resource, a.GetNamespace())
		}
	}
}

func ptrTo[T any](v T) *T { return &v }
