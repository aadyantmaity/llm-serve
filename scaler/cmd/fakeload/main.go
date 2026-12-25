// Command fakeload is a test helper: it serves a settable GET /internal/load
// so the scaler can be exercised end to end (e.g. in kind) without a router
// or a model.
//
//	go run ./cmd/fakeload -addr :8000
//	curl -X POST localhost:8000/set -d '{"waiting_for_backend":2}'
//	curl localhost:8000/internal/load
//
// Several routers: give a comma-separated list. Each address is one fake
// router with its own load, as each router replica knows only its own
// requests. POST /down and /up make one router stop and start answering
// (503), to test the partial-data rule of the scaler.
//
//	go run ./cmd/fakeload -addr 127.0.0.1:8001,127.0.0.1:8002
//	curl -X POST 127.0.0.1:8002/down
package main

import (
	"encoding/json"
	"flag"
	"log"
	"net/http"
	"strings"
	"sync"

	"github.com/aadyantmaity/llm-serve/scaler/internal/load"
)

type server struct {
	addr   string
	mu     sync.Mutex
	report load.Report
	down   bool
}

func (s *server) get(w http.ResponseWriter, _ *http.Request) {
	s.mu.Lock()
	r, down := s.report, s.down
	s.mu.Unlock()
	if down {
		http.Error(w, "fake router is down", http.StatusServiceUnavailable)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(r)
}

// set replaces the whole report with the JSON body; omitted fields become 0.
func (s *server) set(w http.ResponseWriter, req *http.Request) {
	var r load.Report
	if err := json.NewDecoder(req.Body).Decode(&r); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	s.mu.Lock()
	s.report = r
	s.mu.Unlock()
	log.Printf("%s: load set to %+v", s.addr, r)
	s.get(w, req)
}

func (s *server) setDown(down bool) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		s.mu.Lock()
		s.down = down
		s.mu.Unlock()
		log.Printf("%s: down=%v", s.addr, down)
	}
}

func main() {
	addrs := flag.String("addr", ":8000", "listen address; a comma-separated list starts one fake router for each")
	flag.Parse()

	list := strings.Split(*addrs, ",")
	errs := make(chan error, len(list))
	for _, addr := range list {
		s := &server{addr: addr}
		mux := http.NewServeMux()
		mux.HandleFunc("GET /internal/load", s.get)
		mux.HandleFunc("POST /set", s.set)
		mux.HandleFunc("POST /down", s.setDown(true))
		mux.HandleFunc("POST /up", s.setDown(false))
		log.Printf("fakeload listening on %s", addr)
		go func() { errs <- http.ListenAndServe(addr, mux) }()
	}
	log.Fatal(<-errs)
}
