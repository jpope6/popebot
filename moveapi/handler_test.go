package moveapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"popebot/engine"
)

const (
	testKey      = "test-key-5f1c0b7e9a2d4c6b8e0f1a3c5d7e9b2a"
	startFEN     = "rnbqkbnr/pppppppp/8/8/8/8/PPPPPPPP/RNBQKBNR w KQkq - 0 1"
	afterE4FEN   = "rnbqkbnr/pppppppp/8/8/4P3/8/PPPP1PPP/RNBQKBNR b KQkq e3 0 1"
	kiwipeteFEN  = "r3k2r/p1ppqpb1/bn2pnp1/3PN3/1p2P3/2N2Q1p/PPPBBPPP/R3K2R w KQkq - 0 1"
	mateInOneFEN = "6k1/5ppp/8/8/8/8/5PPP/3R2K1 w - - 0 1"
	blackWinsQ   = "3rk3/8/8/8/3Q4/8/8/4K3 b - - 0 1"
	checkmateFEN = "rnb1kbnr/pppp1ppp/8/4p3/6Pq/5P2/PPPPP2P/RNBQKBNR w KQkq - 1 3"
	stalemateFEN = "7k/5Q2/6K1/8/8/8/8/8 b - - 0 1"
)

func newTestHandler(t *testing.T, cfg Config) (*Handler, *bytes.Buffer) {
	t.Helper()
	var logs bytes.Buffer
	if cfg.APIKey == "" {
		cfg.APIKey = testKey
	}
	cfg.Logger = log.New(&syncWriter{w: &logs}, "", 0)
	return New(cfg), &logs
}

type syncWriter struct {
	mu sync.Mutex
	w  *bytes.Buffer
}

func (s *syncWriter) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.w.Write(p)
}

func newRequest(ctx context.Context, body string) *http.Request {
	r := httptest.NewRequest(http.MethodPost, "/api/move", strings.NewReader(body)).WithContext(ctx)
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("Authorization", "Bearer "+testKey)
	return r
}

func fenBody(fen string) string {
	b, _ := json.Marshal(map[string]string{"fen": fen})
	return string(b)
}

func serve(h http.Handler, r *http.Request) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

