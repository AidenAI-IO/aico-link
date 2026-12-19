package main

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"sync"

	"aico-agent/internal/agent"
	"aico-agent/internal/agent/realtimevoice"
	"aico-agent/internal/agenttask"
	"aico-agent/internal/logging"
)

const realtimeDelegateTool = "delegate"

func delegationTool() realtimevoice.Tool {
	return realtimeVoiceToolDefinition(realtimeDelegateTool,
		"Delegate one request, correction, explicit stop request, or conversation exit to the client. Give the user's intent, not a tool name, task ID or routing decision.",
		map[string]any{
			"type": "object",
			"properties": map[string]any{
				"objective": map[string]string{"type": "string", "description": "The current request, preserving the user's constraints."},
				"context":   map[string]string{"type": "string", "description": "Relevant earlier conversation needed to resolve references, not new work."},
			},
			"required": []string{"objective"},
		})
}

// The provider owns the call ID. Never take a task ID, action or kind from
// function arguments: the helper selects those against the current snapshot.
func functionDelegation(call realtimevoice.Event, turnID string) *realtimevoice.Delegation {
	var args struct {
		Objective string `json:"objective"`
		Context   string `json:"context"`
	}
	if call.Name != realtimeDelegateTool || strings.TrimSpace(call.CallID) == "" ||
		json.Unmarshal([]byte(call.Arguments), &args) != nil || strings.TrimSpace(args.Objective) == "" {
		return nil
	}
	request := &realtimevoice.Delegation{ID: call.CallID, TurnID: turnID, Objective: strings.TrimSpace(args.Objective)}
	if text := strings.TrimSpace(args.Context); text != "" {
		request.Context = []realtimevoice.DelegationMessage{{Role: "summary", Content: text}}
	}
	return request
}

type pendingDelegation struct {
	realtimevoice.Event
	ctx context.Context // A provider may withdraw a function call before dispatch.
}

// The session loop owns routing order and all mutations. Only the model call
// runs off-loop, so audio continues and the next decision sees the last change.
type realtimeDelegations struct {
	session  realtimevoice.CommentarySender
	executor realtimeVoiceToolExecutor
	pending  []pendingDelegation
	results  chan delegationResult
	seen     map[string]bool
	closed   map[string]bool
	byTask   map[string]string
	reported map[string]string
	// Only the latest request can end the session. Re-engagement while
	// the router is running invalidates a close, not ordinary task work.
	latestRequest string
}

type delegationResult struct {
	decision   agent.DelegationDecision
	candidates []agent.DelegationCandidate
	err        error
}

func newRealtimeDelegations(session realtimevoice.CommentarySender, executor realtimeVoiceToolExecutor) realtimeDelegations {
	return realtimeDelegations{
		session: session, executor: executor, results: make(chan delegationResult, 1),
		seen: make(map[string]bool), closed: make(map[string]bool), byTask: make(map[string]string),
		reported: make(map[string]string),
	}
}

func (d *realtimeDelegations) boundTaskID(id string) string {
	for taskID, delegationID := range d.byTask {
		if delegationID == id {
			return taskID
		}
	}
	return ""
}

func (d *realtimeDelegations) cancelling(id string) bool {
	return slices.ContainsFunc(d.pending, func(event pendingDelegation) bool {
		return event.Kind == realtimevoice.EventDelegationCancel && event.Delegation.ID == id
	})
}

func (d *realtimeDelegations) enqueue(ctx context.Context, wg *sync.WaitGroup, event realtimevoice.Event) {
	if event.Delegation == nil {
		return
	}
	id := event.Delegation.ID
	if id == "" || d.closed[id] || d.cancelling(id) {
		return
	}
	if event.Kind == realtimevoice.EventDelegationCreated {
		if d.seen[id] && !event.Delegation.Supplement {
			return
		}
		d.seen[id] = true
		d.latestRequest = id
	} else {
		// A withdrawn request must not start work when its decision arrives.
		if d.boundTaskID(id) == "" && slices.ContainsFunc(d.pending, func(queued pendingDelegation) bool {
			return queued.Delegation.ID == id
		}) {
			d.closed[id] = true
			return
		}
	}
	d.pending = append(d.pending, pendingDelegation{event, ctx})
	if len(d.pending) == 1 {
		d.start(wg)
	}
}

