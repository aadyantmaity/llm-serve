package load

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

type fakeLister struct {
	urls []string
	err  error
}

func (f fakeLister) Routers(context.Context) ([]string, error) { return f.urls, f.err }

// router starts a fake router that answers /internal/load with body.
func router(t *testing.T, body string) string {
	t.Helper()
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/internal/load" {
			http.NotFound(w, r)
			return
		}
		w.Write([]byte(body))
	}))
	t.Cleanup(s.Close)
	return s.URL
}

// deadRouter returns a URL where nothing listens.
func deadRouter(t *testing.T) string {
	s := httptest.NewServer(http.NotFoundHandler())
	s.Close()
	return s.URL
}

func fetch(t *testing.T, l Lister) (Report, error) {
	t.Helper()
	return NewMultiPoller(l, "/internal/load", time.Second, nil).Fetch(context.Background())
}

func TestMultiPollerSumsAllRouters(t *testing.T) {
	got, err := fetch(t, fakeLister{urls: []string{
		router(t, `{"queued":1,"inflight":4,"waiting_for_backend":0,"healthy_backends":2,"total_backends":2}`),
		router(t, `{"queued":2,"inflight":3,"waiting_for_backend":0,"healthy_backends":2,"total_backends":3}`),
		router(t, `{"queued":0,"inflight":0,"waiting_for_backend":5,"healthy_backends":1,"total_backends":2}`),
	}})
	if err != nil {
		t.Fatal(err)
	}
	want := Report{Queued: 3, Inflight: 7, WaitingForBackend: 5, HealthyBackends: 2, TotalBackends: 3, Routers: 3}
	if got != want {
		t.Errorf("got %+v, want %+v", got, want)
	}
	if got.Partial() {
		t.Error("all routers answered, but the report is partial")
	}
}

func TestMultiPollerPartial(t *testing.T) {
	broken := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "boom", http.StatusInternalServerError)
	}))
	defer broken.Close()

	got, err := fetch(t, fakeLister{urls: []string{
		router(t, `{"queued":2,"inflight":4,"healthy_backends":2,"total_backends":2}`),
		deadRouter(t),
		broken.URL,
	}})
	if err != nil {
		t.Fatalf("one router answered, want a partial report, got err %v", err)
	}
	want := Report{Queued: 2, Inflight: 4, HealthyBackends: 2, TotalBackends: 2, Routers: 1, Missing: 2}
	if got != want {
		t.Errorf("got %+v, want %+v", got, want)
	}
	if !got.Partial() {
		t.Error("Partial() = false with 2 missing routers")
	}
}

func TestMultiPollerNoData(t *testing.T) {
	for name, l := range map[string]fakeLister{
		"list fails":        {err: errors.New("forbidden")},
		"no routers":        {},
		"no router answers": {urls: []string{deadRouter(t), deadRouter(t)}},
	} {
		t.Run(name, func(t *testing.T) {
			if got, err := fetch(t, l); err == nil {
				t.Fatalf("want an error (no data), got %+v", got)
			}
		})
	}
}

// The routers are polled at the same time: with 3 slow routers, one tick
// costs about one delay, not three.
func TestMultiPollerPollsInParallel(t *testing.T) {
	const delay = 200 * time.Millisecond
	var urls []string
	for range 3 {
		s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			time.Sleep(delay)
			w.Write([]byte(`{"inflight":1}`))
		}))
		t.Cleanup(s.Close)
		urls = append(urls, s.URL)
	}
	start := time.Now()
	got, err := fetch(t, fakeLister{urls: urls})
	if err != nil {
		t.Fatal(err)
	}
	if got.Inflight != 3 {
		t.Errorf("inflight = %d, want 3", got.Inflight)
	}
	if took := time.Since(start); took > 2*delay {
		t.Errorf("3 routers took %v, want about %v (parallel polls)", took, delay)
	}
}

func TestSum(t *testing.T) {
	got := Sum([]Report{
		{Queued: 1, Inflight: 2, WaitingForBackend: 3, HealthyBackends: 1, TotalBackends: 3, Routers: 1},
		{Queued: 4, Inflight: 5, WaitingForBackend: 6, HealthyBackends: 3, TotalBackends: 3, Routers: 1},
	})
	want := Report{Queued: 5, Inflight: 7, WaitingForBackend: 9, HealthyBackends: 3, TotalBackends: 3, Routers: 2}
	if got != want {
		t.Errorf("got %+v, want %+v", got, want)
	}
	if (Sum(nil) != Report{}) {
		t.Error("Sum(nil) is not empty")
	}
}
