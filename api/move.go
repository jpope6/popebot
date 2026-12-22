// Package handler is the Vercel Go serverless function for POST /api/move.
//
// Vercel builds every .go file under api/ as its own function, so this file
// stays a thin wrapper; all logic and tests live in popebot/moveapi.
package handler

import (
	"net/http"

	"popebot/moveapi"
)

// Built once per function instance. The key is read from POPEBOT_API_KEY;
// if it is missing or too short every request is rejected (fail closed).
var move = moveapi.NewFromEnv()

// Handler is the Vercel entry point.
func Handler(w http.ResponseWriter, r *http.Request) {
	move.ServeHTTP(w, r)
}
