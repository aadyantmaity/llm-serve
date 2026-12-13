package discovery

import (
	"context"
	"errors"
	"net"
	"net/netip"
	"slices"
	"sync"
	"testing"
	"time"
)

// fakeDNS returns whatever answer the test set last.
type fakeDNS struct {
	mu  sync.Mutex
	ips []netip.Addr
	err error
}

func (f *fakeDNS) set(err error, ips ...string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.err = err
	f.ips = nil
	for _, s := range ips {
		f.ips = append(f.ips, netip.MustParseAddr(s))
	}
}

func (f *fakeDNS) lookup(ctx context.Context, host string) ([]netip.Addr, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.ips, f.err
}

func TestDNSAddsAndRemovesBackends(t *testing.T) {
	dns := &fakeDNS{}
	dns.set(nil, "10.0.0.2", "10.0.0.1")
	d := &DNS{Host: "svc", Port: "8080", Interval: 10 * time.Millisecond, Lookup: dns.lookup}

	updates := make(chan []string, 100)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go d.Run(ctx, func(a []string) { updates <- a })

	expect := func(want ...string) {
		t.Helper()
		select {
		case got := <-updates:
			if !slices.Equal(got, want) && !(len(got) == 0 && len(want) == 0) {
				t.Fatalf("update = %q, want %q", got, want)
			}
		case <-time.After(2 * time.Second):
			t.Fatalf("no update, want %q", want)
		}
	}

	expect("http://10.0.0.1:8080", "http://10.0.0.2:8080") // sorted

	dns.set(nil, "10.0.0.1", "10.0.0.2", "10.0.0.3") // scale up
	expect("http://10.0.0.1:8080", "http://10.0.0.2:8080", "http://10.0.0.3:8080")

	// A transient failure keeps the list: no update is sent.
	dns.set(errors.New("i/o timeout"))
	select {
	case got := <-updates:
		t.Fatalf("unexpected update on lookup error: %q", got)
	case <-time.After(50 * time.Millisecond):
	}

	dns.set(nil, "10.0.0.3") // scale down
	expect("http://10.0.0.3:8080")

	// NXDOMAIN means zero ready pods: the list becomes empty.
	dns.set(&net.DNSError{Err: "no such host", Name: "svc", IsNotFound: true})
	expect()
}

func TestNoUpdateWhenUnchanged(t *testing.T) {
	dns := &fakeDNS{}
	dns.set(nil, "10.0.0.1")
	d := &DNS{Host: "svc", Port: "80", Interval: 5 * time.Millisecond, Lookup: dns.lookup}
	var mu sync.Mutex
	n := 0
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	d.Run(ctx, func([]string) { mu.Lock(); n++; mu.Unlock() })
	if n != 1 {
		t.Errorf("got %d updates for an unchanged list, want 1", n)
	}
}

func TestNewDNS(t *testing.T) {
	d, err := NewDNS("llama-server-headless.llm-serve.svc.cluster.local:8080", time.Second)
	if err != nil || d.Host != "llama-server-headless.llm-serve.svc.cluster.local" || d.Port != "8080" {
		t.Fatalf("NewDNS = %+v, %v", d, err)
	}
	if _, err := NewDNS("no-port", time.Second); err == nil {
		t.Error("want error for missing port")
	}
}
