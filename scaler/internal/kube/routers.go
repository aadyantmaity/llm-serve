package kube

import (
	"context"
	"fmt"
	"net"
	"slices"
	"strconv"

	discoveryv1 "k8s.io/api/discovery/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
)

// RouterLister finds the router replicas through the EndpointSlices of a
// Service (the router headless Service). It implements load.Lister.
//
// It lists the slices at each call (each poll), and does not keep a watch.
// One small list each 2 seconds is cheap. It needs only the "list" verb in
// RBAC. And the result is never older than the poll.
//
// It returns every endpoint in the slices, ready or not. This includes a
// router that is starting and a router that is terminating while it
// finishes its streams. Such a router may not answer. Then the scaler gets
// partial data and does not scale down. That is the safe direction: a
// terminating router can still hold requests that use model servers.
type RouterLister struct {
	client    kubernetes.Interface
	namespace string
	service   string
	portName  string
}

// NewRouterLister returns a RouterLister for the Service namespace/service.
// portName is the name of the Service port that serves /internal/load
// ("http" in deploy/base). The empty name matches an unnamed port.
func NewRouterLister(client kubernetes.Interface, namespace, service, portName string) *RouterLister {
	return &RouterLister{client: client, namespace: namespace, service: service, portName: portName}
}

// Routers returns the base URL ("http://10.4.0.7:8000") of each router
// endpoint, sorted and without duplicates.
func (l *RouterLister) Routers(ctx context.Context) ([]string, error) {
	list, err := l.client.DiscoveryV1().EndpointSlices(l.namespace).List(ctx, metav1.ListOptions{
		// The EndpointSlice controller sets this label to the Service name.
		LabelSelector: discoveryv1.LabelServiceName + "=" + l.service,
	})
	if err != nil {
		return nil, fmt.Errorf("list endpointslices of %s/%s: %w", l.namespace, l.service, err)
	}
	var urls []string
	for _, s := range list.Items {
		if s.AddressType != discoveryv1.AddressTypeIPv4 && s.AddressType != discoveryv1.AddressTypeIPv6 {
			continue // FQDN slices are not made for a Service with a selector
		}
		if len(s.Endpoints) == 0 {
			continue // no pods: the slice can also have no ports
		}
		port, ok := l.port(s)
		if !ok {
			// A wrong port name must not look like "zero routers, zero load".
			return nil, fmt.Errorf("endpointslice %s/%s has no port named %q", s.Namespace, s.Name, l.portName)
		}
		for _, ep := range s.Endpoints {
			if len(ep.Addresses) == 0 {
				continue
			}
			// The API says that all addresses of one endpoint are the same
			// pod, and that a client can use the first one.
			urls = append(urls, "http://"+net.JoinHostPort(ep.Addresses[0], strconv.Itoa(port)))
		}
	}
	// One pod can be in two slices for a moment while the controller moves
	// endpoints between slices. Count it once.
	slices.Sort(urls)
	return slices.Compact(urls), nil
}

func (l *RouterLister) port(s discoveryv1.EndpointSlice) (int, bool) {
	for _, p := range s.Ports {
		name := ""
		if p.Name != nil {
			name = *p.Name
		}
		if name == l.portName && p.Port != nil {
			return int(*p.Port), true
		}
	}
	return 0, false
}
