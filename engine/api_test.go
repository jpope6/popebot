package engine

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

const (
	testStartFEN = "rnbqkbnr/pppppppp/8/8/8/8/PPPPPPPP/RNBQKBNR w KQkq - 0 1"
	kiwipeteFEN  = "r3k2r/p1ppqpb1/bn2pnp1/3PN3/1p2P3/2N2Q1p/PPPBBPPP/R3K2R w KQkq - 0 1"
)

func mustBest(t *testing.T, fen string, depth int) Result {
	t.Helper()
	res, err := BestMove(context.Background(), fen, Limits{Depth: depth, MaxNodes: 20_000_000})
	if err != nil {
		t.Fatalf("BestMove(%q, depth %d): %v", fen, depth, err)
	}
	legal, err := LegalMovesUCI(fen)
	if err != nil {
		t.Fatalf("LegalMovesUCI(%q): %v", fen, err)
	}
	if !slices.Contains(legal, res.Move) {
		t.Fatalf("BestMove(%q) = %q, not in legal moves %v", fen, res.Move, legal)
	}
	if res.Nodes == 0 {
		t.Fatalf("BestMove(%q) reported 0 nodes", fen)
	}
	return res
}

// Move generator sanity against published perft counts.
func TestPerft(t *testing.T) {
	ensureTables()
	for _, tc := range []struct {
		fen   string
		depth int
		want  Nodes
	}{
		{testStartFEN, 3, 8902},
		{kiwipeteFEN, 2, 2039},
	} {
		bs, err := NewBoardStateFromFEN(tc.fen)
		if err != nil {
			t.Fatal(err)
		}
		var nodes Nodes
		PerftDriver(bs, tc.depth, &nodes)
		if nodes != tc.want {
			t.Errorf("perft(%q, %d) = %d, want %d", tc.fen, tc.depth, nodes, tc.want)
		}
	}
}

func TestBestMoveTactics(t *testing.T) {
	for name, tc := range map[string]struct {
		fen   string
		depth int
		want  string
	}{
		"back-rank mate in one": {"6k1/5ppp/8/8/8/8/5PPP/3R2K1 w - - 0 1", 3, "d1d8"},
		"win hanging queen":     {"4k3/8/8/3q4/8/8/8/3RK3 w - - 0 1", 2, "d1d5"},
		"promote to queen":      {"8/4P3/8/8/8/8/k7/7K w - - 0 1", 2, "e7e8q"},
		"black captures queen":  {"3rk3/8/8/8/3Q4/8/8/4K3 b - - 0 1", 2, "d8d4"},
	} {
		t.Run(name, func(t *testing.T) {
			if got := mustBest(t, tc.fen, tc.depth).Move; got != tc.want {
				t.Errorf("got %q, want %q", got, tc.want)
			}
		})
	}
}

// The production depth from the opening position completes and is legal.
func TestBestMoveStartPositionProductionDepth(t *testing.T) {
	if testing.Short() {
		t.Skip("depth-4 search skipped in -short mode")
	}
	start := time.Now()
	res := mustBest(t, testStartFEN, 4)
	t.Logf("startpos depth 4: %s score=%d nodes=%d in %v", res.Move, res.Score, res.Nodes, time.Since(start))
	res = mustBest(t, kiwipeteFEN, 4)
	t.Logf("kiwipete depth 4: %s score=%d nodes=%d in %v", res.Move, res.Score, res.Nodes, time.Since(start))
}

func TestBestMoveNoLegalMoves(t *testing.T) {
	for name, fen := range map[string]string{
		"checkmate": "rnb1kbnr/pppp1ppp/8/4p3/6Pq/5P2/PPPPP2P/RNBQKBNR w KQkq - 1 3",
		"stalemate": "7k/5Q2/6K1/8/8/8/8/8 b - - 0 1",
	} {
		t.Run(name, func(t *testing.T) {
			_, err := BestMove(context.Background(), fen, Limits{Depth: 3})
			if !errors.Is(err, ErrNoLegalMoves) {
				t.Fatalf("err = %v, want ErrNoLegalMoves", err)
			}
		})
	}
}

