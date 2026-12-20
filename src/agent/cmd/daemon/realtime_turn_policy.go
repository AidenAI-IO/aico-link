package main

import "strings"

// realtimeEmptyTurnGuard suppresses provider output that belongs to one empty
// or locally-handled user audio turn. It is keyed by input-turn sequence so a
// later chat, task-update, or notification CreateResponse is not canceled.
type realtimeEmptyTurnGuard struct {
	armedTurn uint64
}

func (g *realtimeEmptyTurnGuard) suppressTurn(turn uint64) {
	if g == nil || turn == 0 {
		return
	}
	g.armedTurn = turn
}

func (g *realtimeEmptyTurnGuard) clear() {
	if g == nil {
		return
	}
	g.armedTurn = 0
}

func (g *realtimeEmptyTurnGuard) shouldSuppressTurn(turn uint64) bool {
	return g != nil && g.armedTurn != 0 && turn != 0 && g.armedTurn == turn
}

// realtimeUserTranscriptIsEmpty reports whether a completed user transcript
// carries no usable speech content for response admission.
func realtimeUserTranscriptIsEmpty(text string) bool {
	return strings.TrimSpace(text) == ""
}
