package discovery

import (
	"context"
	"log/slog"
	"net"
	"slices"
	"strconv"
	"time"

	discoveryv1 "k8s.io/api/discovery/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/client-go/informers"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/cache"
)

// EndpointSlices watches the EndpointSlices of one Service with a
// client-go informer and reports the ready pods
// (DISCOVERY_MODE=endpointslices).
//
// The DNS source polls cluster DNS, and DNS caches (for example GKE
// NodeLocal DNSCache) can delay a new pod by many seconds. A watch gets
// the change from the API server as soon as the EndpointSlice controller
// writes it. It also gives the ready and terminating conditions, so the
// router drops a pod as soon as it stops being ready.
//
// The cost is a client-go dependency and RBAC: the router needs get, list
// and watch on endpointslices in its namespace.
type EndpointSlices struct {
	Client    kubernetes.Interface
	Namespace string
	Service   string // the headless Service, e.g. "llama-server-headless"
	PortName  string // the Service port name, e.g. "http"

	// Fallback runs instead of the watch when the first list does not
	// succeed within SyncTimeout (for example, a missing RBAC rule). nil
	// means: wait for the watch, with no timeout.
	Fallback    Discoverer
	SyncTimeout time.Duration // 0 means 30s
}

// NewEndpointSlicesInCluster makes an EndpointSlices source that uses the
// pod's service account. It fails outside a Kubernetes pod.
func NewEndpointSlicesInCluster(namespace, service, portName string) (*EndpointSlices, error) {
	cfg, err := rest.InClusterConfig()
	if err != nil {
		return nil, err
	}
	client, err := kubernetes.NewForConfig(cfg)
	if err != nil {
		return nil, err
	}
	return &EndpointSlices{Client: client, Namespace: namespace, Service: service, PortName: portName}, nil
}

// Run watches the slices and calls update with the full list at start and
// on each change. If the watch cannot start and Fallback is set, Run runs
// Fallback instead.
func (e *EndpointSlices) Run(ctx context.Context, update func([]string)) {
	if e.watch(ctx, update) || ctx.Err() != nil || e.Fallback == nil {
		return
	}
	slog.Warn("endpointslice watch did not sync; using fallback discovery",
		"service", e.Service, "namespace", e.Namespace, "timeout", e.syncTimeout())
	e.Fallback.Run(ctx, update)
}

func (e *EndpointSlices) syncTimeout() time.Duration {
	if e.SyncTimeout > 0 {
		return e.SyncTimeout
	}
	return 30 * time.Second
}

// watch runs the informer until ctx ends. It returns false, and stops the
// informer, if the first list does not succeed in time.
func (e *EndpointSlices) watch(ctx context.Context, update func([]string)) bool {
	// The EndpointSlice controller puts this label on every slice of a
	// Service. The API server filters on it, so the router gets only the
	// slices of the backend Service.
	selector := labels.SelectorFromSet(labels.Set{discoveryv1.LabelServiceName: e.Service})

	ctx, cancel := context.WithCancel(ctx)
	factory := informers.NewSharedInformerFactoryWithOptions(e.Client, 0,
		informers.WithNamespace(e.Namespace),
		informers.WithTweakListOptions(func(o *metav1.ListOptions) { o.LabelSelector = selector.String() }))
	informer := factory.Discovery().V1().EndpointSlices()

	// The event handlers only signal a change. The loop below rebuilds the
	// full list from the informer cache. So add, update and delete need no
	// separate code, and one slow update call cannot pile up events.
	changed := make(chan struct{}, 1)
	notify := func() {
		select {
		case changed <- struct{}{}:
		default: // a signal is already pending
		}
	}
	if _, err := informer.Informer().AddEventHandler(cache.ResourceEventHandlerFuncs{
		AddFunc:    func(any) { notify() },
		UpdateFunc: func(any, any) { notify() },
		DeleteFunc: func(any) { notify() },
	}); err != nil {
		cancel()
		slog.Error("endpointslice informer", "err", err)
		return false
	}

	factory.Start(ctx.Done())
	defer func() {
		cancel()           // stop the informer goroutines,
		factory.Shutdown() // then wait for them to exit
	}()

	syncCtx := ctx
	if e.Fallback != nil {
		var stop context.CancelFunc
		syncCtx, stop = context.WithTimeout(ctx, e.syncTimeout())
		defer stop()
	}
	if !cache.WaitForCacheSync(syncCtx.Done(), informer.Informer().HasSynced) {
		return false
	}

	lister := informer.Lister().EndpointSlices(e.Namespace)
	var last []string
	first := true
	for {
		list, _ := lister.List(selector) // reads the local cache; the error is always nil
		addrs := addrsFromSlices(list, e.PortName)
		if first || !slices.Equal(addrs, last) {
			slog.Info("endpointslice backends changed", "service", e.Service, "backends", addrs)
			update(addrs)
			last, first = addrs, false
		}
		select {
		case <-ctx.Done():
			return true
		case <-changed:
		}
	}
}

// addrsFromSlices turns the EndpointSlices of one Service into a sorted
// list of backend URLs ("http://ip:port").
//
// A Service can have more than one slice (more than 100 endpoints by
// default, or one slice for each address type), so the input is all
// slices together. The rules:
//   - Only endpoints that are ready. A nil ready condition means ready
//     ("unknown state, interpret as ready", Kubernetes API docs).
//   - No endpoints that are terminating, even when ready is true. Ready is
//     true for a terminating pod only when the Service has
//     publishNotReadyAddresses; the router must not send new work to a
//     pod that stops.
//   - The port is the slice port with the name portName. A slice without
//     that port gives no backends.
//   - FQDN slices are skipped: the router connects to pod IPs.
func addrsFromSlices(eps []*discoveryv1.EndpointSlice, portName string) []string {
	addrs := []string{}
	for _, s := range eps {
		if s.AddressType != discoveryv1.AddressTypeIPv4 && s.AddressType != discoveryv1.AddressTypeIPv6 {
			continue
		}
		port, ok := slicePort(s, portName)
		if !ok {
			continue
		}
		for _, ep := range s.Endpoints {
			if !usable(ep.Conditions) {
				continue
			}
			// All addresses of one endpoint are the same pod, so use the
			// first one (the API docs say consumers must do this).
			if len(ep.Addresses) == 0 {
				continue
			}
			addrs = append(addrs, "http://"+net.JoinHostPort(ep.Addresses[0], strconv.Itoa(int(port))))
		}
	}
	slices.Sort(addrs)
	return slices.Compact(addrs)
}

// usable reports whether an endpoint can take new requests.
func usable(c discoveryv1.EndpointConditions) bool {
	if c.Ready != nil && !*c.Ready {
		return false
	}
	if c.Terminating != nil && *c.Terminating {
		return false
	}
	return true
}

// slicePort returns the number of the port with the given name.
func slicePort(s *discoveryv1.EndpointSlice, name string) (int32, bool) {
	for _, p := range s.Ports {
		pname := ""
		if p.Name != nil {
			pname = *p.Name
		}
		if pname == name && p.Port != nil {
			return *p.Port, true
		}
	}
	return 0, false
}
