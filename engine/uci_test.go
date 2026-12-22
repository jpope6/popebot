package engine

import (
	"context"
	"io"
	"os"
	"regexp"
	"slices"
	"testing"
)

// captureStdout runs f with os.Stdout redirected and returns what it printed.
func captureStdout(t *testing.T, f func()) string {
	t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	old := os.Stdout
	os.Stdout = w
	defer func() { os.Stdout = old }()
	f()
	w.Close()
	out, err := io.ReadAll(r)
	if err != nil {
		t.Fatal(err)
	}
	return string(out)
}

var bestmoveLine = regexp.MustCompile(`^bestmove ([a-h][1-8][a-h][1-8][qrbn]?)\n$`)

func uciBestMove(t *testing.T, bs *BoardState, goCmd string) string {
	t.Helper()
	out := captureStdout(t, func() { ParseGo(bs, goCmd) })
	m := bestmoveLine.FindStringSubmatch(out)
	if m == nil {
		t.Fatalf("%q printed %q, want a single bestmove line", goCmd, out)
	}
	return m[1]
}

func TestUciHandshake(t *testing.T) {
	out := captureStdout(t, UciCommand)
	if want := "id name popebot\nid author jpope6\nuciok\n"; out != want {
		t.Fatalf("UciCommand printed %q, want %q", out, want)
	}
}

// The UCI path (ParsePosition + ParseGo -> BoardState.Search) still works
// after the search refactor and leaves the GUI's board untouched.
func TestUciPositionMovesAndGo(t *testing.T) {
	ensureTables()
	var bs BoardState
	ParsePosition(&bs, "position startpos moves e2e4 e7e5")
	before := bs

	move := uciBestMove(t, &bs, "go depth 3")
	if bs != before {
		t.Fatal("search modified the UCI board state")
	}
	legal, err := LegalMovesUCI("rnbqkbnr/pppp1ppp/8/4p3/4P3/8/PPPP1PPP/RNBQKBNR w KQkq e6 0 2")
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(legal, move) {
		t.Fatalf("bestmove %s not legal (%v)", move, legal)
	}
}

func TestUciFenAndTactics(t *testing.T) {
	ensureTables()
	for fen, want := range map[string]string{
		"6k1/5ppp/8/8/8/8/5PPP/3R2K1 w - - 0 1": "d1d8",
		"3rk3/8/8/8/3Q4/8/8/4K3 b - - 0 1":      "d8d4",
	} {
		var bs BoardState
		ParsePosition(&bs, "position fen "+fen)
		if got := uciBestMove(t, &bs, "go depth 3"); got != want {
			t.Errorf("%s: bestmove %s, want %s", fen, got, want)
		}
	}
}

// UCI and the HTTP library entry point share one searcher, so they agree.
func TestUciAgreesWithBestMove(t *testing.T) {
	ensureTables()
	for _, fen := range []string{testStartFEN, kiwipeteFEN} {
		var bs BoardState
		ParsePosition(&bs, "position fen "+fen)
		uci := uciBestMove(t, &bs, "go depth 3")
		res, err := BestMove(context.Background(), fen, Limits{Depth: 3})
		if err != nil {
			t.Fatal(err)
		}
		if uci != res.Move {
			t.Errorf("%s: UCI bestmove %s, BestMove %s", fen, uci, res.Move)
		}
	}
}
