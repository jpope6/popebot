// Command popebot-api serves the move endpoint locally with net/http, using
// the same handler Vercel runs (api/move.go). It is for local development
// only and is not deployed.
//
//	POPEBOT_API_KEY=$(openssl rand -hex 32) go run ./cmd/popebot-api
//
// Listens on 127.0.0.1:8080 by default; override with -addr.
package main

import (
	"flag"
	"log"
	"net/http"
	"time"

	"popebot/moveapi"
)

func main() {
	addr := flag.String("addr", "127.0.0.1:8080", "listen address")
	flag.Parse()

	h := moveapi.NewFromEnv()
	mux := http.NewServeMux()
	mux.Handle("/api/move", h)
	mux.Handle("/move", h) // mirrors the vercel.json rewrite

	srv := &http.Server{
		Addr:              *addr,
		Handler:           mux,
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       10 * time.Second,
		WriteTimeout:      15 * time.Second,
		IdleTimeout:       60 * time.Second,
		MaxHeaderBytes:    8 << 10,
	}
	log.Printf("popebot-api listening on http://%s (POST /api/move)", *addr)
	log.Fatal(srv.ListenAndServe())
}
