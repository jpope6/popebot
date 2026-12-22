package engine

// Library entry point used by the HTTP API (moveapi package, api/move.go).
// The UCI loop (uci.go, popebot/main.go) does not use this file; it keeps
// calling BoardState.Search, which shares the same bounded searcher.

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
	"sync"
)

// MaxSearchDepth is the deepest nominal depth BestMove accepts.
const MaxSearchDepth = 8

// maxFENLength bounds input before parsing. Legal FENs are under ~90 bytes.
const maxFENLength = 128

var (
	// ErrInvalidFEN: malformed FEN or a position the engine cannot safely search.
	ErrInvalidFEN = errors.New("popebot: invalid position")
	// ErrNoLegalMoves: side to move is checkmated or stalemated.
	ErrNoLegalMoves = errors.New("popebot: no legal moves")
	// ErrNodeLimit: the node budget ran out before the fixed-depth search finished.
	ErrNodeLimit = errors.New("popebot: node budget exhausted")
	// ErrInvalidLimits: depth outside 1..MaxSearchDepth.
	ErrInvalidLimits = errors.New("popebot: invalid search limits")
	// ErrInternal: the engine misbehaved (panic, or a move failing verification).
	ErrInternal = errors.New("popebot: internal engine error")
)

var tablesOnce sync.Once

// ensureTables builds the attack/magic lookup tables exactly once per process.
// After this they are only read, so concurrent searches may share them.
func ensureTables() { tablesOnce.Do(InitTables) }

// Limits bounds one search.
type Limits struct {
	Depth    int    // nominal depth, 1..MaxSearchDepth (check extensions and quiescence go beyond it)
	MaxNodes uint64 // abort with ErrNodeLimit after this many nodes; 0 = unlimited
}

// Result of a completed search.
type Result struct {
	Move  string // UCI long algebraic, e.g. "e2e4", "e7e8q"
	Score int    // centipawns from the side to move's point of view
	Nodes uint64
}

// BestMove runs the original Popebot negamax + quiescence search to a fixed
// depth on a freshly parsed board. Every call has its own BoardState and its
// own killer/history tables, so calls are independent and safe to run
// concurrently. The search runs on the caller's goroutine and has fully
// stopped when BestMove returns. Nothing is written to stdout/stderr.
//
// Errors: ErrInvalidFEN, ErrNoLegalMoves, ErrInvalidLimits, ErrNodeLimit,
// ErrInternal, or ctx.Err() if the context ends first.
func BestMove(ctx context.Context, fen string, limits Limits) (res Result, err error) {
	defer func() {
		if r := recover(); r != nil {
			res, err = Result{}, fmt.Errorf("%w: panic: %v", ErrInternal, r)
		}
	}()

	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return Result{}, err
	}
	if limits.Depth < 1 || limits.Depth > MaxSearchDepth {
		return Result{}, fmt.Errorf("%w: depth %d", ErrInvalidLimits, limits.Depth)
	}

	ensureTables()

	bs, err := NewBoardStateFromFEN(fen)
	if err != nil {
		return Result{}, err
	}

	legal := legalMoves(bs)
	if len(legal) == 0 {
		return Result{}, ErrNoLegalMoves
	}

	s := newSearcher(ctx, Nodes(limits.MaxNodes))
	ply := 0
	score, best := s.negamax(bs, limits.Depth, math.MinInt32, math.MaxInt32, &ply)
	if s.stopErr != nil {
		return Result{Nodes: uint64(s.nodes)}, s.stopErr
	}

	// Verify the search result with the engine's own move generator and
	// MakeMove before handing it out.
	found := false
	for _, m := range legal {
		if m == best {
			found = true
			break
		}
	}
	if !found {
		return Result{}, fmt.Errorf("%w: search returned non-legal move %#x", ErrInternal, uint64(best))
	}
	if check := bs.copy(); !check.MakeMove(best, AllMoves) {
		return Result{}, fmt.Errorf("%w: MakeMove rejected %s", ErrInternal, best.toUciMove())
	}

	return Result{Move: best.toUciMove(), Score: score, Nodes: uint64(s.nodes)}, nil
}

// LegalMovesUCI returns every legal move in the position in UCI form.
func LegalMovesUCI(fen string) ([]string, error) {
	ensureTables()
	bs, err := NewBoardStateFromFEN(fen)
	if err != nil {
		return nil, err
	}
	moves := legalMoves(bs)
	out := make([]string, len(moves))
	for i, m := range moves {
		out[i] = m.toUciMove()
	}
	return out, nil
}

// legalMoves filters the pseudo-legal move list through MakeMove.
func legalMoves(bs *BoardState) []EncodedMove {
	moves := GenerateAllMoves(bs)
	out := make([]EncodedMove, 0, moves.Count)
	for i := 0; i < moves.Count; i++ {
		trial := bs.copy()
		if trial.MakeMove(moves.MoveList[i], AllMoves) {
			out = append(out, moves.MoveList[i])
		}
	}
	return out
}

