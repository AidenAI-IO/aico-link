package main

import (
	"encoding/json"
	"strings"
	"unicode"

	"aico-agent/internal/agenttask"
)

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

// realtimeConversationExitIntent reports whether a completed user transcript is
// a short conversation-control request to end the voice session. Matching is
// intentionally conservative: only normalized whole-utterance phrases qualify,
// and ambiguous answers like "不用了" stay with the model.
func realtimeConversationExitIntent(text string) bool {
	normalized := normalizeRealtimeExitTranscript(text)
	if normalized == "" {
		return false
	}
	_, ok := realtimeConversationExitPhrases[normalized]
	return ok
}

func normalizeRealtimeExitTranscript(text string) string {
	var b strings.Builder
	b.Grow(len(text))
	for _, r := range strings.ToLower(strings.TrimSpace(text)) {
		if unicode.IsSpace(r) {
			continue
		}
		if unicode.IsPunct(r) || unicode.IsSymbol(r) {
			continue
		}
		b.WriteRune(r)
	}
	return b.String()
}

// Keep this list short and high-precision. Broader farewell language still goes
// through the model-owned end_conversation tool.
var realtimeConversationExitPhrases = map[string]struct{}{
	"退下":                   {},
	"退下吧":                  {},
	"退一下":                  {},
	"退一下吧":                 {},
	"你退下":                  {},
	"你退下吧":                 {},
	"先退下":                  {},
	"先退下吧":                 {},
	"再见":                   {},
	"拜拜":                   {},
	"goodbye":              {},
	"bye":                  {},
	"stoplistening":        {},
	"stoptheservice":       {},
	"goidle":               {},
	"standby":              {},
	"gotosleep":            {},
	"waitforthenextwakeup": {},
}

func realtimeTaskIsTerminal(status agenttask.Status) bool {
	switch status {
	case agenttask.StatusCancelled, agenttask.StatusFailed, agenttask.StatusCompleted:
		return true
	default:
		return false
	}
}

func realtimeNonTerminalTasks(tasks []agenttask.Task) []agenttask.Task {
	var out []agenttask.Task
	for _, task := range tasks {
		if realtimeTaskIsTerminal(task.Status) {
			continue
		}
		out = append(out, task)
	}
	return out
}

// realtimeMutateTaskID returns the task id a create/cancel/update tool call
// acted on. Failed calls contribute nothing.
func realtimeMutateTaskID(name, arguments, output string, isError bool) (string, bool) {
	if isError {
		return "", false
	}
	switch name {
	case realtimeCreateTaskTool:
		var body struct {
			ID string `json:"id"`
		}
		if err := json.Unmarshal([]byte(output), &body); err != nil || strings.TrimSpace(body.ID) == "" {
			return "", false
		}
		return body.ID, true
	case realtimeCancelTaskTool, realtimeUpdateTaskTool:
		var args struct {
			TaskID string `json:"task_id"`
		}
		if err := json.Unmarshal([]byte(arguments), &args); err != nil || strings.TrimSpace(args.TaskID) == "" {
			return "", false
		}
		return args.TaskID, true
	default:
		return "", false
	}
}

// realtimeResolveTouchedTasks maps mutate-tool task IDs to their current
// manager records. Missing IDs are ignored (already gone).
func realtimeResolveTouchedTasks(ids []string, query func(string) (agenttask.Task, bool)) []agenttask.Task {
	if len(ids) == 0 || query == nil {
		return nil
	}
	seen := make(map[string]bool, len(ids))
	var out []agenttask.Task
	for _, id := range ids {
		id = strings.TrimSpace(id)
		if id == "" || seen[id] {
			continue
		}
		seen[id] = true
		task, ok := query(id)
		if !ok {
			continue
		}
		out = append(out, task)
	}
	return out
}

// realtimePruneTouchedTaskIDs keeps IDs that still resolve to a non-terminal
// task. Terminal or missing entries drop out so finished work does not keep
// the mutate-turn latch armed.
func realtimePruneTouchedTaskIDs(ids []string, query func(string) (agenttask.Task, bool)) []string {
	if len(ids) == 0 {
		return nil
	}
	seen := make(map[string]bool, len(ids))
	var out []string
	for _, id := range ids {
		id = strings.TrimSpace(id)
		if id == "" || seen[id] {
			continue
		}
		seen[id] = true
		if query == nil {
			out = append(out, id)
			continue
		}
		task, ok := query(id)
		if !ok || realtimeTaskIsTerminal(task.Status) {
			continue
		}
		out = append(out, id)
	}
	return out
}

// realtimeShouldSuppressUnverifiedOutcome is per-task and status-only: when a
// previously mutated task is still non-terminal, freeform model speech must not
// be delivered. Other outstanding work does not suppress (WeChat running must
// not silence an Alipay create). No substitute phrase — drop, do not rewrite.
func realtimeShouldSuppressUnverifiedOutcome(touched []agenttask.Task) bool {
	return len(realtimeNonTerminalTasks(touched)) > 0
}

// realtimeMutateResultMatchesInputTurn reports whether a mutate tool result
// still belongs to the issuing input turn. A short barge-in bumps the sequence
// by one while speech is active; turn_invalid rolls it back. Accepted chat or
// speech that advances the sequence permanently rejects the older mutate.
func realtimeMutateResultMatchesInputTurn(toolSeq, currentSeq uint64, speechActive bool) bool {
	if toolSeq == 0 {
		return false
	}
	if toolSeq == currentSeq {
		return true
	}
	return speechActive && toolSeq+1 == currentSeq
}

// realtimeGatedFinalMayBePreLatchAck reports whether a gated final transcript
// may still be a delayed acceptance ack for the mutate-bearing response.
// Continuations that start after the latch must not enter history as if the
// assistant had said them.
func realtimeGatedFinalMayBePreLatchAck(finalResponseID, historyResponseID string, historyAnonymous bool) bool {
	finalResponseID = strings.TrimSpace(finalResponseID)
	historyResponseID = strings.TrimSpace(historyResponseID)
	if historyResponseID != "" {
		return finalResponseID == historyResponseID
	}
	return historyAnonymous && finalResponseID == ""
}

// realtimeGatedFinalRetainForHistory keeps a delayed pre-latch ack when the
// mutate-bearing response has not yet emitted any suppressed post-latch
// delta/audio. Once post-latch freeform was dropped, a matching final is
// treated as tainted (it may include "done" claims) and stays out of history.
func realtimeGatedFinalRetainForHistory(mayBeAck, sawPostLatchOutput, transcriptEmpty bool, text string) bool {
	return mayBeAck && !sawPostLatchOutput && transcriptEmpty && strings.TrimSpace(text) != ""
}
