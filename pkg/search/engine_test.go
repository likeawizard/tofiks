package search

import (
	"strings"
	"testing"
)

// TestPlyHistoryGrowsPast512 guards against the fixed [512] ply history: a game
// past 256 moves used to write hashes past the array and, with bounds checks
// off in release builds, into Clock and the UCI WaitGroup (OpenBench
// "disconnects" at move 260, lichess time forfeits in every 460+ ply game).
func TestPlyHistoryGrowsPast512(t *testing.T) {
	e := NewEngine()
	var sb strings.Builder
	for range 150 {
		sb.WriteString("g1f3 g8f6 f3g1 f6g8 ")
	}
	if !e.PlayMovesUCI(strings.TrimSpace(sb.String())) {
		t.Fatal("failed to play the 600-ply shuffle")
	}
	if len(e.Plys) != 600 {
		t.Fatalf("history holds %d plies, want 600", len(e.Plys))
	}
	if e.Plys[599] != e.Board.Hash {
		t.Fatal("last ply hash not recorded")
	}
}