func errorOf(t *testing.T, w *httptest.ResponseRecorder) string {
	t.Helper()
	var e errorBody
	dec := json.NewDecoder(w.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(&e); err != nil || e.Error == "" {
		t.Fatalf("error body %q is not {\"error\":...}: %v", w.Body.String(), err)
	}
	return e.Error
}

func checkCommonHeaders(t *testing.T, w *httptest.ResponseRecorder) {
	t.Helper()
	if got := w.Header().Get("Content-Type"); got != "application/json; charset=utf-8" {
		t.Errorf("Content-Type = %q", got)
	}
	if got := w.Header().Get("Cache-Control"); got != "no-store" {
		t.Errorf("Cache-Control = %q", got)
	}
	for k := range w.Header() {
		if strings.HasPrefix(strings.ToLower(k), "access-control-") {
			t.Errorf("unexpected CORS header %s: %q", k, w.Header().Get(k))
		}
	}
}

// countingSearch wraps fn and counts calls.
func countingSearch(h *Handler, fn searchFunc) *atomic.Int32 {
	var n atomic.Int32
	h.search = func(ctx context.Context, fen string, l engine.Limits) (engine.Result, error) {
		n.Add(1)
		return fn(ctx, fen, l)
	}
	return &n
}

// ---------------------------------------------------------------------------
// Success: real engine search at the production depth, both sides to move.

func TestMoveRealSearch(t *testing.T) {
	h, _ := newTestHandler(t, Config{})
	for name, tc := range map[string]struct {
		fen  string
		want string // "" = any legal move
	}{
		"white from start":      {startFEN, ""},
		"black after 1.e4":      {afterE4FEN, ""},
		"white mates in one":    {mateInOneFEN, "d1d8"},
		"black takes the queen": {blackWinsQ, "d8d4"},
	} {
		t.Run(name, func(t *testing.T) {
			w := serve(h, newRequest(context.Background(), fenBody(tc.fen)))
			if w.Code != http.StatusOK {
				t.Fatalf("status %d: %s", w.Code, w.Body.String())
			}
			checkCommonHeaders(t, w)

			var got moveBody
			dec := json.NewDecoder(bytes.NewReader(w.Body.Bytes()))
			dec.DisallowUnknownFields()
			if err := dec.Decode(&got); err != nil {
				t.Fatalf("decode %q: %v", w.Body.String(), err)
			}
			if want := `{"move":"` + got.Move + `"}`; w.Body.String() != want {
				t.Fatalf("body = %q, want exactly %q", w.Body.String(), want)
			}
			legal, err := engine.LegalMovesUCI(tc.fen)
			if err != nil {
				t.Fatal(err)
			}
			if !slices.Contains(legal, got.Move) {
				t.Fatalf("move %q not legal in %q (%v)", got.Move, tc.fen, legal)
			}
			if tc.want != "" && got.Move != tc.want {
				t.Fatalf("move = %q, want %q", got.Move, tc.want)
			}
		})
	}
}

func TestMoveRewritePathAndCharset(t *testing.T) {
	h, _ := newTestHandler(t, Config{})
	r := newRequest(context.Background(), fenBody(mateInOneFEN))
	r.URL.Path = "/move"
	r.Header.Set("Content-Type", "application/json; charset=UTF-8")
	if w := serve(h, r); w.Code != http.StatusOK || w.Body.String() != `{"move":"d1d8"}` {
		t.Fatalf("got %d %s", w.Code, w.Body.String())
	}
}

func TestSearchUsesFixedLimits(t *testing.T) {
	h, _ := newTestHandler(t, Config{MaxNodes: 1234, Timeout: 3 * time.Second})
	var gotLimits engine.Limits
	var hadDeadline bool
	countingSearch(h, func(ctx context.Context, fen string, l engine.Limits) (engine.Result, error) {
		gotLimits = l
		dl, ok := ctx.Deadline()
		hadDeadline = ok && time.Until(dl) <= 3*time.Second
		return engine.Result{Move: "e2e4"}, nil
	})
	if w := serve(h, newRequest(context.Background(), fenBody(startFEN))); w.Code != http.StatusOK {
		t.Fatalf("status %d", w.Code)
	}
	if gotLimits != (engine.Limits{Depth: 4, MaxNodes: 1234}) {
		t.Fatalf("limits = %+v", gotLimits)
	}
	if !hadDeadline {
		t.Fatal("search context has no deadline within the configured timeout")
	}
}

// ---------------------------------------------------------------------------
// Authentication: fail closed, constant-time compare, no secret logging.

func TestAuthRejected(t *testing.T) {
	h, logs := newTestHandler(t, Config{})
	calls := countingSearch(h, engine.BestMove)

	for name, set := range map[string]func(r *http.Request){
		"missing":      func(r *http.Request) { r.Header.Del("Authorization") },
		"empty":        func(r *http.Request) { r.Header.Set("Authorization", "") },
		"bearer only":  func(r *http.Request) { r.Header.Set("Authorization", "Bearer ") },
		"wrong scheme": func(r *http.Request) { r.Header.Set("Authorization", "Basic "+testKey) },
		"no scheme":    func(r *http.Request) { r.Header.Set("Authorization", testKey) },
		"wrong key":    func(r *http.Request) { r.Header.Set("Authorization", "Bearer wrong-"+testKey) },
		"key prefix":   func(r *http.Request) { r.Header.Set("Authorization", "Bearer "+testKey[:len(testKey)-1]) },
		"key + suffix": func(r *http.Request) { r.Header.Set("Authorization", "Bearer "+testKey+"x") },
		"extra space":  func(r *http.Request) { r.Header.Set("Authorization", "Bearer  "+testKey) },
		"two headers":  func(r *http.Request) { r.Header.Add("Authorization", "Bearer "+testKey) },
		"query string": func(r *http.Request) { r.Header.Del("Authorization"); r.URL.RawQuery = "key=" + testKey },
	} {
		t.Run(name, func(t *testing.T) {
			r := newRequest(context.Background(), fenBody(startFEN))
			set(r)
			w := serve(h, r)
			if w.Code != http.StatusUnauthorized {
				t.Fatalf("status %d, want 401", w.Code)
			}
			checkCommonHeaders(t, w)
			if !strings.HasPrefix(w.Header().Get("WWW-Authenticate"), "Bearer") {
				t.Errorf("WWW-Authenticate = %q", w.Header().Get("WWW-Authenticate"))
			}
			if msg := errorOf(t, w); msg != "unauthorized" {
				t.Errorf("error = %q", msg)
			}
		})
	}
	if calls.Load() != 0 {
		t.Fatalf("engine ran %d times for unauthenticated requests", calls.Load())
	}
	if strings.Contains(logs.String(), testKey[:12]) {
		t.Fatal("logs contain key material")
	}
}

func TestAuthSchemeIsCaseInsensitive(t *testing.T) {
	h, _ := newTestHandler(t, Config{})
	r := newRequest(context.Background(), fenBody(mateInOneFEN))
	r.Header.Set("Authorization", "bearer "+testKey)
	if w := serve(h, r); w.Code != http.StatusOK {
		t.Fatalf("status %d: %s", w.Code, w.Body.String())
	}
}

func TestFailsClosedWithoutValidKey(t *testing.T) {
	for name, key := range map[string]string{
		"unset":      "",
		"short":      "short-key",
		"31 bytes":   strings.Repeat("a", MinAPIKeyLength-1),
		"whitespace": strings.Repeat("a", 20) + " " + strings.Repeat("b", 20),
		"newline":    strings.Repeat("a", 40) + "\n",
	} {
		t.Run(name, func(t *testing.T) {
			var logs bytes.Buffer
			h := New(Config{APIKey: key, Logger: log.New(&logs, "", 0)})
			calls := countingSearch(h, engine.BestMove)
			for _, auth := range []string{"", "Bearer ", "Bearer " + key} {
				r := newRequest(context.Background(), fenBody(startFEN))
				r.Header.Set("Authorization", auth)
				w := serve(h, r)
				if w.Code != http.StatusServiceUnavailable {
					t.Fatalf("auth %q: status %d, want 503", auth, w.Code)
				}
				if msg := errorOf(t, w); msg != "service unavailable" {
					t.Fatalf("error = %q", msg)
				}
			}
			if calls.Load() != 0 {
				t.Fatal("engine ran without a configured key")
			}
			if !strings.Contains(logs.String(), APIKeyEnv) {
				t.Fatalf("misconfiguration not logged: %q", logs.String())
			}
			if key != "" && strings.Contains(logs.String(), strings.TrimSpace(key)) {
				t.Fatal("log contains the configured key")
			}
		})
	}
}

func TestNewFromEnv(t *testing.T) {
	t.Setenv(APIKeyEnv, testKey)
	h := NewFromEnv()
	h.logger = log.New(&bytes.Buffer{}, "", 0)
	if w := serve(h, newRequest(context.Background(), fenBody(mateInOneFEN))); w.Code != http.StatusOK {
		t.Fatalf("status %d: %s", w.Code, w.Body.String())
	}

	t.Setenv(APIKeyEnv, "")
	h = NewFromEnv()
	if w := serve(h, newRequest(context.Background(), fenBody(mateInOneFEN))); w.Code != http.StatusServiceUnavailable {
		t.Fatalf("status %d", w.Code)
	}
}

// ---------------------------------------------------------------------------
// Request shape.

func TestMethodNotAllowed(t *testing.T) {
	h, _ := newTestHandler(t, Config{})
	for _, m := range []string{http.MethodGet, http.MethodHead, http.MethodPut, http.MethodDelete, http.MethodOptions} {
		r := newRequest(context.Background(), fenBody(startFEN))
		r.Method = m
		r.Header.Set("Origin", "https://example.com")
		r.Header.Set("Access-Control-Request-Method", "POST")
		w := serve(h, r)
		if w.Code != http.StatusMethodNotAllowed || w.Header().Get("Allow") != "POST" {
			t.Errorf("%s: status %d Allow %q", m, w.Code, w.Header().Get("Allow"))
		}
		checkCommonHeaders(t, w)
	}
}

func TestContentType(t *testing.T) {
	h, _ := newTestHandler(t, Config{})
	for _, ct := range []string{"", "text/plain", "application/x-www-form-urlencoded", "application/json; charset=latin1", "application/jsonx", "application/json; foo=bar"} {
		r := newRequest(context.Background(), fenBody(startFEN))
		r.Header.Set("Content-Type", ct)
		if w := serve(h, r); w.Code != http.StatusUnsupportedMediaType {
			t.Errorf("Content-Type %q: status %d, want 415", ct, w.Code)
		}
	}
}

func TestBodyValidation(t *testing.T) {
	h, _ := newTestHandler(t, Config{})
	calls := countingSearch(h, engine.BestMove)
	for name, body := range map[string]string{
		"empty":           "",
		"not json":        "fen=abc",
		"null":            "null",
		"array":           `["` + startFEN + `"]`,
		"string":          `"` + startFEN + `"`,
		"empty object":    `{}`,
		"fen null":        `{"fen":null}`,
		"fen number":      `{"fen":1}`,
		"fen object":      `{"fen":{}}`,
		"wrong case key":  `{"FEN":"` + startFEN + `"}`,
		"extra field":     `{"fen":"` + startFEN + `","depth":9}`,
		"trailing object": `{"fen":"` + startFEN + `"}{}`,
		"trailing junk":   `{"fen":"` + startFEN + `"} x`,
		"truncated":       `{"fen":"` + startFEN,
	} {
		t.Run(name, func(t *testing.T) {
			w := serve(h, newRequest(context.Background(), body))
			if w.Code != http.StatusBadRequest {
				t.Fatalf("status %d, want 400: %s", w.Code, w.Body.String())
			}
			checkCommonHeaders(t, w)
			if msg := errorOf(t, w); !strings.Contains(msg, `{"fen":`) {
				t.Errorf("error = %q", msg)
			}
		})
	}
	if calls.Load() != 0 {
		t.Fatalf("engine ran %d times for malformed bodies", calls.Load())
	}
}

func TestBodyTooLarge(t *testing.T) {
	h, _ := newTestHandler(t, Config{})
	body := `{"fen":"` + strings.Repeat("8", MaxBodyBytes) + `"}`
	w := serve(h, newRequest(context.Background(), body))
	if w.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("status %d, want 413", w.Code)
	}
	checkCommonHeaders(t, w)
}

