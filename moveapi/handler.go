// Package moveapi is the HTTP adapter for the Popebot engine.
//
// It serves exactly one operation: POST a FEN, get back the engine's move.
//
//	POST /api/move
//	Authorization: Bearer <POPEBOT_API_KEY>
//	Content-Type: application/json
//
//	{"fen":"rnbqkbnr/pppppppp/8/8/4P3/8/PPPP1PPP/RNBQKBNR b KQkq e3 0 1"}
//
//	200 {"move":"e7e5"}
//
// Position validation, legality and the search itself all live in the engine
// package (engine.BestMove); this package only handles HTTP concerns:
// authentication, request shape, resource limits and error mapping.
package moveapi

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"io"
	"log"
	"mime"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"popebot/engine"
)

const (
	// APIKeyEnv names the environment variable holding the shared secret.
	APIKeyEnv = "POPEBOT_API_KEY"
	// MinAPIKeyLength is the shortest key the handler will accept as
	// configured. Anything shorter (or empty) makes every request fail closed.
	MinAPIKeyLength = 32

	// SearchDepth is the fixed nominal search depth used for every request.
	SearchDepth = 4
	// MaxBodyBytes bounds the request body. {"fen":"<~90 bytes>"} fits easily.
	MaxBodyBytes = 512

	DefaultMaxNodes      = 5_000_000
	DefaultTimeout       = 8 * time.Second
	DefaultMaxConcurrent = 2
	DefaultQueueWait     = 1 * time.Second
)

// Config controls a Handler. Zero values select the defaults above.
type Config struct {
	APIKey        string        // required; see MinAPIKeyLength
	MaxNodes      uint64        // node budget per search
	Timeout       time.Duration // wall-clock budget per request (queue wait + search)
	MaxConcurrent int           // searches allowed to run at once in this process
	QueueWait     time.Duration // how long a request may wait for a free slot
	Logger        *log.Logger   // nil = log.Default(); never receives secrets
}

type searchFunc func(context.Context, string, engine.Limits) (engine.Result, error)

// Handler is an http.Handler for the move endpoint. It is safe for
// concurrent use.
type Handler struct {
	keyHash    [sha256.Size]byte
	configured bool
	maxNodes   uint64
	timeout    time.Duration
	queueWait  time.Duration
	sem        chan struct{}
	logger     *log.Logger
	search     searchFunc // engine.BestMove; replaced only in tests
}

// New builds a Handler from cfg. An empty, short or whitespace-containing
// APIKey does not panic: the handler is built but rejects every request with
// 503 (fail closed), and logs why once.
func New(cfg Config) *Handler {
	h := &Handler{
		maxNodes:  cfg.MaxNodes,
		timeout:   cfg.Timeout,
		queueWait: cfg.QueueWait,
		logger:    cfg.Logger,
		search:    engine.BestMove,
	}
	if h.maxNodes == 0 {
		h.maxNodes = DefaultMaxNodes
	}
	if h.timeout <= 0 {
		h.timeout = DefaultTimeout
	}
	if h.queueWait <= 0 {
		h.queueWait = DefaultQueueWait
	}
	n := cfg.MaxConcurrent
	if n <= 0 {
		n = DefaultMaxConcurrent
	}
	h.sem = make(chan struct{}, n)
	if h.logger == nil {
		h.logger = log.Default()
	}

	if validKey(cfg.APIKey) {
		h.keyHash = sha256.Sum256([]byte(cfg.APIKey))
		h.configured = true
	} else {
		h.logger.Printf("moveapi: %s is unset, shorter than %d bytes or contains whitespace; all requests will be rejected", APIKeyEnv, MinAPIKeyLength)
	}
	return h
}

// NewFromEnv builds a Handler with default limits and the key from
// POPEBOT_API_KEY.
func NewFromEnv() *Handler {
	return New(Config{APIKey: os.Getenv(APIKeyEnv)})
}

func validKey(k string) bool {
	if len(k) < MinAPIKeyLength {
		return false
	}
	for i := 0; i < len(k); i++ {
		if k[i] <= ' ' || k[i] == 0x7f {
			return false
		}
	}
	return true
}

type errorBody struct {
	Error string `json:"error"`
}

type moveBody struct {
	Move string `json:"move"`
}

func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	defer func() {
		if rec := recover(); rec != nil {
			h.logger.Printf("moveapi: recovered panic in handler")
			writeError(w, http.StatusInternalServerError, "internal error")
		}
	}()

	hdr := w.Header()
	hdr.Set("Cache-Control", "no-store")
	hdr.Set("X-Content-Type-Options", "nosniff")

	if r.Method != http.MethodPost {
		hdr.Set("Allow", http.MethodPost)
		writeError(w, http.StatusMethodNotAllowed, "method not allowed; use POST")
		return
	}
	if !h.configured {
		writeError(w, http.StatusServiceUnavailable, "service unavailable")
		return
	}
	if !h.authorized(r) {
		hdr.Set("WWW-Authenticate", `Bearer realm="popebot"`)
		writeError(w, http.StatusUnauthorized, "unauthorized")
		return
	}

	fen, status, msg := readRequest(w, r)
	if status != 0 {
		writeError(w, status, msg)
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), h.timeout)
	defer cancel()

	if !h.acquire(ctx) {
		if ctx.Err() == nil || errors.Is(ctx.Err(), context.DeadlineExceeded) {
			hdr.Set("Retry-After", "1")
		}
		writeError(w, http.StatusServiceUnavailable, "engine busy; retry shortly")
		return
	}
	res, err := h.runSearch(ctx, fen)
	<-h.sem

	if err != nil {
		status, msg := h.mapSearchError(err)
		writeError(w, status, msg)
		return
	}
	writeJSON(w, http.StatusOK, moveBody{Move: res.Move})
}

