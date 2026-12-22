package engine

import (
	"context"
	"fmt"
	"math"
)

// MaxPly bounds the distance from the root the search may reach (check
// extensions and quiescence included). It also sizes the killer-move table.
const MaxPly = 64

// ctxPollInterval is how many nodes are searched between context checks.
// Must be a power of two.
const ctxPollInterval = 1024

// searchHeuristics holds the move-ordering state that the original engine kept
// in package-level arrays. It now lives in each searcher so concurrent or
// consecutive searches never share or inherit it.
//
// https://www.chessprogramming.org/Killer_Heuristic
// https://www.chessprogramming.org/History_Heuristic
// https://www.chessprogramming.org/Relative_History_Heuristic
type searchHeuristics struct {
	killerMoves  [2][MaxPly]EncodedMove
	historyMoves [12][64]int
}

// searcher is the per-search state: heuristics, node count and stop budget.
type searcher struct {
	searchHeuristics

	ctx      context.Context
	nodes    Nodes
	maxNodes Nodes // 0 = unlimited
	stopErr  error // non-nil once the search has been aborted
}

func newSearcher(ctx context.Context, maxNodes Nodes) *searcher {
	if ctx == nil {
		ctx = context.Background()
	}
	return &searcher{ctx: ctx, maxNodes: maxNodes}
}

// countNode increments the node counter and reports whether the search must
// stop (budget exhausted or context done). Once stopped, it stays stopped.
func (s *searcher) countNode() bool {
	s.nodes++
	if s.stopErr != nil {
		return true
	}
	if s.maxNodes > 0 && s.nodes > s.maxNodes {
		s.stopErr = ErrNodeLimit
		return true
	}
	if s.nodes&(ctxPollInterval-1) == 0 {
		if err := s.ctx.Err(); err != nil {
			s.stopErr = err
			return true
		}
	}
	return false
}

// Search is the original UCI entry point: fixed-depth search that prints
// "bestmove ..." to stdout. It is used by UciLoop only; library callers should
// use BestMove, which never writes output.
func (bs *BoardState) Search(depth int) {
	s := newSearcher(context.Background(), 0)
	ply := 0
	_, bestMove := s.negamax(bs, depth, math.MinInt32, math.MaxInt32, &ply)

	fmt.Printf("bestmove %s\n", bestMove.toUciMove())
	// fmt.Printf("Nodes: %d\n", s.nodes)
}

func (s *searcher) negamax(
	bs *BoardState, depth, alpha, beta int, ply *int,
) (int, EncodedMove) {
	if depth == 0 {
		return s.quiescense(bs, alpha, beta, ply), NoMove
	}

	if s.countNode() {
		return 0, NoMove
	}

	// Safety bound: never index the killer table past MaxPly.
	if *ply >= MaxPly {
		return bs.Evaluate(), NoMove
	}

	var bestMove EncodedMove
	originalAlpha := alpha

	legalMoves := 0

	moves := GenerateAllMoves(bs)
	moves.sortMoves(bs, ply, &s.searchHeuristics)

	isInCheck := bs.isKingInCheck()

	// Check extension
	if isInCheck {
		depth++
	}

	for i, move := range moves.MoveList {
		if move == NoMove {
			continue
		}

		copyBs := bs.copy()
		*ply++

		// Ensure move is legal
		if !bs.MakeMove(move, AllMoves) {
			*ply--
			continue
		}

		legalMoves++

		score, _ := s.negamax(bs, depth-1, -beta, -alpha, ply)
		score = -score
		*ply--
		bs.restore(copyBs)

		if s.stopErr != nil {
			return 0, NoMove
		}

		if score >= beta {
			// Store killer moves
			s.killerMoves[1][*ply] = s.killerMoves[0][*ply]
			s.killerMoves[0][*ply] = moves.MoveList[i]

			return beta, NoMove
		}

		if score > alpha {
			// Store history moves
			s.historyMoves[move.getPiece()][move.getTargetSquare()] += depth

			alpha = score
			if *ply == 0 {
				bestMove = move
			}
		}
	}

	// Checkmate or Stalemate
	if legalMoves == 0 {
		if isInCheck {
			// Checkmate score
			return math.MinInt32 + 1000 + *ply, NoMove
		} else {
			// Stalemate score
			return 0, NoMove
		}
	}

	if originalAlpha != alpha {
		return alpha, bestMove
	}

	return alpha, NoMove
}