func TestBestMoveRejectsInvalidPositions(t *testing.T) {
	for name, fen := range map[string]string{
		"empty":               "",
		"too few fields":      "rnbqkbnr/pppppppp/8/8/8/8/PPPPPPPP/RNBQKBNR w KQkq -",
		"seven ranks":         "rnbqkbnr/pppppppp/8/8/8/PPPPPPPP/RNBQKBNR w KQkq - 0 1",
		"short rank":          "rnbqkbnr/ppppppp/8/8/8/8/PPPPPPPP/RNBQKBNR w KQkq - 0 1",
		"bad char":            "rnbqkbnr/pppppppp/8/8/8/8/PPPPPPPP/RNBQKBNX w KQkq - 0 1",
		"no black king":       "8/8/8/8/8/8/8/4K3 w - - 0 1",
		"two white kings":     "4k3/8/8/8/8/8/8/3KK3 w - - 0 1",
		"pawn on last rank":   "P3k3/8/8/8/8/8/8/4K3 w - - 0 1",
		"bad side":            "4k3/8/8/8/8/8/8/4K3 x - - 0 1",
		"opponent in check":   "4k3/8/8/8/8/8/4R3/4K3 w - - 0 1",
		"castle without rook": "4k3/8/8/8/8/8/8/4K3 w K - 0 1",
		"duplicate castle":    "r3k2r/8/8/8/8/8/8/R3K2R w KK - 0 1",
		"ep wrong rank":       "4k3/8/8/8/8/8/8/4K3 w - e3 0 1",
		"ep without pawn":     "4k3/8/8/8/8/8/8/4K3 w - e6 0 1",
		"bad halfmove":        "4k3/8/8/8/8/8/8/4K3 w - - x 1",
		"signed halfmove":     "4k3/8/8/8/8/8/8/4K3 w - - +1 1",
		"leading zero":        "4k3/8/8/8/8/8/8/4K3 w - - 00 1",
		"double space":        "4k3/8/8/8/8/8/8/4K3  w - - 0 1",
		"tab separator":       "4k3/8/8/8/8/8/8/4K3\tw - - 0 1",
		"trailing space":      "4k3/8/8/8/8/8/8/4K3 w - - 0 1 ",
		"too long":            "4k3/8/8/8/8/8/8/4K3 w - - 0 1" + strings.Repeat("0", 120),
		"nine queens":         "4k3/8/8/8/8/QQQQQQQQ/QQ6/4K3 w - - 0 1",
	} {
		t.Run(name, func(t *testing.T) {
			_, err := BestMove(context.Background(), fen, Limits{Depth: 2})
			if !errors.Is(err, ErrInvalidFEN) {
				t.Fatalf("err = %v, want ErrInvalidFEN", err)
			}
		})
	}
}

func TestBestMoveAcceptsValidEnPassantAndCastling(t *testing.T) {
	mustBest(t, "rnbqkbnr/ppp1p1pp/8/3pPp2/8/8/PPPP1PPP/RNBQKBNR w KQkq f6 0 3", 2)
	legal, err := LegalMovesUCI("rnbqkbnr/ppp1p1pp/8/3pPp2/8/8/PPPP1PPP/RNBQKBNR w KQkq f6 0 3")
	if err != nil || !slices.Contains(legal, "e5f6") {
		t.Fatalf("en passant e5f6 missing: %v %v", legal, err)
	}
	legal, err = LegalMovesUCI(kiwipeteFEN)
	if err != nil || !slices.Contains(legal, "e1g1") || !slices.Contains(legal, "e1c1") {
		t.Fatalf("castling moves missing: %v %v", legal, err)
	}
}