func TestInvalidFEN(t *testing.T) {
	h, _ := newTestHandler(t, Config{})
	for name, fen := range map[string]string{
		"empty":             "",
		"garbage":           "hello",
		"too long":          startFEN + strings.Repeat(" ", 200),
		"missing fields":    "rnbqkbnr/pppppppp/8/8/8/8/PPPPPPPP/RNBQKBNR w KQkq -",
		"no kings":          "8/8/8/8/8/8/8/8 w - - 0 1",
		"bad side":          "4k3/8/8/8/8/8/8/4K3 x - - 0 1",
		"opponent in check": "4k3/8/8/8/8/8/4R3/4K3 w - - 0 1",
		"bad castling":      "4k3/8/8/8/8/8/8/4K3 w K - 0 1",
		"bad en passant":    "4k3/8/8/8/8/8/8/4K3 w - e6 0 1",
		"double space":      "4k3/8/8/8/8/8/8/4K3  w - - 0 1",
		"script":            "<script>alert(1)</script> w - - 0 1",
	} {
		t.Run(name, func(t *testing.T) {
			w := serve(h, newRequest(context.Background(), fenBody(fen)))
			if w.Code != http.StatusBadRequest {
				t.Fatalf("status %d, want 400: %s", w.Code, w.Body.String())
			}
			msg := errorOf(t, w)
			if !strings.HasPrefix(msg, "invalid FEN") || strings.Contains(msg, "popebot:") {
				t.Errorf("error = %q", msg)
			}
			if strings.Contains(msg, "<script>") {
				t.Errorf("error echoes input: %q", msg)
			}
		})
	}
}

