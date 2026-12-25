package discovery

import (
	"net"
	"slices"
	"strconv"

	discoveryv1 "k8s.io/api/discovery/v1"
)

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