// authorized checks for exactly one "Authorization: Bearer <key>" header.
// Both sides are hashed first so the comparison is constant time and does
// not reveal the key's length.
func (h *Handler) authorized(r *http.Request) bool {
	vals := r.Header.Values("Authorization")
	if len(vals) != 1 {
		return false
	}
	const scheme = "Bearer "
	v := vals[0]
	if len(v) <= len(scheme) || !strings.EqualFold(v[:len(scheme)], scheme) {
		return false
	}
	got := sha256.Sum256([]byte(v[len(scheme):]))
	return subtle.ConstantTimeCompare(got[:], h.keyHash[:]) == 1
}

// readRequest enforces the exact request shape {"fen":"<string>"}. It returns
// a non-zero status with a client-safe message on failure.
func readRequest(w http.ResponseWriter, r *http.Request) (fen string, status int, msg string) {
	ct := r.Header.Get("Content-Type")
	mt, params, err := mime.ParseMediaType(ct)
	if err != nil || mt != "application/json" {
		return "", http.StatusUnsupportedMediaType, "Content-Type must be application/json"
	}
	for k, v := range params {
		if k != "charset" || !strings.EqualFold(v, "utf-8") {
			return "", http.StatusUnsupportedMediaType, "Content-Type must be application/json"
		}
	}

	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, MaxBodyBytes))
	if err != nil {
		var tooBig *http.MaxBytesError
		if errors.As(err, &tooBig) {
			return "", http.StatusRequestEntityTooLarge, "request body too large"
		}
		return "", http.StatusBadRequest, "could not read request body"
	}

	const shape = `request body must be exactly {"fen":"<FEN string>"}`
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(body, &obj); err != nil || obj == nil {
		return "", http.StatusBadRequest, shape
	}
	raw, ok := obj["fen"]
	if !ok || len(obj) != 1 || len(raw) == 0 || raw[0] != '"' {
		return "", http.StatusBadRequest, shape
	}
	if err := json.Unmarshal(raw, &fen); err != nil {
		return "", http.StatusBadRequest, shape
	}
	return fen, 0, ""
}

// acquire takes a search slot, waiting at most queueWait (and never past ctx).
func (h *Handler) acquire(ctx context.Context) bool {
	select {
	case h.sem <- struct{}{}:
		return true
	default:
	}
	t := time.NewTimer(h.queueWait)
	defer t.Stop()
	select {
	case h.sem <- struct{}{}:
		return true
	case <-t.C:
		return false
	case <-ctx.Done():
		return false
	}
}

func (h *Handler) runSearch(ctx context.Context, fen string) (res engine.Result, err error) {
	// engine.BestMove already recovers its own panics; this guards the slot
	// release in ServeHTTP against anything else (including test doubles).
	defer func() {
		if rec := recover(); rec != nil {
			res, err = engine.Result{}, engine.ErrInternal
		}
	}()
	return h.search(ctx, fen, engine.Limits{Depth: SearchDepth, MaxNodes: h.maxNodes})
}

func (h *Handler) mapSearchError(err error) (int, string) {
	switch {
	case errors.Is(err, engine.ErrInvalidFEN):
		// Engine reasons are fixed strings and never echo the input.
		reason := strings.TrimPrefix(err.Error(), engine.ErrInvalidFEN.Error())
		reason = strings.TrimPrefix(reason, ": ")
		if reason == "" {
			return http.StatusBadRequest, "invalid FEN"
		}
		return http.StatusBadRequest, "invalid FEN: " + reason
	case errors.Is(err, engine.ErrNoLegalMoves):
		return http.StatusUnprocessableEntity, "no legal moves: side to move is checkmated or stalemated"
	case errors.Is(err, engine.ErrNodeLimit), errors.Is(err, context.DeadlineExceeded):
		return http.StatusServiceUnavailable, "search limit exceeded for this position"
	case errors.Is(err, context.Canceled):
		return http.StatusServiceUnavailable, "request cancelled"
	default:
		h.logger.Printf("moveapi: engine error: %v", err)
		return http.StatusInternalServerError, "internal error"
	}
}

func writeError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, errorBody{Error: msg})
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	b, err := json.Marshal(v)
	if err != nil {
		status = http.StatusInternalServerError
		b = []byte(`{"error":"internal error"}`)
	}
	hdr := w.Header()
	hdr.Set("Content-Type", "application/json; charset=utf-8")
	hdr.Set("Cache-Control", "no-store")
	hdr.Set("Content-Length", strconv.Itoa(len(b)))
	w.WriteHeader(status)
	_, _ = w.Write(b)
}
