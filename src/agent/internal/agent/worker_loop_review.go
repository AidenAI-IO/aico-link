package agent

import (
	"context"
	"encoding/json"
	"strings"
	"time"

	"aico-agent/internal/agenttask"
	"aico-agent/internal/logging"
	"github.com/tmc/langchaingo/llms"
)

const (
	workerReviewTimeout = 3 * time.Second
	workerReviewLimit   = 2
	emptySearchLimit    = 3
	unchangedCallLimit  = 4
)

// One reviewer belongs to one visible Worker. Keep the goal and the first
// search term local. Only the closed set of labels in reviewRequest leaves it.
type workerLoopReview struct {
	model     llms.Model
	goal      string
	used      int
	finalOnly bool
	stop      TerminationDecision
	stall     workerStall
}

type workerStall struct {
	tool, action, firstQuery string
	resultHash               string
	empty                    bool
	guarded                  bool
	steps                    []string
}

type reviewRequest struct {
	Trigger   string   `json:"trigger"`
	Operation string   `json:"operation"`
	Exact     bool     `json:"exact_match_requested"`
	QueryOnly bool     `json:"lookup_only"`
	Previous  []string `json:"previous_inputs"`
	Next      string   `json:"proposed_input"`
}

type reviewVerdict struct {
	Decision string `json:"decision"`
	Reason   string `json:"reason"`
}

func (r *workerLoopReview) resetGoal(goal string) {
	r.goal = strings.ToLower(goal)
	r.stall = workerStall{}
	r.finalOnly = false
	r.stop = TerminationDecision{}
}

// Compare a keyword with the first term locally. An independently named
// target starts its own streak. A fragment of the first name does not.
func (r *workerLoopReview) describe(call ToolCall) (action, query, relation string) {
	var args struct{ Action, Query string }
	_ = json.Unmarshal([]byte(call.Input), &args)
	action = strings.ToLower(strings.TrimSpace(args.Action))
	query = strings.ToLower(strings.TrimSpace(args.Query))
	first := r.stall.firstQuery
	switch {
	case query == "" && call.Spec.Name == toolBridgeContacts:
		relation = "unfiltered"
	case query == "":
		relation = "other"
	case query == first:
		relation = "same_term"
	case strings.Contains(r.goal, query) && (first == "" || !strings.Contains(first, query)):
		relation = "named_target"
	case strings.Contains(first, query):
		relation = "fragment"
	default:
		relation = "other_term"
	}
	return
}

// Empty lists are comparable even if the response echoes the query or
// includes changing metadata. A missing field or a failed lookup is not a miss.
func emptySearchResult(tool, action, output string) bool {
	output = strings.TrimSpace(output)
	if output == "" {
		return tool == "web_search"
	}
	if output == "[]" {
		return true
	}
	if !strings.HasPrefix(output, "{") {
		return false
	}
	var data struct {
		OK                                              *bool
		Contacts, Events, Results, Items, Notifications []json.RawMessage
	}
	if json.Unmarshal([]byte(output), &data) != nil || data.OK != nil && !*data.OK {
		return false
	}
	switch tool {
	case toolBridgeContacts:
		return action == "query" && data.Contacts != nil && len(data.Contacts) == 0
	case toolBridgeCalendar:
		return action == "query" && data.Events != nil && len(data.Events) == 0
	case toolBridgeNotification:
		return action == "query" && data.Notifications != nil && len(data.Notifications) == 0
	}
	return data.Results != nil && len(data.Results) == 0 || data.Items != nil && len(data.Items) == 0
}

func (r *workerLoopReview) observe(ex *ToolCallExecutionResult, d TerminationDecision, hash string) {
	if r == nil {
		return
	}
	call := ex.Call
	tool := call.Spec.Name
	s := &r.stall
	// The existing guard owns device feedback, screenshots and UI actions.
	if !ex.ActionCompleted || ex.Error != nil || ex.Result.IsError() || d.Stop ||
		call.Spec.UIOperation || len(ex.Result.deviceCalls) > 0 || isConactTool(tool) ||
		strings.HasPrefix(hash, "screen:") || isArtifactRecoveryCall(tool, call.Input) {
		*s = workerStall{}
		return
	}
	action, query, relation := r.describe(call)
	empty := emptySearchResult(tool, action, ex.Result.Output)
	if empty {
		hash = "empty"
	}
	if hash == "" {
		*s = workerStall{}
		return
	}
	if tool != s.tool || action != s.action || relation == "named_target" || hash != s.resultHash {
		*s = workerStall{tool: tool, action: action, firstQuery: query, resultHash: hash, empty: empty}
	}
	// Notices only fire once per tier. Keep ownership until progress even
	// when subsequent calls have no notice text.
	s.guarded = s.guarded || d.Tier != TierNone || d.Notice != ""
	if len(s.steps) == unchangedCallLimit {
		s.steps = s.steps[1:]
	}
	s.steps = append(s.steps, relation)
}

const loopReviewPrompt = `Review one proposed Worker operation. The preceding inputs all produced empty search results or unchanged observations as indicated by trigger. A named_target occurs in the task. A fragment broadens the first search. If lookup_only is false the task may have other goals. Do not declare it complete based only on an empty result. Decide whether this step is useful within the original goal. An exact lookup that completed with zero matches needs no broader search. Never authorize broader access. Prefer continue when uncertain. Return only one JSON object with one of these pairs:
{"decision":"continue","reason":"new_evidence_possible"} when the step could add evidence.
{"decision":"redirect","reason":"change_strategy"} when the method is exhausted but work remains.
{"decision":"finish","reason":"goal_met"} when the evidence is sufficient to answer.
{"decision":"stop","reason":"blocked"} when no safe useful step remains.`

