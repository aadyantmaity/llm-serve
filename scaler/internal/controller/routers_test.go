package controller

import (
	"encoding/json"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	discoveryv1 "k8s.io/api/discovery/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"

	"github.com/aadyantmaity/llm-serve/scaler/internal/kube"
	"github.com/aadyantmaity/llm-serve/scaler/internal/load"
	"github.com/aadyantmaity/llm-serve/scaler/internal/policy"
)

// fakeRouter is one router replica: a real HTTP server with a settable
// /internal/load answer. When down, it answers 503.
type fakeRouter struct {
	srv  *httptest.Server
	mu   sync.Mutex
	rep  load.Report
	down bool
}

func newFakeRouter(t *testing.T) *fakeRouter {
	r := &fakeRouter{}
	r.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		r.mu.Lock()
		defer r.mu.Unlock()
		if r.down {
			http.Error(w, "down", http.StatusServiceUnavailable)
			return
		}
		json.NewEncoder(w).Encode(r.rep)
	}))
	t.Cleanup(r.srv.Close)
	return r
}

func (r *fakeRouter) set(inflight, healthy int) {
	r.mu.Lock()
	r.rep = load.Report{Inflight: inflight, HealthyBackends: healthy, TotalBackends: healthy}
	r.mu.Unlock()
}

func (r *fakeRouter) setDown(down bool) {
	r.mu.Lock()
	r.down = down
	r.mu.Unlock()
}

// endpointSlice is what the EndpointSlice controller writes for one router
// pod behind the router-headless Service. The test servers listen on
// 127.0.0.1 with different ports, so each router gets its own slice.
func endpointSlice(t *testing.T, name string, r *fakeRouter) *discoveryv1.EndpointSlice {
	host, portStr, err := net.SplitHostPort(r.srv.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	port, _ := strconv.Atoi(portStr)
	portName, port32 := "http", int32(port)
	return &discoveryv1.EndpointSlice{
		ObjectMeta: metav1.ObjectMeta{
			Name: name, Namespace: "llm-serve",
			Labels: map[string]string{discoveryv1.LabelServiceName: "router-headless"},
		},
		AddressType: discoveryv1.AddressTypeIPv4,
		Ports:       []discoveryv1.EndpointPort{{Name: &portName, Port: &port32}},
		Endpoints:   []discoveryv1.Endpoint{{Addresses: []string{host}}},
	}
}

// TestSeveralRouters runs the real lister, the real MultiPoller, the
// controller and the policy against 3 fake router replicas.
func TestSeveralRouters(t *testing.T) {
	a, b, c := newFakeRouter(t), newFakeRouter(t), newFakeRouter(t)
	client := fake.NewClientset(
		endpointSlice(t, "router-headless-a", a),
		endpointSlice(t, "router-headless-b", b),
		endpointSlice(t, "router-headless-c", c),
	)
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	src := load.NewMultiPoller(kube.NewRouterLister(client, "llm-serve", "router-headless", "http"),
		"/internal/load", time.Second, log)

	h := &harness{
		target: &fakeTarget{replicas: 1},
		m:      NewMetrics(prometheus.NewRegistry()),
		now:    time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC),
	}
	h.c = New(policy.Config{
		MaxReplicas:       4,
		TargetPerReplica:  4,
		MaxScaleUpStep:    2,
		ScaleUpWindow:     10 * time.Second,
		ScaleDownCooldown: 60 * time.Second,
		IdleToZero:        5 * time.Minute,
		StartupGrace:      3 * time.Minute,
	}, src, h.target, log, h.m)
	h.c.now = func() time.Time { return h.now }

	// 1. Each router has 3 requests. One router alone (3 <= 4) would not
	// justify a scale-up. The sum (9 > 4) does: ceil(9/4) = 3.
	for _, r := range []*fakeRouter{a, b, c} {
		r.set(3, 4)
	}
	h.run(12 * time.Second)
	if h.target.replicas != 3 {
		t.Fatalf("summed demand 9: replicas = %d, want 3", h.target.replicas)
	}
	if got := testutil.ToFloat64(h.m.Demand); got != 9 {
		t.Errorf("observed demand = %v, want 9 (sum of 3 routers)", got)
	}
	if got := testutil.ToFloat64(h.m.RoutersAnswered); got != 3 {
		t.Errorf("routers answered = %v, want 3", got)
	}

	// 2. Router c stops answering, and router a gets a burst. The routers
	// that answer still show a demand of 21 > 3 x 4: scale up to the max.
	c.setDown(true)
	a.set(20, 4)
	b.set(1, 4)
	h.run(12 * time.Second)
	if h.target.replicas != 4 {
		t.Fatalf("partial data with high load: replicas = %d, want 4 (scale-up allowed)", h.target.replicas)
	}
	if got := testutil.ToFloat64(h.m.RoutersMissing); got != 1 {
		t.Errorf("routers missing = %v, want 1", got)
	}

	// 3. The load stops on the routers that answer. Router c is still
	// silent: it can hold any number of requests. No scale-down, for much
	// longer than the cooldown and the idle window.
	a.set(0, 4)
	b.set(0, 4)
	h.run(6 * time.Minute)
	if h.target.replicas != 4 {
		t.Fatalf("scaled down to %d while a router did not answer", h.target.replicas)
	}
	if got := testutil.ToFloat64(h.m.Decisions.WithLabelValues(string(policy.ReasonPartialData))); got == 0 {
		t.Error("no partial_data decisions while a router did not answer")
	}

	// 4. Router c answers again, idle. A scale-down needs a full cooldown
	// of complete data first.
	c.set(0, 4)
	c.setDown(false)
	h.run(58 * time.Second)
	if h.target.replicas != 4 {
		t.Fatalf("scaled down %v after recovery, before a full cooldown of complete data", 58*time.Second)
	}
	h.run(4 * time.Second)
	if h.target.replicas != 3 {
		t.Fatalf("replicas = %d after a full cooldown of complete data, want 3", h.target.replicas)
	}

	// 5. All routers stop answering: no data, as in the single-URL mode.
	for _, r := range []*fakeRouter{a, b, c} {
		r.setDown(true)
	}
	errsBefore := testutil.ToFloat64(h.m.PollErrors)
	h.run(10 * time.Second)
	if got := testutil.ToFloat64(h.m.PollErrors) - errsBefore; got != 5 {
		t.Errorf("poll errors = %v with all routers down, want 5", got)
	}
	if len(h.c.history) != 0 {
		t.Errorf("history has %d samples with all routers down, want 0", len(h.c.history))
	}
}
