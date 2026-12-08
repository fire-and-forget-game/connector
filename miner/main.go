// faf-miner: the miner in every ship pod. The connector forwards the backend's
// proof-of-work challenges to it at the pod's IP, so
// a ship only earns tokens while its pod is actually running. It runs on its
// own as a ship pod in clusters made for the fleet, or as a sidecar injected
// into an existing workload, hence the uncommon default port.
//
//	POST /solve  {"seed": "...", "difficulty": 20} -> {"nonce": "..."}
//	GET  /healthz
package main

import (
	"context"
	"encoding/json"
	"flag"
	"log"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/fire-and-forget-game/connector/pow"
)

const (
	// maxDifficulty bounds the work one request can ask for (~4 billion hashes).
	maxDifficulty = 32
	solveTimeout  = 90 * time.Second
)

type challenge struct {
	Seed       string `json:"seed"`
	Difficulty int    `json:"difficulty"`
}

func main() {
	addr := flag.String("listen", ":47800", "address to listen on")
	flag.Parse()

	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("ok\n"))
	})
	mux.HandleFunc("POST /solve", func(w http.ResponseWriter, r *http.Request) {
		var c challenge
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&c); err != nil ||
			c.Seed == "" || c.Difficulty < 1 || c.Difficulty > maxDifficulty {
			http.Error(w, "expected {seed, difficulty}", http.StatusBadRequest)
			return
		}
		// The backend drops a challenge after a minute. Give up a little later
		// even if the proxy keeps the connection open, so no solver runs forever.
		ctx, cancel := context.WithTimeout(r.Context(), solveTimeout)
		defer cancel()
		nonce := pow.Solve(ctx, c.Seed, c.Difficulty)
		if nonce == "" {
			http.Error(w, "no solution in time", http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]string{"nonce": nonce})
	})

	// No WriteTimeout: a solve may take up to solveTimeout.
	srv := &http.Server{Addr: *addr, Handler: mux, ReadHeaderTimeout: 5 * time.Second, IdleTimeout: 2 * time.Minute}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	served := make(chan error, 1)
	go func() { served <- srv.ListenAndServe() }()
	log.Printf("miner listening on %s", *addr)

	select {
	case err := <-served:
		// Never ErrServerClosed: only the Shutdown below closes the server.
		log.Fatal(err)
	case <-ctx.Done():
	}
	// ListenAndServe returns as soon as Shutdown starts; the program must wait
	// for Shutdown itself, which lets the requests in flight finish.
	shutdown, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := srv.Shutdown(shutdown); err != nil {
		log.Printf("shutting down: %v", err)
	}
}