func (r *workerLoopReview) review(ctx context.Context, call ToolCall, policy *TerminationPolicy) string {
	s := &r.stall
	trigger := "unchanged"
	if s.empty {
		trigger = "empty_search"
	} else if len(s.steps) < unchangedCallLimit {
		return ""
	}
	action, _, next := r.describe(call)
	if action != s.action || next == "named_target" || call.Spec.ValidateInput(call.Input) != nil {
		return ""
	}
	if r.used >= workerReviewLimit {
		if toolResultIsSensitive(call.Spec.Name) {
			return "exhausted"
		}
		return ""
	}
	operation := s.tool
	if _, builtin := builtInToolSpecMetadata[operation]; !builtin {
		operation = "other"
	}
	input := reviewRequest{
		Trigger: trigger, Operation: operation, Previous: s.steps, Next: next,
		Exact:     strings.Contains(r.goal, "exact") || strings.Contains(r.goal, "精确") || strings.Contains(r.goal, "全名"),
		QueryOnly: strings.Contains(r.goal, "是否存在") || strings.Contains(r.goal, "只查询") || strings.Contains(r.goal, "exists") || strings.Contains(r.goal, "lookup only"),
	}
	r.used++
	start := time.Now()
	timeout := workerReviewTimeout
	if policy.cfg.MaxSeconds > 0 {
		remaining := policy.cfg.MaxSeconds - start.Sub(policy.startedAt).Seconds()
		if remaining < timeout.Seconds() {
			timeout = time.Duration(remaining * float64(time.Second))
		}
	}
	ctx, cancel := context.WithDeadline(ctx, start.Add(timeout))
	defer cancel()
	verdict := r.ask(ctx, input)
	logging.Infof("agent", "loop_guard", "worker_loop_review trigger=%s decision=%s elapsed_ms=%d", trigger, verdict, time.Since(start).Milliseconds())
	return verdict
}

func (r *workerLoopReview) ask(ctx context.Context, input reviewRequest) string {
	ctx = context.WithValue(ctx, singleModelAttemptKey{}, true)
	data, _ := json.Marshal(input)
	resp, err := fastHelperModel(r.model).GenerateContent(ctx, []llms.MessageContent{
		llms.TextParts(llms.ChatMessageTypeSystem, loopReviewPrompt),
		llms.TextParts(llms.ChatMessageTypeHuman, string(data)),
	}, llms.WithJSONMode(), llms.WithMaxTokens(128))
	if ctx.Err() != nil || err != nil || resp == nil || len(resp.Choices) != 1 || resp.Choices[0] == nil {
		return "unavailable"
	}
	c := resp.Choices[0]
	var v reviewVerdict
	if c.FuncCall != nil || len(c.ToolCalls) != 0 || isOutputTruncatedStopReason(c.StopReason) ||
		decodeStrictJSONObject(stripJSONCodeFence(c.Content), &v) != nil {
		return "invalid"
	}
	switch v {
	case reviewVerdict{"continue", "new_evidence_possible"}, reviewVerdict{"redirect", "change_strategy"},
		reviewVerdict{"finish", "goal_met"}, reviewVerdict{"stop", "blocked"}:
		return v.Decision
	}
	return "invalid"
}

// Keep rejected calls paired with a tool response for native provider history.
// Do not count these synthetic responses as observations or as another stall.
func (r *workerLoopReview) before(ctx context.Context, call ToolCall, policy *TerminationPolicy) (ToolResult, bool) {
	if r.stall.guarded || r.stall.tool != call.Spec.Name || len(r.stall.steps) < emptySearchLimit {
		return ToolResult{}, true
	}
	if d := policy.CheckBeforeIteration(ctx, 0, 0); d.Stop {
		r.stop = d
		return reviewRejection("The execution budget expired. This call did not run."), false
	} else if d.Tier != TierNone {
		return ToolResult{}, true
	}
	verdict := r.review(ctx, call, policy)
	if verdict == "" {
		return ToolResult{}, true
	}
	if obs, ok := agenttask.TaskObservationFromContext(ctx); ctx.Err() != nil || ok && (obs.GoalRevision != obs.AppliedRevision || obs.Task.Status != agenttask.StatusRunning) {
		return reviewRejection("The task changed during review. This call did not run."), false
	}
	if d := policy.CheckBeforeIteration(ctx, 0, 0); d.Stop {
		r.stop = d
		return reviewRejection("The execution budget expired. This call did not run."), false
	}
	switch verdict {
	case "continue":
		return ToolResult{}, true
	case "redirect":
		return reviewRejection("Not executed. This approach has stopped producing new evidence. Try a different method within the requested scope or report what you can confirm."), false
	case "finish":
		r.finalOnly = true
		return reviewRejection("Not executed. Give your final answer now in plain text using only confirmed evidence. Do not call tools. State any uncertainty and respect the requested scope."), false
	case "stop":
		r.stop = policy.terminate(StopReasonLoopDetected, "Worker review found no useful next step")
	default:
		if !toolResultIsSensitive(call.Spec.Name) {
			return ToolResult{}, true
		}
		r.stop = policy.terminate(StopReasonLoopDetected, "could not verify the scope of further private data access")
	}
	return reviewRejection("This call was stopped before execution."), false
}

func reviewRejection(message string) ToolResult {
	return ToolResult{Output: message, Error: NewToolErrorWithDetails(CodeToolExecutionFailed, message, map[string]any{actionDispatchedDetail: false})}
}