// NewBoardStateFromFEN validates fen strictly and returns a new BoardState.
// The original InitBoardState trusts its input (it can index out of range or
// build boards that later panic), so everything it relies on is checked here
// first. Tables must be initialised (ensureTables) before calling.
func NewBoardStateFromFEN(fen string) (*BoardState, error) {
	bad := func(why string) (*BoardState, error) {
		return nil, fmt.Errorf("%w: %s", ErrInvalidFEN, why)
	}

	if len(fen) == 0 || len(fen) > maxFENLength {
		return bad("length")
	}
	fields := strings.Split(fen, " ")
	if len(fields) != 6 {
		return bad("expected 6 fields separated by single spaces")
	}
	for _, f := range fields {
		if f == "" || strings.ContainsAny(f, "\t\r\n\v\f") {
			return bad("expected 6 fields separated by single spaces")
		}
	}

	// board[sq] uses the engine's square numbering: a1 = 0 ... h8 = 63.
	var board [64]byte
	ranks := strings.Split(fields[0], "/")
	if len(ranks) != 8 {
		return bad("expected 8 ranks")
	}
	for i, rank := range ranks {
		r := 7 - i
		file := 0
		for j := 0; j < len(rank); j++ {
			c := rank[j]
			switch {
			case c >= '1' && c <= '8':
				file += int(c - '0')
			case strings.IndexByte("PNBRQKpnbrqk", c) >= 0:
				if file >= 8 {
					return bad("rank too long")
				}
				board[r*8+file] = c
				file++
			default:
				return bad("bad board character")
			}
			if file > 8 {
				return bad("rank too long")
			}
		}
		if file != 8 {
			return bad("rank does not have 8 squares")
		}
	}

	// Piece counts: one king each, no back-rank pawns, material reachable
	// by promotion (keeps the fixed-size move list from overflowing).
	var count [128]int
	for sq, c := range board {
		if c == 0 {
			continue
		}
		count[c]++
		if (c == 'P' || c == 'p') && (sq < 8 || sq >= 56) {
			return bad("pawn on first or last rank")
		}
	}
	if count['K'] != 1 || count['k'] != 1 {
		return bad("each side needs exactly one king")
	}
	for _, side := range []string{"PNBRQK", "pnbrqk"} {
		pawns := count[side[0]]
		total := 0
		for i := 0; i < len(side); i++ {
			total += count[side[i]]
		}
		extra := max(0, count[side[1]]-2) + max(0, count[side[2]]-2) +
			max(0, count[side[3]]-2) + max(0, count[side[4]]-1)
		if pawns > 8 || total > 16 || extra > 8-pawns {
			return bad("impossible material")
		}
	}

	turn := fields[1]
	if turn != "w" && turn != "b" {
		return bad("side to move")
	}

	castling := fields[2]
	if castling != "-" {
		if len(castling) > 4 {
			return bad("castling field")
		}
		seen := map[rune]bool{}
		for _, c := range castling {
			if seen[c] {
				return bad("castling field")
			}
			seen[c] = true
			var kingSq, rookSq int
			var king, rook byte
			switch c {
			case 'K':
				kingSq, rookSq, king, rook = E1, H1, 'K', 'R'
			case 'Q':
				kingSq, rookSq, king, rook = E1, A1, 'K', 'R'
			case 'k':
				kingSq, rookSq, king, rook = E8, H8, 'k', 'r'
			case 'q':
				kingSq, rookSq, king, rook = E8, A8, 'k', 'r'
			default:
				return bad("castling field")
			}
			if board[kingSq] != king || board[rookSq] != rook {
				return bad("castling right without king and rook on home squares")
			}
		}
	}

	ep := fields[3]
	if ep != "-" {
		if len(ep) != 2 || ep[0] < 'a' || ep[0] > 'h' {
			return bad("en passant field")
		}
		sq := int(ep[1]-'1')*8 + int(ep[0]-'a')
		switch {
		case turn == "w" && ep[1] == '6':
			// Black just played x7-x5.
			if board[sq] != 0 || board[sq+8] != 0 || board[sq-8] != 'p' {
				return bad("inconsistent en passant square")
			}
		case turn == "b" && ep[1] == '3':
			// White just played x2-x4.
			if board[sq] != 0 || board[sq-8] != 0 || board[sq+8] != 'P' {
				return bad("inconsistent en passant square")
			}
		default:
			return bad("en passant square on wrong rank")
		}
	}

	for _, f := range fields[4:] {
		n, err := strconv.Atoi(f)
		if err != nil || n < 0 || n > 65535 || f != strconv.Itoa(n) {
			return bad("move counters")
		}
	}

	bs := &BoardState{}
	bs.InitBoardState(strings.Join(fields, " "))

	// The side that just moved must not be in check (that would let the
	// search "capture" a king and corrupt the board).
	other := bs.copy()
	other.Turn ^= 1
	if other.isKingInCheck() {
		return bad("side not to move is in check")
	}

	return bs, nil
}
