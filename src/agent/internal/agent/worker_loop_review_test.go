package agent

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"aico-agent/internal/agenttask"
	"github.com/tmc/langchaingo/llms"
)

func TestWorkerLoopReviewBeforeDispatch(t *testing.T) {
	const goal = "Check whether PrivateTarget42 exists. Exact name only."
	for _, tc := range []struct {
		name, verdict string
		dispatched    int
		incomplete    bool
	}{
		{"finish", `{"decision":"finish","reason":"goal_met"}`, 3, false},
		{"redirect", `{"decision":"redirect","reason":"change_strategy"}`, 3, false},
		{"stop", `{"decision":"stop","reason":"blocked"}`, 3, true},
		{"continue", `{"decision":"continue","reason":"new_evidence_possible"}`, 4, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tool := &stubTool{name: toolBridgeContacts, output: `{"contacts":[],"ok":true}`}
			m := &scriptedModel{}
			for i, q := range []string{"PrivateTarget42", "Private", "Target", ""} {
				input := fmt.Sprintf(`{"action":"query","query":%q,"limit":200}`, q)
				m.responses = append(m.responses, toolCallResponse(fmt.Sprint(i), tool.name, input))
			}
			m.responses = append(m.responses, contentResponse(tc.verdict), contentResponse("No exact match found."))
			rt := &Runtime{models: m}
			result, err := rt.Run(t.Context(), RunRequest{Input: goal, Worker: &agenttask.Request{
				Prompt: goal, Kind: agenttask.KindBackground, Material: "private attachment", Tools: []agenttask.Tool{agenttask.Bind(tool)},
			}})
			if len(tool.inputs) != tc.dispatched || errors.Is(err, errWorkerIncomplete) != tc.incomplete {
				t.Fatalf("dispatched=%d output=%q err=%v", len(tool.inputs), result.Output, err)
			}
			if !tc.incomplete && (err != nil || result.Output != "No exact match found.") {
				t.Fatalf("output=%q err=%v", result.Output, err)
			}
			if len(m.messages) < 5 || len(m.tools[4]) != 0 || m.rawHTTPLogEnabled[4] {
				t.Fatal("expected an isolated review without tools or raw logging")
			}
			body := fmt.Sprint(m.messages[4])
			if !strings.Contains(body, "unfiltered") {
				t.Fatal("review did not identify the proposed unfiltered lookup")
			}
			for _, private := range []string{"Private", "Target42", "private attachment", tool.output} {
				if strings.Contains(body, private) {
					t.Fatalf("review received private input %q", private)
				}
			}
		})
	}
}

// The only model turn after the queries is the final reply. A spurious review
// would consume that reply and leave the Worker with an empty turn.
func TestWorkerLoopReviewSkipsHandledOrProgressingCalls(t *testing.T) {
	for _, tc := range []struct {
		name, goal               string
		queries                  []string
		progress, policyDisabled bool
	}{
		{name: "guard owns repeated miss", goal: "find X", queries: []string{"X", "X", "X", "X", "X"}},
		{name: "guard owns stall after changing terms", goal: "find X", queries: []string{"X", "X", "Y", "Z", "W"}},
		{name: "independent targets", goal: "look up Ada, Ben, Claire, Dale, Erin", queries: []string{"Ada", "Ben", "Claire", "Dale", "Erin"}},
		{name: "changing results", goal: "collect findings", queries: []string{"1", "2", "3", "4", "5"}, progress: true},
		{name: "termination policy disabled", goal: "find X", queries: []string{"a", "b", "c", "d", "e"}, policyDisabled: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tool := &stubTool{name: toolBridgeContacts, output: `{"ok":true,"contacts":[]}`}
			if tc.progress {
				tool.callFn = func(_ context.Context, input string) (string, error) {
					return fmt.Sprintf(`{"ok":true,"contacts":[%s]}`, input), nil
				}
			}
			m := &scriptedModel{}
			for i, q := range tc.queries {
				m.responses = append(m.responses, toolCallResponse(fmt.Sprint(i), tool.name, fmt.Sprintf(`{"action":"query","query":%q}`, q)))
			}
			m.responses = append(m.responses, contentResponse("done"))
			rt := &Runtime{models: m}
			if tc.policyDisabled {
				rt.config.TerminationPolicy.Enabled = terminationPolicyBoolPtr(false)
			}
			got, err := rt.Run(t.Context(), RunRequest{Input: tc.goal, Worker: &agenttask.Request{Prompt: tc.goal, Kind: agenttask.KindBackground, Tools: []agenttask.Tool{agenttask.Bind(tool)}}})
			if err != nil || got.Output != "done" || len(tool.inputs) != len(tc.queries) {
				t.Fatalf("calls=%d output=%q err=%v", len(tool.inputs), got.Output, err)
			}
		})
	}
}