func (d *realtimeDelegations) start(wg *sync.WaitGroup) {
	for len(d.pending) > 0 && d.pending[0].ctx.Err() != nil {
		d.pending[0] = pendingDelegation{}
		d.pending = d.pending[1:]
	}
	if len(d.pending) == 0 {
		return
	}
	event := d.pending[0]
	var tasks []agenttask.Task
	if event.Kind == realtimevoice.EventDelegationCancel {
		tasks = d.executor.tasks.Outstanding()
	} else {
		tasks = d.executor.tasks.Updatable()
	}
	candidates := make([]agent.DelegationCandidate, 0, len(tasks))
	for _, task := range tasks {
		candidates = append(candidates, agent.DelegationCandidate{
			ID: task.ID, DelegationID: d.byTask[task.ID], Goal: task.Prompt, Status: task.Status, Kind: task.Kind,
		})
	}
	wg.Go(func() {
		decision, err := d.executor.runtime.DecideRealtimeDelegation(event.ctx, event.Event, candidates)
		d.results <- delegationResult{decision, candidates, err}
	})
}

func (d *realtimeDelegations) apply(wg *sync.WaitGroup, result delegationResult) (endConversation bool, receipt *realtimeToolResult, err error) {
	event, ctx := d.pending[0].Event, d.pending[0].ctx
	d.pending[0] = pendingDelegation{}
	d.pending = d.pending[1:]
	request := event.Delegation
	defer func() {
		if err == nil {
			d.start(wg)
		}
	}()
	if ctx.Err() != nil {
		// A withdrawn function call owns neither a Worker nor a reply.
		return false, nil, nil
	}
	// Session control never owns a Worker or produces task commentary.
	if result.err == nil && result.decision == (agent.DelegationDecision{Action: "end_conversation"}) &&
		event.Kind == realtimevoice.EventDelegationCreated && !request.Supplement && strings.TrimSpace(request.Objective) != "" {
		endConversation = !d.closed[request.ID] && request.ID == d.latestRequest
		d.closed[request.ID] = true
		if event.CallID != "" {
			receipt = &realtimeToolResult{call: event, output: `{"status":"ignored"}`}
			if endConversation {
				receipt.output = `{"status":"ending"}`
			}
		}
	} else if event.CallID != "" {
		// Function transports need exactly one response per call, not one
		// per Worker milestone. Final outcomes use the normal delivery queue.
		receipt = &realtimeToolResult{call: event}
		task, dispatchErr := d.dispatch(ctx, event, result)
		if dispatchErr != nil {
			receipt.isError = true
			receipt.output = `{"error":"Could not apply the request. Do not claim it started or stopped."}`
		} else {
			receipt.output = realtimeToolJSON(map[string]string{"status": "accepted", "action": result.decision.Action})
			if result.decision.Action == "create" {
				// Keep the task link for reconnects without exposing IDs or
				// the helper's rewritten instructions in the wire receipt.
				receipt.created = &task
			}
		}
	} else if err := d.resolve(ctx, event, result); err != nil {
		return false, nil, err
	}
	return endConversation, receipt, nil
}