func TestNoLegalMoves(t *testing.T) {
	h, _ := newTestHandler(t, Config{})
	for name, fen := range map[string]string{"checkmate": checkmateFEN, "stalemate": stalemateFEN} {
		t.Run(name, func(t *testing.T) {
			w := serve(h, newRequest(context.Background(), fenBody(fen)))
			if w.Code != http.StatusUnprocessableEntity {
				t.Fatalf("status %d, want 422: %s", w.Code, w.Body.String())
			}
			if msg := errorOf(t, w); !strings.HasPrefix(msg, "no legal moves") {
				t.Errorf("error = %q", msg)
			}
		})
	}
}

// ---------------------------------------------------------------------------
// Limits, cancellation and engine errors.

func TestNodeBudgetExceeded(t *testing.T) {
	h, _ := newTestHandler(t, Config{MaxNodes: 500})
	w := serve(h, newRequest(context.Background(), fenBody(startFEN)))
	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("status %d, want 503: %s", w.Code, w.Body.String())
	}
	if msg := errorOf(t, w); msg != "search limit exceeded for this position" {
		t.Errorf("error = %q", msg)
	}
}

func TestTimeout(t *testing.T) {
	h, _ := newTestHandler(t, Config{Timeout: time.Nanosecond})
	w := serve(h, newRequest(context.Background(), fenBody(kiwipeteFEN)))
	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("status %d, want 503: %s", w.Code, w.Body.String())
	}
	if msg := errorOf(t, w); msg != "search limit exceeded for this position" {
		t.Errorf("error = %q", msg)
	}
}