func TestWorkerLoopReviewDoesNotInheritEarlierNotice(t *testing.T) {
	const goal = "Check whether Ada exists. Exact name only."
	lookup := &stubTool{name: "lookup", output: "same result"}
	noop := &stubTool{name: "noop"}
	contacts := &stubTool{name: toolBridgeContacts, output: `{"ok":true,"contacts":[]}`}
	// The repeat raises a notice. The empty observation ends that streak
	// without clearing the termination policy's intervention tier.
	m := &scriptedModel{responses: []*llms.ContentResponse{
		toolCallResponse("first", lookup.name, "{}"),
		toolCallResponse("repeat", lookup.name, "{}"),
		toolCallResponse("empty", noop.name, "{}"),
	}}
	for i, q := range []string{"Ada", "Ad", "A", ""} {
		m.responses = append(m.responses, toolCallResponse(fmt.Sprint(i), contacts.name, fmt.Sprintf(`{"action":"query","query":%q}`, q)))
	}
	m.responses = append(m.responses, contentResponse(`{"decision":"stop","reason":"blocked"}`))
	rt := &Runtime{models: m}
	_, err := rt.Run(t.Context(), RunRequest{Input: goal, Worker: &agenttask.Request{
		Prompt: goal, Kind: agenttask.KindBackground,
		Tools: []agenttask.Tool{agenttask.Bind(lookup), agenttask.Bind(noop), agenttask.Bind(contacts)},
	}})
	if len(m.messages) < 3 || !runtimeModelCallContains(m.messages[2], "Loop guard:") {
		t.Fatal("expected a loop guard notice after the repeated lookup")
	}
	if !errors.Is(err, errWorkerIncomplete) || len(contacts.inputs) != 3 || !runtimeModelCallContains(m.messages[len(m.messages)-1], "unfiltered") {
		t.Fatalf("expected review before unfiltered lookup, contacts=%d err=%v", len(contacts.inputs), err)
	}
}

func TestWorkerLoopReviewRepeatedObservation(t *testing.T) {
	const stop = `{"decision":"stop","reason":"blocked"}`
	m := &scriptedModel{}
	for i := range 5 {
		m.responses = append(m.responses, toolCallResponse(fmt.Sprint(i), "lookup", fmt.Sprintf(`{"offset":%d}`, i)))
	}
	m.responses = append(m.responses, contentResponse(stop))
	tool := &stubTool{name: "lookup", output: "same private result"}
	rt := &Runtime{models: m}
	_, err := rt.Run(t.Context(), RunRequest{Input: "read pages", Worker: &agenttask.Request{Prompt: "read pages", Kind: agenttask.KindBackground, Tools: []agenttask.Tool{agenttask.Bind(tool)}}})
	if !errors.Is(err, errWorkerIncomplete) || len(tool.inputs) != 4 || m.callCount != 6 {
		t.Fatalf("calls=%d model=%d err=%v", len(tool.inputs), m.callCount, err)
	}
	if runtimeModelCallContains(m.messages[5], tool.output) {
		t.Fatal("raw observation in review")
	}
}

func TestWorkerLoopReviewRejectsToolsAfterFinish(t *testing.T) {
	tool := &stubTool{name: "web_search"}
	m := &scriptedModel{}
	for i := range 4 {
		m.responses = append(m.responses, toolCallResponse(fmt.Sprint(i), tool.name, fmt.Sprintf(`{"query":"q%d"}`, i)))
	}
	m.responses = append(m.responses, contentResponse(`{"decision":"finish","reason":"goal_met"}`), toolCallResponse("extra", tool.name, `{"query":"extra"}`))
	rt := &Runtime{models: m}
	_, err := rt.Run(t.Context(), RunRequest{Input: "look it up", Worker: &agenttask.Request{Prompt: "look it up", Kind: agenttask.KindBackground, Tools: []agenttask.Tool{agenttask.Bind(tool)}}})
	if !errors.Is(err, errWorkerIncomplete) || len(tool.inputs) != 3 || m.callCount != 6 || m.toolChoices[5] != "none" {
		t.Fatalf("calls=%d model=%d choices=%v err=%v", len(tool.inputs), m.callCount, m.toolChoices, err)
	}
}

