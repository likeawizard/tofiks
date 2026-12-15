package search

import (
	"fmt"
	"math"
	"strings"
	"sync"

	"github.com/likeawizard/tofiks/pkg/board"
	"github.com/likeawizard/tofiks/pkg/book"
	"github.com/likeawizard/tofiks/pkg/eval"
)

// LmrTable[depth][moveNum] gives the late-move reduction in plies.
// Computed once at init using a log * log formula.
var LmrTable [64][64]int8

func init() {
	for d := 1; d < 64; d++ {
		for m := 1; m < 64; m++ {
			LmrTable[d][m] = int8(0.5 + math.Log(float64(d))*math.Log(float64(m))/2.5)
		}
	}
}

// lmrReduction looks up the late-move reduction for a given depth and move
// number, clamping both to the table bounds and flooring at 1.
func lmrReduction(depth, legalMoves int) int {
	d := min(depth, 63)
	m := min(legalMoves, 63)
	r := max(int(LmrTable[d][m]), 1)
	return r
}

// Move ordering score tiers (10-bit range 0-1023, embedded in Move bits 22-31).
const (
	scorePV        = 1023
	scoreHash      = 1022
	scoreCap       = 512 // + mvvlva (5-50)
	scoreKiller0   = 511
	scoreKiller1   = 510
	scoreCounter   = 509
	scoreHistMax   = 508
	scoreHistZero  = scoreHistMax / 2
	scoreHistScale = 4
)

type HistoryHeuristic [2][64][64]int

// maxPly bounds the search ply. The per-ply tables are sized by it and PVS
// drops into quiescence once it is reached, so a long extension chain can
// never index past them.
const maxPly = 100

// Engine is the stateful search controller. It owns the board, transposition
// table, history/killer/counter tables, time control, and a reference to the
// evaluation state. Created once per UCI session and reused across searches.
type Engine struct {
	Board        *board.Board
	TTable       *TTable
	Eval         *eval.Eval
	TC           *TimeControl
	Plys         []uint64
	MoveOrder    MoveOrderStats
	Stability    Stability
	Prune        PruneStats
	Stats        Stats
	History      HistoryHeuristic
	Clock        Clock
	WG           sync.WaitGroup
	CounterMoves [64][64]board.Move
	KillerMoves  [maxPly][2]board.Move
	PrevMove     [maxPly]board.Move
	ExcludedMove [maxPly]board.Move
	StaticEvals  [maxPly]int16
	MateFound    bool
	OwnBook      bool
	Ponder       bool
}

var mvvlva = [7][6]int{
	{10, 9, 8, 7, 6, 5},      // pawn victim.
	{30, 29, 28, 27, 26, 25}, // bishop victim.
	{20, 19, 18, 17, 16, 15}, // knight victim.
	{40, 39, 38, 37, 36, 35}, // rook victim.
	{50, 49, 48, 47, 46, 45}, // queen victim.
	{0, 0, 0, 0, 0, 0},       // king victim.
	{0, 0, 0, 0, 0, 0},       // no piece.
}

// NewEngine constructs a fresh search engine with default board, TT, and eval state.
func NewEngine() *Engine {
	return &Engine{
		Board:  board.NewBoard(board.StartPos),
		TTable: NewTTable(64),
		Eval:   eval.New(),
		TC:     &TimeControl{},
		Plys:   make([]uint64, 0, 512),
	}
}

// GetMove runs the search under the installed time control. Returns the best
// move and best opponent response - ponder.
func (e *Engine) GetMove(depth int, infinite bool) (board.Move, board.Move) {
	var best, ponder board.Move
	if e.OwnBook && book.InBook(e.Board) {
		move := book.GetWeighted(e.Board)
		return move, 0
	}

	best, ponder, _ = e.IDSearch(depth, infinite)

	return best, ponder
}

func (e *Engine) AddKillerMove(ply int, move board.Move) {
	if move != e.KillerMoves[ply][0] {
		e.KillerMoves[ply][1] = e.KillerMoves[ply][0]
		e.KillerMoves[ply][0] = move
	}
}

// UpdateQuietHistory rewards the quiet move that caused a beta cutoff and
// penalises the quiet moves searched before it at the same node.
func (e *Engine) UpdateQuietHistory(depth int, best board.Move, tried []board.Move) {
	bonus := depth * depth
	hist := &e.History[e.Board.Side]
	from, to := best.FromTo()
	hist[from][to] += bonus
	for _, m := range tried {
		if m == best {
			continue
		}
		from, to := m.FromTo()
		hist[from][to] -= bonus
	}
}

func (e *Engine) GetHistory(move board.Move) int {
	from, to := move.FromTo()
	return e.History[e.Board.Side][from][to]
}

