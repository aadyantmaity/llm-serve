// Command fakeload is a test helper: it serves a settable GET /internal/load
// so the scaler can be exercised end to end (e.g. in kind) without a router
// or a model.
//
//	go run ./cmd/fakeload -addr :8000
//	curl -X POST localhost:8000/set -d '{"waiting_for_backend":2}'
//	curl localhost:8000/internal/load
package main

import (
	"encoding/json"
	"flag"
	"log"
	"net/http"
	"sync"

	"github.com/aadyantmaity/llm-serve/scaler/internal/load"
)

type server struct {
	mu     sync.Mutex
	report load.Report
}

func (s *server) get(w http.ResponseWriter, _ *http.Request) {
	s.mu.Lock()
	r := s.report
	s.mu.Unlock()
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
	log.Printf("load set to %+v", r)
	s.get(w, req)
}

func main() {
	addr := flag.String("addr", ":8000", "listen address")
	flag.Parse()
	s := &server{}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /internal/load", s.get)
	mux.HandleFunc("POST /set", s.set)
	log.Printf("fakeload listening on %s", *addr)
	log.Fatal(http.ListenAndServe(*addr, mux))
}