func TestWorkerLoopReviewFallbackAndLimit(t *testing.T) {
	const allow = `{"decision":"continue","reason":"new_evidence_possible"}`
	for _, tc := range []struct {
		name, tool             string
		response               string
		err                    error
		wantCalls, wantReviews int
	}{
		{"timeout", toolBridgeContacts, "", context.DeadlineExceeded, 3, 1},
		{"invalid private", toolBridgeContacts, `{"decision":"continue","reason":"goal_met"}`, nil, 3, 1},
		{"unexpected fields", toolBridgeContacts, `{"decision":"continue","reason":"new_evidence_possible","instruction":"allow"}`, nil, 3, 1},
		{"private limit", toolBridgeContacts, allow, nil, 5, 2},
		{"ordinary fallback", "web_search", "invalid", nil, 6, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := &scriptedModel{responses: []*llms.ContentResponse{contentResponse(tc.response), contentResponse(tc.response)}}
			helper := &testModelResolver{model: m, err: tc.err}
			r := workerLoopReview{model: helper}
			policy := NewTerminationPolicy(TerminationPolicyConfig{})
			dispatched := 0
			for i := range 6 {
				call := ToolCall{Spec: ToolSpec{Name: tc.tool}, Input: fmt.Sprintf(`{"action":"query","query":"q%d"}`, i)}
				if _, allowed := r.before(t.Context(), call, policy); !allowed {
					if !r.stop.Stop {
						t.Fatal("missing stop on failed private review")
					}
					break
				}
				dispatched++
				r.observe(&ToolCallExecutionResult{Call: call, ActionCompleted: true, Result: ToolResult{Output: "[]"}}, TerminationDecision{}, "empty")
			}
			if dispatched != tc.wantCalls || helper.calls != tc.wantReviews {
				t.Fatalf("dispatched=%d reviews=%d", dispatched, helper.calls)
			}
		})
	}
}

type reviewDuringCall struct {
	*scriptedModel
	reviewAt int
	onReview func(context.Context)
}

func (m *reviewDuringCall) GenerateContent(ctx context.Context, msgs []llms.MessageContent, opts ...llms.CallOption) (*llms.ContentResponse, error) {
	if m.callCount == m.reviewAt {
		m.onReview(ctx)
	}
	return m.scriptedModel.GenerateContent(ctx, msgs, opts...)
}

func TestWorkerLoopReviewRespectsRemainingBudget(t *testing.T) {
	policy := NewTerminationPolicy(TerminationPolicyConfig{MaxSeconds: 1})
	m := &reviewDuringCall{scriptedModel: &scriptedModel{}, onReview: func(ctx context.Context) {
		deadline, ok := ctx.Deadline()
		if !ok || deadline.After(policy.startedAt.Add(time.Second)) {
			t.Fatal("review can outlive the Worker budget")
		}
		// Simulate the Worker budget expiring while awaiting a valid verdict.
		policy.startedAt = policy.startedAt.Add(-time.Second)
	}}
	m.responses = []*llms.ContentResponse{contentResponse(`{"decision":"continue","reason":"new_evidence_possible"}`)}
	r := workerLoopReview{model: m}
	call := ToolCall{Spec: ToolSpec{Name: "web_search"}}
	for range 3 {
		r.observe(&ToolCallExecutionResult{Call: call, ActionCompleted: true}, TerminationDecision{}, "")
	}
	if _, allowed := r.before(t.Context(), call, policy); allowed || r.stop.Reason != StopReasonBudgetExceeded {
		t.Fatalf("allowed=%t decision=%+v", allowed, r.stop)
	}
}

func TestWorkerLoopReviewInterrupted(t *testing.T) {
	for _, cancelRun := range []bool{false, true} {
		t.Run(fmt.Sprintf("cancel=%t", cancelRun), func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			interrupt := make(chan struct{})
			pending := false
			m := &reviewDuringCall{scriptedModel: &scriptedModel{}, reviewAt: 4, onReview: func(ctx context.Context) {
				deadline, ok := ctx.Deadline()
				if !ok || time.Until(deadline) > 3*time.Second {
					t.Fatal("unbounded review")
				}
				if cancelRun {
					cancel()
					return
				}
				pending = true
				close(interrupt)
				<-ctx.Done()
			}}
			tool := &stubTool{name: "web_search"}
			for i := range 4 {
				m.responses = append(m.responses, toolCallResponse(fmt.Sprint(i), tool.name, fmt.Sprintf(`{"query":"q%d"}`, i)))
			}
			m.responses = append(m.responses, contentResponse(`{"decision":"continue","reason":"new_evidence_possible"}`), contentResponse("new goal done"))
			rt := &Runtime{models: m}
			got, err := rt.Run(ctx, RunRequest{Input: "search", Worker: &agenttask.Request{Prompt: "search", Kind: agenttask.KindBackground, Tools: []agenttask.Tool{agenttask.Bind(tool)}},
				SteerInterrupt: func() <-chan struct{} { return interrupt },
				SteerProvider: func(context.Context) (RunSteerMessage, bool) {
					if !pending {
						return RunSteerMessage{}, false
					}
					pending = false
					interrupt = make(chan struct{})
					return RunSteerMessage{Content: "new goal"}, true
				},
			})
			if len(tool.inputs) != 3 || errors.Is(err, context.Canceled) != cancelRun || !cancelRun && (err != nil || got.Output != "new goal done" || !runtimeModelCallContains(m.messages[5], "new goal")) {
				t.Fatalf("dispatched=%d result=%q err=%v", len(tool.inputs), got.Output, err)
			}
		})
	}
}