func TestClientCancelledBeforeSearch(t *testing.T) {
	h, _ := newTestHandler(t, Config{})
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	w := serve(h, newRequest(ctx, fenBody(startFEN)))
	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("status %d, want 503", w.Code)
	}
}

// A real search is aborted promptly when the client goes away mid-search,
// and the concurrency slot is released afterwards.
func TestClientCancelledMidSearch(t *testing.T) {
	h, _ := newTestHandler(t, Config{MaxConcurrent: 1, MaxNodes: 1 << 40, Timeout: time.Minute})
	started := make(chan struct{})
	countingSearch(h, func(ctx context.Context, fen string, l engine.Limits) (engine.Result, error) {
		close(started)
		return engine.BestMove(ctx, fen, engine.Limits{Depth: engine.MaxSearchDepth, MaxNodes: l.MaxNodes})
	})

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan *httptest.ResponseRecorder)
	go func() { done <- serve(h, newRequest(ctx, fenBody(kiwipeteFEN))) }()
	<-started
	time.Sleep(20 * time.Millisecond)
	cancel()

	select {
	case w := <-done:
		if w.Code != http.StatusServiceUnavailable {
			t.Fatalf("status %d, want 503: %s", w.Code, w.Body.String())
		}
		if msg := errorOf(t, w); msg != "request cancelled" {
			t.Fatalf("error = %q", msg)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("search did not stop after cancellation")
	}

	h.search = engine.BestMove
	if w := serve(h, newRequest(context.Background(), fenBody(mateInOneFEN))); w.Code != http.StatusOK {
		t.Fatalf("slot not released: status %d", w.Code)
	}
}