func (s *searcher) quiescense(bs *BoardState, alpha, beta int, ply *int) int {
	if s.countNode() {
		return 0
	}
	evaluation := bs.Evaluate()

	if evaluation >= beta {
		return beta
	}

	if evaluation > alpha {
		alpha = evaluation
	}

	// Safety bound: never index the killer table past MaxPly.
	if *ply >= MaxPly {
		return alpha
	}

	moves := GenerateAllMoves(bs)
	moves.sortMoves(bs, ply, &s.searchHeuristics)

	for _, move := range moves.MoveList {
		if move == NoMove {
			continue
		}

		copyBs := bs.copy()
		*ply++

		// Ensure move is legal
		if !bs.MakeMove(move, CaptureMoves) {
			*ply--
			continue
		}

		score := -s.quiescense(bs, -beta, -alpha, ply)
		bs.restore(copyBs)
		*ply--

		if s.stopErr != nil {
			return 0
		}

		if score >= beta {
			return beta
		}

		if score > alpha {
			alpha = score
		}
	}

	return alpha
}

func (bs *BoardState) Evaluate() int {
	score := 0
	isEnd := bs.IsEndgame()

	for piece := P; piece <= k; piece++ {
		pieceColor := piece / 6
		pieceType := piece % 6
		bb := bs.Position.Pieces[pieceColor][pieceType]

		for bb != 0 {
			square := bb.GetLsbIndex()

			score += getMaterialScore(piece, isEnd)
			score += getPsqtScore(piece, square, isEnd)

			bb.PopBit(square)
		}
	}

	multiplier := 1
	if bs.Turn == Black {
		multiplier = -1
	}

	return score * multiplier
}

func getMaterialScore(piece uint8, isEndgame bool) int {
	if isEndgame {
		return egMaterialScore[piece]
	}

	return mgMaterialScore[piece]
}

func getPsqtScore(piece, square uint8, isEndgame bool) int {
	if isEndgame {

		switch piece {
		case P:
			return egPawnTable[mirrorScore[square]]
		case N:
			return egKnightTable[mirrorScore[square]]
		case B:
			return egBishopTable[mirrorScore[square]]
		case R:
			return egRookTable[mirrorScore[square]]
		case Q:
			return egQueenTable[mirrorScore[square]]
		case K:
			return egKingTable[mirrorScore[square]]
		case p:
			return -egPawnTable[square]
		case n:
			return -egKnightTable[square]
		case b:
			return -egBishopTable[square]
		case r:
			return -egRookTable[square]
		case q:
			return -egQueenTable[square]
		case k:
			return -egKingTable[square]
		}

	} else {

		switch piece {
		case P:
			return mgPawnTable[mirrorScore[square]]
		case N:
			return mgKnightTable[mirrorScore[square]]
		case B:
			return mgBishopTable[mirrorScore[square]]
		case R:
			return mgRookTable[mirrorScore[square]]
		case Q:
			return mgQueenTable[mirrorScore[square]]
		case K:
			return mgKingTable[mirrorScore[square]]
		case p:
			return -mgPawnTable[square]
		case n:
			return -mgKnightTable[square]
		case b:
			return -mgBishopTable[square]
		case r:
			return -mgRookTable[square]
		case q:
			return -mgQueenTable[square]
		case k:
			return -mgKingTable[square]
		}
	}

	return 0
}