func TestBestMoveLimits(t *testing.T) {
	for _, d := range []int{0, -1, MaxSearchDepth + 1} {
		if _, err := BestMove(context.Background(), testStartFEN, Limits{Depth: d}); !errors.Is(err, ErrInvalidLimits) {
			t.Errorf("depth %d: err = %v, want ErrInvalidLimits", d, err)
		}
	}

	res, err := BestMove(context.Background(), testStartFEN, Limits{Depth: 4, MaxNodes: 500})
	if !errors.Is(err, ErrNodeLimit) {
		t.Fatalf("err = %v, want ErrNodeLimit", err)
	}
	if res.Move != "" {
		t.Fatalf("aborted search returned move %q", res.Move)
	}
}

// countdownCtx reports Canceled after its Err method has been called n times,
// cancelling deterministically part-way through a search.
type countdownCtx struct {
	context.Context
	n atomic.Int32
}

func (c *countdownCtx) Err() error {
	if c.n.Add(-1) < 0 {
		return context.Canceled
	}
	return nil
}

func TestBestMoveContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := BestMove(ctx, testStartFEN, Limits{Depth: 2}); !errors.Is(err, context.Canceled) {
		t.Fatalf("pre-cancelled: err = %v", err)
	}

	past, cancel2 := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancel2()
	if _, err := BestMove(past, testStartFEN, Limits{Depth: 2}); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expired deadline: err = %v", err)
	}

	// Cancelled mid-search (after ~2 polls) must abort, not return a move.
	mid := &countdownCtx{Context: context.Background()}
	mid.n.Store(3)
	res, err := BestMove(mid, testStartFEN, Limits{Depth: 6})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("mid-search cancel: err = %v", err)
	}
	if res.Move != "" || res.Nodes == 0 || res.Nodes > 10*ctxPollInterval {
		t.Fatalf("mid-search cancel: res = %+v", res)
	}
}

// Killer/history state must not leak between searches: repeating a search
// after an unrelated one gives the identical move, score and node count.
func TestSearchesAreIsolated(t *testing.T) {
	a1 := mustBest(t, kiwipeteFEN, 3)
	mustBest(t, testStartFEN, 3)
	_, _ = BestMove(context.Background(), kiwipeteFEN, Limits{Depth: 4, MaxNodes: 1000}) // aborted search
	a2 := mustBest(t, kiwipeteFEN, 3)
	if a1 != a2 {
		t.Fatalf("repeat search differs: %+v vs %+v", a1, a2)
	}
}

// Concurrent searches share only read-only tables (run with -race).
func TestConcurrentSearches(t *testing.T) {
	fens := []string{
		testStartFEN,
		kiwipeteFEN,
		"6k1/5ppp/8/8/8/8/5PPP/3R2K1 w - - 0 1",
		"3rk3/8/8/8/3Q4/8/8/4K3 b - - 0 1",
	}
	want := make([]Result, len(fens))
	for i, fen := range fens {
		want[i] = mustBest(t, fen, 3)
	}

	var wg sync.WaitGroup
	got := make([]Result, len(fens)*2)
	errs := make([]error, len(fens)*2)
	for i := range got {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			got[i], errs[i] = BestMove(context.Background(), fens[i%len(fens)], Limits{Depth: 3})
		}(i)
	}
	wg.Wait()
	for i := range got {
		if errs[i] != nil || got[i] != want[i%len(fens)] {
			t.Errorf("concurrent search %d: got %+v, %v; want %+v", i, got[i], errs[i], want[i%len(fens)])
		}
	}
}

// Searching must not mutate the caller-visible position it was built from.
func TestSearchRestoresBoard(t *testing.T) {
	ensureTables()
	bs, err := NewBoardStateFromFEN(kiwipeteFEN)
	if err != nil {
		t.Fatal(err)
	}
	before := *bs
	s := newSearcher(context.Background(), 0)
	ply := 0
	s.negamax(bs, 3, -1<<31, 1<<31-1, &ply)
	if *bs != before || ply != 0 {
		t.Fatalf("board or ply not restored after search (ply=%d)", ply)
	}
}