func TestEngineInternalErrors(t *testing.T) {
	for name, fn := range map[string]searchFunc{
		"internal error": func(context.Context, string, engine.Limits) (engine.Result, error) {
			return engine.Result{}, errors.Join(engine.ErrInternal, errors.New("detail"))
		},
		"unexpected error": func(context.Context, string, engine.Limits) (engine.Result, error) {
			return engine.Result{}, errors.New("boom")
		},
		"panic": func(context.Context, string, engine.Limits) (engine.Result, error) {
			panic("kaboom")
		},
	} {
		t.Run(name, func(t *testing.T) {
			h, logs := newTestHandler(t, Config{MaxConcurrent: 1})
			h.search = fn
			w := serve(h, newRequest(context.Background(), fenBody(startFEN)))
			if w.Code != http.StatusInternalServerError {
				t.Fatalf("status %d, want 500", w.Code)
			}
			checkCommonHeaders(t, w)
			if msg := errorOf(t, w); msg != "internal error" {
				t.Errorf("error = %q (must not leak details)", msg)
			}
			if strings.Contains(logs.String(), testKey) {
				t.Error("logs contain the API key")
			}
			// The slot must have been released.
			h.search = engine.BestMove
			if w := serve(h, newRequest(context.Background(), fenBody(mateInOneFEN))); w.Code != http.StatusOK {
				t.Fatalf("slot leaked: status %d", w.Code)
			}
		})
	}
}

// ---------------------------------------------------------------------------
// Concurrency limit.

func TestBusyWhenAllSlotsTaken(t *testing.T) {
	h, _ := newTestHandler(t, Config{MaxConcurrent: 1, QueueWait: 20 * time.Millisecond})
	release := make(chan struct{})
	entered := make(chan struct{}, 1)
	h.search = func(ctx context.Context, fen string, l engine.Limits) (engine.Result, error) {
		entered <- struct{}{}
		<-release
		return engine.Result{Move: "e2e4"}, nil
	}

	first := make(chan *httptest.ResponseRecorder)
	go func() { first <- serve(h, newRequest(context.Background(), fenBody(startFEN))) }()
	<-entered

	w := serve(h, newRequest(context.Background(), fenBody(startFEN)))
	if w.Code != http.StatusServiceUnavailable || w.Header().Get("Retry-After") == "" {
		t.Fatalf("second request: status %d Retry-After %q", w.Code, w.Header().Get("Retry-After"))
	}
	if msg := errorOf(t, w); !strings.Contains(msg, "busy") {
		t.Errorf("error = %q", msg)
	}

	close(release)
	if w := <-first; w.Code != http.StatusOK {
		t.Fatalf("first request: status %d", w.Code)
	}
	if w := serve(h, newRequest(context.Background(), fenBody(startFEN))); w.Code != http.StatusOK {
		t.Fatalf("after release: status %d", w.Code)
	}
}

// Real concurrent depth-4 searches all succeed, never exceed the limit, and
// match the sequential results (run with -race).
func TestConcurrentRealSearches(t *testing.T) {
	if testing.Short() {
		t.Skip("depth-4 searches skipped in -short mode")
	}
	const limit = 2
	h, _ := newTestHandler(t, Config{MaxConcurrent: limit, QueueWait: time.Minute, Timeout: 2 * time.Minute})

	fens := []string{startFEN, afterE4FEN, mateInOneFEN, blackWinsQ}
	want := make([]string, len(fens))
	for i, fen := range fens {
		w := serve(h, newRequest(context.Background(), fenBody(fen)))
		if w.Code != http.StatusOK {
			t.Fatalf("sequential %d: %d %s", i, w.Code, w.Body.String())
		}
		want[i] = w.Body.String()
	}

	var inFlight, peak atomic.Int32
	h.search = func(ctx context.Context, fen string, l engine.Limits) (engine.Result, error) {
		n := inFlight.Add(1)
		for {
			p := peak.Load()
			if n <= p || peak.CompareAndSwap(p, n) {
				break
			}
		}
		defer inFlight.Add(-1)
		return engine.BestMove(ctx, fen, l)
	}

	var wg sync.WaitGroup
	got := make([]*httptest.ResponseRecorder, len(fens)*2)
	for i := range got {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			got[i] = serve(h, newRequest(context.Background(), fenBody(fens[i%len(fens)])))
		}(i)
	}
	wg.Wait()

	for i, w := range got {
		if w.Code != http.StatusOK || w.Body.String() != want[i%len(fens)] {
			t.Errorf("request %d: %d %s, want %s", i, w.Code, w.Body.String(), want[i%len(fens)])
		}
	}
	if p := peak.Load(); p > limit {
		t.Fatalf("peak concurrent searches = %d, limit %d", p, limit)
	}
}
