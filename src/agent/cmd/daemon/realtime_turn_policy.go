package main

import (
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


// realtimeOutcomeClaim is a terminal-result statement detected in realtime
// output. Detection only selects which status rule to apply; approval still
// comes from task status fields.
type realtimeOutcomeClaim int

const (
	realtimeOutcomeNone realtimeOutcomeClaim = iota
	realtimeOutcomeCompleted
	realtimeOutcomeCancelled
	realtimeOutcomeFailed
)

// realtimeOutcomeRule binds one class of terminal claim to the task status
// evidence required before that claim may be delivered. Add rows here to cover
// new terminal outcomes without changing the gate loop.
type realtimeOutcomeRule struct {
	Claim                 realtimeOutcomeClaim
	RequiredStatus        agenttask.Status
	Phrases               []string
	ForbidWhileUnfinished bool
}

// Order matters for detection: more specific terminal claims first.
var realtimeOutcomeRules = []realtimeOutcomeRule{
	{
		Claim:          realtimeOutcomeCancelled,
		RequiredStatus: agenttask.StatusCancelled,
		Phrases: []string{
			"icancelled", "ihavecancelled", "cancelledthe", "canceledthe",
			"itwascancelled", "itwascanceled", "hasbeencancelled", "hasbeencanceled",
			"wontbeposted", "willnotbeposted", "wonotpost", "wontpost",
			"已取消", "已经取消", "取消了", "取消成功", "不会发送", "不会再发", "已停止",
		},
	},
	{
		Claim:          realtimeOutcomeFailed,
		RequiredStatus: agenttask.StatusFailed,
		Phrases: []string{
			"ifailed", "ithasfailed", "taskfailed", "failedto",
			"失败了", "已经失败", "未能完成", "没能完成",
		},
	},
	{
		Claim:                 realtimeOutcomeCompleted,
		RequiredStatus:        agenttask.StatusCompleted,
		ForbidWhileUnfinished: true,
		Phrases: []string{
			"iveposted", "ihaveposted", "iposted", "postedthe", "postedasilent",
			"ivesent", "ihavesent", "isent", "sentthe",
			"ivedone", "ihavedone", "itsdone", "itisdone", "alldone",
			"completedthe", "ifinished", "ivefinished",
			"已发送", "已经发送", "已发出", "发完了", "发出去了",
			"已完成", "已经完成", "做完了", "弄好了",
			"已发布", "已经发布", "通知已发", "通知发了",
		},
	},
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

func realtimeHasStatus(tasks []agenttask.Task, status agenttask.Status) bool {
	for _, task := range tasks {
		if task.Status == status {
			return true
		}
	}
	return false
}

func realtimeOutcomeRuleForClaim(claim realtimeOutcomeClaim) (realtimeOutcomeRule, bool) {
	for _, rule := range realtimeOutcomeRules {
		if rule.Claim == claim {
			return rule, true
		}
	}
	return realtimeOutcomeRule{}, false
}

// realtimeDetectOutcomeClaim reports whether output explicitly claims a
// terminal task outcome. Acceptance / "working on it" language is ignored.
func realtimeDetectOutcomeClaim(text string) realtimeOutcomeClaim {
	normalized := normalizeRealtimeExitTranscript(text)
	if normalized == "" {
		return realtimeOutcomeNone
	}
	for _, rule := range realtimeOutcomeRules {
		for _, phrase := range rule.Phrases {
			if strings.Contains(normalized, phrase) {
				return rule.Claim
			}
		}
	}
	return realtimeOutcomeNone
}

func realtimeOutcomeClaimAllowed(claim realtimeOutcomeClaim, tasks []agenttask.Task) bool {
	rule, ok := realtimeOutcomeRuleForClaim(claim)
	if !ok {
		return true
	}
	if !realtimeHasStatus(tasks, rule.RequiredStatus) {
		return false
	}
	if rule.ForbidWhileUnfinished && len(realtimeNonTerminalTasks(tasks)) > 0 {
		return false
	}
	return true
}

// realtimeApplyResultGate validates a candidate realtime delivery against task
// status. Unverified terminal claims are rewritten so the user only receives
// status-backed statements.
func realtimeApplyResultGate(text string, tasks []agenttask.Task) (string, bool) {
	claim := realtimeDetectOutcomeClaim(text)
	if claim == realtimeOutcomeNone {
		return text, false
	}
	if realtimeOutcomeClaimAllowed(claim, tasks) {
		return text, false
	}
	return realtimeSafeProgressReply(), true
}

func realtimeSafeProgressReply() string {
	return "I am still working on that. I will confirm once it actually finishes."
}
