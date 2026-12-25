package load

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestFetch(t *testing.T) {
	tests := []struct {
		name    string
		handler http.HandlerFunc
		want    Report
		wantErr bool
	}{
		{
			name: "valid report",
			handler: func(w http.ResponseWriter, r *http.Request) {
				w.Write([]byte(`{"queued":3,"inflight":4,"waiting_for_backend":1,"healthy_backends":2,"total_backends":2}`))
			},
			want: Report{Queued: 3, Inflight: 4, WaitingForBackend: 1, HealthyBackends: 2, TotalBackends: 2, Routers: 1},
		},
		{
			name: "unknown fields are ignored (router can add fields)",
			handler: func(w http.ResponseWriter, r *http.Request) {
				w.Write([]byte(`{"queued":1,"new_field":"x"}`))
			},
			want: Report{Queued: 1, Routers: 1},
		},
		{
			name: "non-200 is an error",
			handler: func(w http.ResponseWriter, r *http.Request) {
				http.Error(w, "down", http.StatusServiceUnavailable)
			},
			wantErr: true,
		},
		{
			name: "bad JSON is an error",
			handler: func(w http.ResponseWriter, r *http.Request) {
				w.Write([]byte(`not json`))
			},
			wantErr: true,
		},
		{
			name: "negative counts are an error",
			handler: func(w http.ResponseWriter, r *http.Request) {
				w.Write([]byte(`{"queued":-1}`))
			},
			wantErr: true,
		},
		{
			name: "slow server times out",
			handler: func(w http.ResponseWriter, r *http.Request) {
				select {
				case <-time.After(2 * time.Second):
				case <-r.Context().Done():
				}
			},
			wantErr: true,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(tc.handler)
			defer srv.Close()
			got, err := NewPoller(srv.URL, 100*time.Millisecond).Fetch(context.Background())
			if (err != nil) != tc.wantErr {
				t.Fatalf("err = %v, wantErr %v", err, tc.wantErr)
			}
			if got != tc.want {
				t.Errorf("got %+v, want %+v", got, tc.want)
			}
		})
	}
}

func TestFetchConnectionRefused(t *testing.T) {
	srv := httptest.NewServer(http.NotFoundHandler())
	url := srv.URL
	srv.Close() // nothing listens there now
	if _, err := NewPoller(url, time.Second).Fetch(context.Background()); err == nil {
		t.Fatal("expected an error when the router is down")
	}
}