func (d *realtimeDelegations) resolve(ctx context.Context, event realtimevoice.Event, result delegationResult) error {
	id := event.Delegation.ID
	if event.Kind == realtimevoice.EventDelegationCreated && (d.closed[id] || d.cancelling(id)) {
		return nil
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	task, err := d.dispatch(ctx, event, result)
	if err != nil {
		// Never expose model output, raw provider errors or task details to speech.
		logging.Warnf("agent", "realtime", "Client delegation not applied: id=%s kind=%s model_error=%t", id, event.Kind, result.err != nil)
		zh := strings.HasPrefix(strings.ToLower(d.executor.runtime.ConfigSnapshot().LocaleOrDefault()), "zh")
		if event.Kind == realtimevoice.EventDelegationCancel {
			message := "I couldn't confirm that the work stopped."
			if zh {
				message = "我没能确认任务是否已停止。"
			}
			if _, err := d.session.SendCommentary(ctx, message, "failed", ""); err != nil {
				return err
			}
			// A progress signal may have been consumed during routing.
			return d.reportProgress(ctx)
		}
		if event.Delegation.Supplement && d.boundTaskID(id) != "" {
			// A failed correction must not close the original Worker's result channel.
			_, err := d.session.SendCommentary(ctx, "I couldn't apply that change.", "failed", "")
			return err
		}
		d.closed[id] = true
		message := "I couldn't start or update that work."
		if zh {
			message = "我没能启动或更新这项任务。"
		}
		_, err = d.session.SendCommentary(ctx, message, "failed", id)
		return err
	}
	previous := d.byTask[task.ID]
	delete(d.reported, task.ID)
	if event.Kind == realtimevoice.EventDelegationCancel {
		d.closed[id] = true
		delete(d.byTask, task.ID)
	} else {
		d.byTask[task.ID] = id
		if previous == id {
			return nil // Supplement to a Live delegation, not a replacement ID.
		}
	}
	// A goal update takes over the existing Worker. Retire its old remote
	// delegation, not the Worker, and ignore any cancellation echo.
	return d.retire(ctx, previous)
}

func (d *realtimeDelegations) retire(ctx context.Context, id string) error {
	if id == "" || d.closed[id] {
		return nil
	}
	d.closed[id] = true
	if sender, ok := d.session.(realtimevoice.DelegationCanceller); ok {
		return sender.CancelDelegation(ctx, id)
	}
	return nil
}

func (d *realtimeDelegations) dispatch(ctx context.Context, event realtimevoice.Event, result delegationResult) (agenttask.Task, error) {
	invalid := errors.New("invalid delegation target or action")
	if result.err != nil || d.executor.tasks == nil {
		return agenttask.Task{}, invalid
	}
	choice := result.decision
	request := event.Delegation
	knownTarget := slices.ContainsFunc(result.candidates, func(task agent.DelegationCandidate) bool { return task.ID == choice.TaskID })
	if event.Kind == realtimevoice.EventDelegationCancel {
		if choice.Action != "cancel" || !knownTarget {
			return agenttask.Task{}, invalid
		}
		// An ID-only cancellation cannot be guessed. When a binding exists
		// the model may not redirect it to a different task.
		if d.byTask[choice.TaskID] != request.ID && (d.seen[request.ID] ||
			(request.Objective == "" && request.Reason == "" && len(request.Context) == 0)) {
			return agenttask.Task{}, invalid
		}
		task, _, err := d.executor.tasks.Cancel(choice.TaskID)
		return task, err
	}
	if (request.FromTranscript || event.CallID != "") && choice.Action == "cancel" && knownTarget && request.Objective != "" {
		// A new delegation can itself request a stop. Don't withdraw a
		// result that won the race with the routing decision.
		return d.executor.tasks.CancelUnfinished(choice.TaskID)
	}
	if request.Objective == "" || choice.Task == "" {
		return agenttask.Task{}, invalid
	}
	if request.Supplement {
		if taskID := d.boundTaskID(request.ID); taskID != "" && (choice.Action != "update" || choice.TaskID != taskID) {
			return agenttask.Task{}, invalid
		}
	}
	cause := agenttask.Cause{TurnID: request.TurnID, ResponseID: event.ResponseID, ItemID: event.ItemID, CallID: request.ID}
	switch {
	case choice.Action == "create" && choice.TaskID == "":
		return d.executor.createTask(agenttask.WithCause(ctx, cause), choice.Kind, choice.Task)
	case choice.Action == "update" && knownTarget:
		return d.executor.tasks.UpdateWithCause(choice.TaskID, choice.Task, cause)
	default:
		return agenttask.Task{}, invalid
	}
}

// A milestone is best-effort, not a result awaiting playback. Read the
// latest live snapshot so queued progress cannot outlive the work or goal.
func (d *realtimeDelegations) reportProgress(ctx context.Context) error {
	for taskID, id := range d.byTask {
		task, ok := d.executor.tasks.Query(taskID)
		if !ok || task.Status != agenttask.StatusRunning || d.closed[id] || d.cancelling(id) || task.Progress == "" || task.Progress == d.reported[taskID] {
			continue
		}
		if _, err := d.session.SendCommentary(ctx, task.Progress, "in_progress", id); err != nil {
			return err
		}
		d.reported[taskID] = task.Progress
	}
	return nil
}

func (d *realtimeDelegations) report(ctx context.Context, task agenttask.Task, locale string) ([]string, error) {
	id := d.byTask[task.ID]
	if _, canRetire := d.session.(realtimevoice.DelegationCanceller); canRetire && task.Status == agenttask.StatusCancelled {
		// Work can also be stopped outside this conversation, e.g. in the UI.
		if err := d.retire(ctx, id); err != nil {
			return nil, err
		}
	}
	if d.closed[id] {
		id = ""
	}
	// The server phrases the announcement. Preserve the Worker's full answer
	// rather than extracting TTS or reducing it to the first sentences.
	content, status := task.Result, "completed"
	if task.Status == agenttask.StatusFailed || task.Error != "" {
		status = "failed"
	}
	if strings.TrimSpace(content) == "" || task.Status == agenttask.StatusCancelled {
		// Raw errors and cancelled tool traces aren't user-facing text.
		content = spokenRealtimeTaskUpdates([]agenttask.Task{task}, nil, locale)
	}
	ids, err := d.session.SendCommentary(ctx, content, status, id)
	if err != nil {
		return nil, err
	}
	if id != "" {
		d.closed[id] = true
	}
	delete(d.reported, task.ID)
	delete(d.byTask, task.ID)
	return ids, nil
}