func (e *Engine) AgeHistory() {
	for side := 0; side <= 1; side++ {
		for from := range 64 {
			for to := range 64 {
				e.History[side][from][to] /= 2
			}
		}
	}
}

// AddPly appends the current position to the game-plus-search history.
func (e *Engine) AddPly() {
	e.Plys = append(e.Plys, e.Board.Hash)
}

func (e *Engine) RemovePly() {
	e.Plys = e.Plys[:len(e.Plys)-1]
}

// IsDrawByRepetition checks if the current position has been seen before.
func (e *Engine) IsDrawByRepetition() bool {
	// The last entry is the current position, so start at the position two
	// plies back, skipping the opponent's moves. The halfmove counter is reset
	// on pawn moves and captures: no equal position can exist beyond it.
	n := len(e.Plys)
	historyDepth := max(0, n-2-int(e.Board.HalfMoveCounter))
	for ply := n - 3; ply >= historyDepth; ply -= 2 {
		if e.Board.Hash == e.Plys[ply] {
			return true
		}
	}

	return false
}

// ScoreMoves embeds move ordering scores into the unused bits of each move.
// Order: 1. PV 2. hash move 3. Captures by MVVLVA 4. killer moves 5. countermove 6. History Heuristic.
func (e *Engine) ScoreMoves(hashMove board.Move, moves, pvOrder []board.Move, ply int) {
	lenPV := len(pvOrder)
	var counterMove board.Move
	if ply > 0 {
		from, to := e.PrevMove[ply-1].FromTo()
		counterMove = e.CounterMoves[from][to]
	}
	for i := range moves {
		switch {
		case lenPV > ply && pvOrder[ply] == moves[i]:
			moves[i] = moves[i].SetScore(scorePV)
		case moves[i] == hashMove:
			moves[i] = moves[i].SetScore(scoreHash)
		case moves[i].IsCapture():
			moves[i] = moves[i].SetScore(scoreCap + e.MvvLva(moves[i]))
		case moves[i] == e.KillerMoves[ply][0]:
			moves[i] = moves[i].SetScore(scoreKiller0)
		case moves[i] == e.KillerMoves[ply][1]:
			moves[i] = moves[i].SetScore(scoreKiller1)
		case counterMove != 0 && moves[i] == counterMove:
			moves[i] = moves[i].SetScore(scoreCounter)
		default:
			moves[i] = moves[i].SetScore(max(0, min(scoreHistZero+e.GetHistory(moves[i])/scoreHistScale, scoreHistMax)))
		}
	}
}

// ScoreMovesQ embeds MVVLVA scores into capture moves for quiescence ordering.
func (e *Engine) ScoreMovesQ(moves []board.Move) {
	for i := range moves {
		moves[i] = moves[i].SetScore(e.MvvLva(moves[i]))
	}
}

// SelectMove performs one step of selection sort: finds the highest-scored move
// from index k onwards and swaps it into position k.
func SelectMove(moves []board.Move, k int) board.Move {
	maxIndex := k
	for i := k + 1; i < len(moves); i++ {
		if moves[i] > moves[maxIndex] {
			maxIndex = i
		}
	}
	moves[k], moves[maxIndex] = moves[maxIndex], moves[k]
	return moves[k].ClearScore()
}

// Estimate the potential strength of the move for move ordering.
func (e *Engine) MvvLva(move board.Move) int {
	return mvvlva[e.Board.PieceAtSquare(move.To())][move.Piece()]
}

// PlayMovesUCI plays a list of moves in UCI format and updates game history.
func (e *Engine) PlayMovesUCI(uciMoves string) bool {
	moveSlice := strings.Fields(uciMoves)
	e.Plys = e.Plys[:0]

	for _, uciMove := range moveSlice {
		_, ok := e.Board.MoveUCI(uciMove)
		if !ok {
			return false
		}
		e.AddPly()
	}

	return true
}

func (e *Engine) ReportMove(move, ponder board.Move, allowPonder bool) {
	if !allowPonder || ponder == 0 {
		fmt.Printf("bestmove %v\n", move)
	} else {
		fmt.Printf("bestmove %v ponder %v\n", move, ponder)
	}
}

// Display centipawn score. If the eval is in the checkmate score threshold convert to mate score.
func (e *Engine) ConvertEvalToScore(eval int16) string {
	if eval < -CheckmateThreshold {
		mateDist := -CheckmateScore - eval
		mateDist = mateDist/2 + mateDist%2
		return fmt.Sprintf("mate %d", mateDist)
	}

	if eval > CheckmateThreshold {
		mateDist := CheckmateScore - eval
		mateDist = mateDist/2 + mateDist%2
		return fmt.Sprintf("mate %d", mateDist)
	}

	return fmt.Sprintf("cp %d", eval)
}
