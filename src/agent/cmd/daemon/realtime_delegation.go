package main

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"sync"
	"time"

	"aico-agent/internal/agent"
	"aico-agent/internal/agent/realtimevoice"
	"aico-agent/internal/agenttask"
	"aico-agent/internal/logging"
)

const realtimeDelegateTool = "delegate"

const maxWaitingCandidates = 5

func delegationTool() realtimevoice.Tool {
	return realtimeVoiceToolDefinition(realtimeDelegateTool,
		"Delegate a request, correction, or conversation exit to the client. Include all work to stop and any replacement goal together. Give the user's intent, not a tool name, task ID or routing decision.",
		map[string]any{
			"type": "object",
			"properties": map[string]any{
				"objective": map[string]string{"type": "string", "description": "The current request with all constraints. Copy short phone commands verbatim in the user's language, preserving direction, distance, count and target."},
				"context":   map[string]string{"type": "string", "description": "Relevant earlier conversation needed to resolve references, not new work."},
			},
			"required": []string{"objective"},
		})
}

// The provider owns the call ID. Never take a task ID, action or kind from
// function arguments. The client routes against the current snapshot.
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
	ctx            context.Context // A provider may withdraw a function call before dispatch.
	preview        *agent.VoicePreview
	at             time.Time
	inputGen       uint64
	inputItem      string
	revision       uint64
	revisedCaption string
	settledResult  *delegationResult
	// cancel interrupts the active off-loop routing attempt when a late final
	// transcript supersedes it.
	cancel     func()
	settleable bool
}

// The session loop owns routing order and all mutations. Read-only routing
// runs off-loop so audio continues and the next decision sees the last change.
type realtimeDelegations struct {
	session          realtimevoice.CommentarySender
	executor         realtimeVoiceToolExecutor
	pending          []pendingDelegation
	results          chan *delegationResult
	seen             map[string]bool
	closed           map[string]bool
	byTask           map[string]string
	terminal         map[string]agenttask.Status
	stopResults      chan delegationStop
	voiceStep        transcriptStep
	submittedSteps   []transcriptStep
	input            voiceInput
	inputGen         uint64
	committedItem    string
	committedGen     uint64
	responseInputGen uint64
	lastInputItem    string
	// Only the latest request can end the session. Re-engagement while
	// the router is running invalidates a close, not ordinary task work.
	latestRequest string
	// Only delegations originating in this typed turn inherit its files.
	attachments    []realtimevoice.DelegationAttachment
	attachmentTurn string
}

// This state belongs to the session loop. Partial speech may start a
// read-only capture or veto a shortcut, never authorize a phone input.
type voiceInput struct {
	text      string
	turn      uint64
	gen       uint64
	item      string
	at        time.Time
	final     bool
	tooLong   bool
	attempted bool
	preview   *agent.VoicePreview
}

func (d *realtimeDelegations) resetInput() {
	d.input.preview.Cancel()
	d.input = voiceInput{}
}

// speechStarted separates a new utterance from everything heard before it.
func (d *realtimeDelegations) speechStarted() {
	d.inputGen++
	d.committedItem = ""
	d.committedGen = 0
	d.voiceStep = transcriptStep{}
	d.resetInput()
	for i := range d.pending {
		d.pending[i].settleable = false
	}
}

func (d *realtimeDelegations) noteInputCommitted(itemID string) {
	if itemID == "" || itemID == d.committedItem {
		return
	}
	d.inputGen++
	d.committedItem = itemID
	d.committedGen = d.inputGen
	if d.input.item == itemID {
		d.input.gen = d.committedGen
	}
}

func (d *realtimeDelegations) responseStarted() {
	d.responseInputGen = d.inputGen
}

// A completed reply answered the last complete utterance that started before
// it. Providers without speech_started (for example Gemini) must not pair that
// caption with the next turn's delegation, while an interrupted or older
// response must never wipe a newer turn's transcript.
func (d *realtimeDelegations) finishResponseInput(completed bool) {
	if !completed || !d.input.final {
		return
	}
	if d.input.gen != 0 && d.responseInputGen >= d.input.gen {
		d.resetInput()
	}
}

func (d *realtimeDelegations) observeInput(ctx context.Context, wg *sync.WaitGroup, e realtimevoice.Event) {
	if e.Role != "user" || e.TextSource != "audio" || e.HistoryOnly || ctx.Err() != nil {
		d.resetInput()
		return
	}
	in := &d.input
	if in.final || in.turn != e.AudioTurn || in.item != e.ItemID || time.Since(in.at) > realtimevoice.TranscriptPairWindow {
		d.resetInput()
	}
	if in.gen == 0 {
		if e.ItemID != "" && e.ItemID == d.committedItem {
			in.gen = d.committedGen
		} else {
			d.inputGen++
			in.gen = d.inputGen
			if e.ItemID != "" {
				d.committedItem = e.ItemID
				d.committedGen = d.inputGen
			}
		}
	}
	in.turn, in.item, in.at = e.AudioTurn, e.ItemID, time.Now()
	in.final = e.Kind == realtimevoice.EventTranscriptFinal
	if in.final {
		in.text = e.Text
	} else if e.Revised {
		in.text, in.tooLong = e.Text, false
	} else if !in.tooLong {
		in.text += e.Text
	}
	if in.final || !in.tooLong {
		in.tooLong = len(in.text) > 480
		if in.tooLong {
			in.text = ""
		}
	}
	rt := d.executor.runtime
	if in.tooLong || rt == nil || len(d.pending) != 0 || !rt.CanPrewarmVoice(in.text) {
		in.preview.Cancel()
		in.preview = nil
		return
	}
	if in.final || in.attempted {
		return
	}
	in.attempted = true
	for _, task := range d.executor.tasks.Updatable() {
		if task.Kind != agenttask.KindBackground {
			return
		}
	}
	in.preview = rt.PrewarmVoice(ctx, wg)
}

func (d *realtimeDelegations) takeInput(e *realtimevoice.Event) *agent.VoicePreview {
	if e.Kind != realtimevoice.EventDelegationCreated || e.Delegation == nil || e.Delegation.Supplement {
		return nil
	}
	in := d.input
	if e.AudioTurn != 0 && in.turn != 0 && e.AudioTurn != in.turn {
		return nil
	}
	if time.Since(in.at) > 2*time.Second {
		d.resetInput()
		return nil
	}
	d.input = voiceInput{}
	if !e.Delegation.FromTranscript && (in.text != "" || in.tooLong) {
		request := *e.Delegation
		request.CallerTooLong = request.CallerTooLong || in.tooLong
		request.CallerText, request.CallerPartial = in.text, !in.final
		e.Delegation = &request
	}
	return in.preview
}

// A single utterance can yield both a final transcript and a delegation, in
// either order. Keep only the current pairing, never a cache of recent words.
// Without an audio turn ID, pair the next matching event for a short interval.
type transcriptStep struct {
	command  string
	turn     uint64
	gen      uint64
	item     string
	at       time.Time
	taskID   string // Empty when the delegation arrived first.
	reported bool
	final    bool // A completed caption, even if no local rule matched.
}

func (s transcriptStep) matches(turn uint64, command string) bool {
	if command == "" || s.command != command {
		return false
	}
	if s.turn != 0 && turn != 0 {
		return s.turn == turn
	}
	return time.Since(s.at) < realtimevoice.TranscriptPairWindow
}

func (s transcriptStep) matchesDelegation(turn uint64, command string, currentGen uint64) bool {
	if !s.matches(turn, command) {
		return false
	}
	if s.turn == 0 || turn == 0 {
		if s.gen != 0 && currentGen != 0 && s.gen != currentGen {
			return false
		}
	}
	return true
}

func (d *realtimeDelegations) pruneSubmittedSteps() {
	kept := d.submittedSteps[:0]
	for _, s := range d.submittedSteps {
		if time.Since(s.at) < realtimevoice.TranscriptPairWindow {
			kept = append(kept, s)
		}
	}
	d.submittedSteps = kept
}

func (d *realtimeDelegations) startTranscriptStep(ctx context.Context, event realtimevoice.Event) {
	if event.Kind != realtimevoice.EventTranscriptFinal || !event.Final || event.Role != "user" || event.TextSource != "audio" {
		return
	}
	if event.ItemID != "" && event.ItemID == d.lastInputItem {
		return
	}
	gen := d.inputGen
	if d.input.item == event.ItemID && d.input.gen != 0 {
		gen = d.input.gen
	} else if event.ItemID != "" && event.ItemID == d.committedItem && d.committedGen != 0 {
		gen = d.committedGen
	} else if event.ItemID != "" || d.input.gen == 0 {
		d.inputGen++
		gen = d.inputGen
		if event.ItemID != "" {
			d.committedItem = event.ItemID
			d.committedGen = gen
		}
	}
	d.lastInputItem = event.ItemID
	previous := d.voiceStep
	d.voiceStep = transcriptStep{final: true, gen: gen, item: event.ItemID, at: time.Now()}
	if event.HistoryOnly || event.SyntheticFinal || ctx.Err() != nil || d.executor.tasks == nil || d.executor.runtime == nil {
		return
	}
	if len(d.pending) != 0 {
		d.settleRouting(event)
		return
	}
	action, ok := d.executor.runtime.MatchVoiceTranscript(event.Text)
	if !ok || previous.taskID == "" && previous.matches(event.AudioTurn, action.Step.Command) {
		return
	}
	if action.MayAnswerHandoff(d.waitingCandidates()) {
		return
	}
	// The idle check and enqueue must be atomic. An occupied phone needs
	// ordinary routing, never an implicit append to a different GUI goal.
	task, err := d.executor.tasks.SubmitIfIdle(agenttask.Request{
		Kind: agenttask.KindGUI, Prompt: action.Task, FirstStep: action.Step,
		Cause: agenttask.Cause{ItemID: event.ItemID, ResponseID: event.ResponseID},
	})
	if err != nil {
		return
	}
	submitted := transcriptStep{command: action.Step.Command, turn: event.AudioTurn, gen: gen, item: event.ItemID, at: time.Now(), taskID: task.ID, final: true}
	d.voiceStep = submitted
	d.pruneSubmittedSteps()
	d.submittedSteps = append(d.submittedSteps, submitted)
	d.latestRequest = ""
	_ = logging.LogEvent(logging.Info, "agent", "realtime", "delegation_route",
		logging.Field{Key: "route", Value: "local"}, logging.Field{Key: "reason", Value: "transcript"},
		logging.Field{Key: "outcome", Value: "applied"}, logging.Field{Key: "task_id", Value: task.ID})
}

// A confirmed command runs whether its transcript arrives before or after the
// delegation, as long as it agrees with the pending objective on the same
// utterance. A contradicting same-utterance transcript increments p.revision so
// apply() discards any stale result (even one already queued in d.results) and
// re-routes with the caller's confirmed words.
func (d *realtimeDelegations) settleRouting(event realtimevoice.Event) {
	p := &d.pending[0]
	if !p.settleable || len(d.pending) != 1 || p.ctx.Err() != nil || time.Since(p.at) >= realtimevoice.TranscriptPairWindow {
		return
	}
	if event.AudioTurn != 0 && p.AudioTurn != 0 && event.AudioTurn != p.AudioTurn {
		return
	}
	if event.ItemID != "" && p.inputItem != "" && event.ItemID != p.inputItem {
		return
	}
	if p.inputGen != 0 && d.input.gen != 0 && d.input.gen != p.inputGen {
		return
	}
	sameUtterance := (event.AudioTurn != 0 && p.AudioTurn != 0 && event.AudioTurn == p.AudioTurn) ||
		(event.ItemID != "" && p.inputItem != "" && event.ItemID == p.inputItem) ||
		(p.inputGen != 0 && d.input.gen != 0 && d.input.gen == p.inputGen)
	candidates := d.candidates(p.Event)
	action, ok := d.executor.runtime.MatchVoiceTranscript(event.Text)
	if ok && d.executor.runtime.CanSettleDelegation(p.Event.Delegation.Objective, action) &&
		action.CanStart(candidates) && !action.MayAnswerHandoff(candidates) {
		p.settleable = false
		d.resetInput()
		p.revision++
		settled := delegationResult{actions: []agent.DelegationAction{action}, candidates: candidates, revision: p.revision}
		p.settledResult = &settled
		p.revisedCaption = ""
		logging.Infof("agent", "realtime", "delegation_guard reason=transcript_settled delegation_id=%s", p.Delegation.ID)
		if p.cancel != nil {
			p.cancel()
		}
		return
	}
	if p.Event.Delegation.CallerText == "" || p.Event.Delegation.CallerPartial {
		if sameUtterance || d.executor.runtime.CaptionContradictsObjective(event.Text, p.Event.Delegation.Objective) {
			p.settleable = false
			d.resetInput()
			p.revision++
			p.revisedCaption = event.Text
			p.settledResult = nil
			logging.Infof("agent", "realtime", "delegation_guard reason=transcript_revised delegation_id=%s", p.Delegation.ID)
			if p.cancel != nil {
				p.cancel()
			}
		}
	}
}

// A native delegation can take over the Worker's result channel. A function
// call still needs its normal receipt and continuation, even for an echo.
// It returns the task that already owns the command, if any.
func (d *realtimeDelegations) matchTranscriptStep(event realtimevoice.Event) string {
	request := event.Delegation
	if request == nil || request.ID == "" || request.TargetID != "" || request.Supplement || d.seen[request.ID] || d.closed[request.ID] || d.cancelling(request.ID) {
		return ""
	}
	command := d.executor.runtime.VoiceCommandKey(request.Objective)
	d.pruneSubmittedSteps()
	matchedIdx := -1
	for i := len(d.submittedSteps) - 1; i >= 0; i-- {
		if d.submittedSteps[i].matchesDelegation(event.AudioTurn, command, d.inputGen) {
			matchedIdx = i
			break
		}
	}
	if matchedIdx < 0 {
		step := d.voiceStep
		// A normal delegation after an unmatched final belongs to the
		// previous utterance. Do not spend the next user's repeat on it.
		if step.final && time.Since(step.at) < realtimevoice.TranscriptPairWindow {
			d.voiceStep = transcriptStep{}
		} else {
			d.voiceStep = transcriptStep{command: command, turn: event.AudioTurn, at: time.Now()}
		}
		return ""
	}
	step := d.submittedSteps[matchedIdx]
	d.submittedSteps = slices.Delete(d.submittedSteps, matchedIdx, matchedIdx+1)
	if d.voiceStep.taskID == step.taskID {
		d.voiceStep = transcriptStep{}
	}
	if event.AudioTurn == 0 || d.input.turn == 0 || d.input.turn == event.AudioTurn {
		d.resetInput()
	}
	d.seen[request.ID] = true
	if event.CallID == "" {
		if step.reported || d.byTask[step.taskID] != "" {
			d.closed[request.ID] = true
		} else {
			d.byTask[step.taskID] = request.ID
		}
	}
	logging.Infof("agent", "realtime", "delegation_guard reason=transcript_echo task_id=%s delegation_id=%s", step.taskID, request.ID)
	return step.taskID
}

type delegationResult struct {
	actions    []agent.DelegationAction
	candidates []agent.DelegationCandidate
	err        error
	helperTime time.Duration
	revision   uint64
}

// Only known action names may appear in logs or receipts. The helper can
// return arbitrary text even in the action field of a rejected plan.
func (r delegationResult) actionNames() []string {
	names := make([]string, 0, len(r.actions))
	for _, op := range r.actions {
		switch op.Action {
		case "create", "update", "cancel", "end_conversation":
			names = append(names, op.Action)
		default:
			names = append(names, "invalid")
		}
	}
	return names
}

func (r delegationResult) route() string {
	if len(r.actions) == 1 && r.actions[0].Step != nil {
		if r.actions[0].Local {
			return "local"
		}
		return "helper_step"
	}
	return "helper"
}

func (r delegationResult) log(event realtimevoice.Event, outcome, reason string) {
	level := logging.Info
	if outcome == "failed" {
		level = logging.Warn
	}
	_ = logging.LogEvent(level, "agent", "realtime", "delegation_route",
		logging.Field{Key: "route", Value: r.route()},
		logging.Field{Key: "delegation_id", Value: event.Delegation.ID},
		logging.Field{Key: "kind", Value: event.Kind},
		logging.Field{Key: "function_call", Value: event.CallID != ""},
		logging.Field{Key: "candidates", Value: len(r.candidates)},
		logging.Field{Key: "helper_ms", Value: r.helperTime.Milliseconds()},
		logging.Field{Key: "actions", Value: strings.Join(r.actionNames(), ",")},
		logging.Field{Key: "outcome", Value: outcome},
		logging.Field{Key: "reason", Value: reason})
}

func newRealtimeDelegations(session realtimevoice.CommentarySender, executor realtimeVoiceToolExecutor) realtimeDelegations {
	return realtimeDelegations{
		session: session, executor: executor, results: make(chan *delegationResult, 1),
		seen: make(map[string]bool), closed: make(map[string]bool), byTask: make(map[string]string),
		terminal: make(map[string]agenttask.Status), stopResults: make(chan delegationStop),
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

// waitingTakeover reports whether work bound to the request still waits for the user.
func (d *realtimeDelegations) waitingTakeover(id string) bool {
	return slices.ContainsFunc(d.executor.tasks.Takeovers(), func(task agenttask.Task) bool {
		return d.byTask[task.ID] == id
	})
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
	if id == "" || d.cancelling(id) {
		return
	}
	// A delivered reply closes commentary, but its takeover may still wait.
	// Once that is settled too, a late cancel has nothing left to stop.
	if d.closed[id] && (event.Kind != realtimevoice.EventDelegationCancel || !d.waitingTakeover(id)) {
		return
	}
	if event.Kind == realtimevoice.EventDelegationCreated {
		if d.seen[id] && !event.Delegation.Supplement {
			return
		}
		d.seen[id] = true
		d.latestRequest = id
		// Bind the files now: a newer message can replace them while this
		// request waits for an earlier decision.
		if event.Delegation.TurnID != "" && event.Delegation.TurnID == d.attachmentTurn {
			event.Delegation.Attachments = d.attachments
		}
	} else {
		// A withdrawn request must not start work when its decision arrives.
		if d.boundTaskID(id) == "" && slices.ContainsFunc(d.pending, func(queued pendingDelegation) bool {
			return queued.Delegation.ID == id
		}) {
			d.closed[id] = true
			return
		}
	}
	inGen, inItem := d.input.gen, d.input.item
	if inGen == 0 {
		inGen, inItem = d.committedGen, d.committedItem
	}
	preview := d.takeInput(&event)
	d.pending = append(d.pending, pendingDelegation{
		Event:      event,
		ctx:        ctx,
		preview:    preview,
		at:         time.Now(),
		inputGen:   inGen,
		inputItem:  inItem,
		settleable: event.Kind == realtimevoice.EventDelegationCreated && event.Delegation.TargetID == "" && !event.Delegation.Supplement,
	})
	if len(d.pending) == 1 {
		d.start(wg)
	}
}

func (d *realtimeDelegations) waitingCandidates() []agent.DelegationCandidate {
	return d.waitingCandidatesFor("")
}

func (d *realtimeDelegations) waitingCandidatesFor(target string) []agent.DelegationCandidate {
	// A takeover never expires. Offer the same recent questions and choices
	// to transcript matching and to the delegation router.
	waiting := d.executor.tasks.Takeovers()
	if target != "" {
		waiting = slices.DeleteFunc(waiting, func(task agenttask.Task) bool { return d.byTask[task.ID] != target })
	}
	var candidates []agent.DelegationCandidate
	for _, task := range waiting[max(0, len(waiting)-maxWaitingCandidates):] {
		question := task.Takeover.Instruction
		var options []string
		for _, option := range task.Takeover.Options {
			question += "\n" + option.Label
			if label := strings.TrimSpace(option.Label); label != "" {
				options = append(options, label)
			}
		}
		candidates = append(candidates, agent.DelegationCandidate{
			ID: task.ID, DelegationID: target, Goal: task.Prompt, Status: agent.DelegationWaiting, Kind: task.Kind,
			Question: question, TakeoverType: task.Takeover.Type, Options: options,
		})
	}
	return candidates
}

func (d *realtimeDelegations) candidates(event realtimevoice.Event) []agent.DelegationCandidate {
	var tasks []agenttask.Task
	if event.Kind == realtimevoice.EventDelegationCancel {
		tasks = d.executor.tasks.Outstanding()
		// A wait outlives its finished notification. Keep a bound wait even
		// when it falls outside the recent candidates offered for new goals.
		for _, task := range d.executor.tasks.Takeovers() {
			if d.byTask[task.ID] == event.Delegation.ID {
				tasks = slices.DeleteFunc(tasks, func(t agenttask.Task) bool { return t.ID == task.ID })
				tasks = append(tasks, task)
				break
			}
		}
	} else {
		tasks = d.executor.tasks.Updatable()
	}
	candidates := make([]agent.DelegationCandidate, 0, len(tasks))
	for _, task := range tasks {
		if target := event.Delegation.TargetID; target != "" && d.byTask[task.ID] != target {
			continue
		}
		candidate := agent.DelegationCandidate{
			ID: task.ID, DelegationID: d.byTask[task.ID], Goal: task.Prompt, Status: task.Status, Kind: task.Kind,
		}
		if task.Takeover != nil && candidate.DelegationID == event.Delegation.ID && event.Kind == realtimevoice.EventDelegationCancel {
			candidate.Status = agent.DelegationWaiting
		}
		candidates = append(candidates, candidate)
	}
	if event.Kind == realtimevoice.EventDelegationCreated {
		candidates = append(candidates, d.waitingCandidatesFor(event.Delegation.TargetID)...)
	}
	return candidates
}

func (d *realtimeDelegations) start(wg *sync.WaitGroup) {
	for len(d.pending) > 0 {
		head := &d.pending[0]
		if head.ctx.Err() == nil && !(head.Kind == realtimevoice.EventDelegationCreated && d.closed[head.Delegation.ID]) {
			break
		}
		head.preview.Cancel()
		d.pending[0] = pendingDelegation{}
		d.pending = d.pending[1:]
	}
	if len(d.pending) == 0 {
		return
	}
	p := &d.pending[0]
	event := p.Event
	parentCtx := p.ctx
	preview := p.preview
	p.preview = nil
	rev := p.revision
	candidates := d.candidates(event)
	runCtx, cancel := context.WithCancel(parentCtx)
	p.cancel = cancel
	wg.Go(func() {
		defer cancel()
		start := time.Now()
		actions, err := d.executor.runtime.DecideRealtimeDelegationWithPreview(runCtx, event, candidates, preview)
		d.results <- &delegationResult{actions: actions, candidates: candidates, err: err, helperTime: time.Since(start), revision: rev}
	})
}

func (d *realtimeDelegations) apply(wg *sync.WaitGroup, result *delegationResult) (endConversation bool, receipt *realtimeToolResult, err error) {
	p := &d.pending[0]
	if result.revision != p.revision {
		if p.settledResult != nil {
			settled := *p.settledResult
			settled.helperTime = result.helperTime
			p.settledResult = nil
			*result = settled
		} else if p.revisedCaption != "" && p.ctx.Err() == nil &&
			!(p.Kind == realtimevoice.EventDelegationCreated && (d.closed[p.Delegation.ID] || d.cancelling(p.Delegation.ID))) {
			req := *p.Delegation
			req.CallerText, req.CallerPartial = p.revisedCaption, false
			p.Delegation = &req
			p.revisedCaption = ""
			d.start(wg)
			return false, nil, nil
		}
	}
	event, ctx := d.pending[0].Event, d.pending[0].ctx
	d.pending[0] = pendingDelegation{}
	d.pending = d.pending[1:]
	request := event.Delegation
	defer func() {
		if err == nil {
			d.start(wg)
		}
	}()
	if ctx.Err() != nil || (event.Kind == realtimevoice.EventDelegationCreated && (d.closed[request.ID] || d.cancelling(request.ID))) {
		// A withdrawn request owns neither a Worker nor a reply.
		result.log(event, "ignored", "withdrawn")
		return false, nil, nil
	}
	if request.TargetID == "" && result.err == nil && result.actions != nil && len(result.actions) == 0 {
		result.log(event, "noop", "")
		// Keep existing bindings open, including for supplements and a
		// cancellation that selected nothing. No task result is due.
		if event.CallID != "" {
			return false, &realtimeToolResult{call: event, output: `{"status":"noop"}`}, nil
		}
		return false, nil, nil
	}
	// Session control never owns a Worker or produces task commentary.
	if result.err == nil && len(result.actions) == 1 && result.actions[0] == (agent.DelegationAction{Action: "end_conversation"}) &&
		event.Kind == realtimevoice.EventDelegationCreated && request.TargetID == "" && !request.Supplement && strings.TrimSpace(request.Objective) != "" {
		endConversation = request.ID == d.latestRequest
		d.closed[request.ID] = true
		if endConversation {
			result.log(event, "applied", "")
		} else {
			result.log(event, "ignored", "stale")
		}
		if event.CallID != "" {
			receipt = &realtimeToolResult{call: event, output: `{"status":"ignored"}`}
			if endConversation {
				receipt.output = `{"status":"ending"}`
			}
		}
		return endConversation, receipt, nil
	}

	task, dispatchErr := d.dispatch(ctx, event, result)
	switch {
	case result.err != nil:
		result.log(event, "failed", agent.DelegationFailureReason(result.err))
	case errors.Is(dispatchErr, errInvalidDelegationPlan):
		result.log(event, "failed", "invalid_plan")
	case dispatchErr != nil:
		result.log(event, "failed", "task_rejected")
	case result.actions[len(result.actions)-1].Action == "create" && task.GoalRevision > 1:
		// A new task always starts at revision 1. The manager appended this
		// goal instead; logs, receipts and reconnects must reflect the update.
		result.actions[len(result.actions)-1] = agent.DelegationAction{Action: "update", TaskID: task.ID}
		result.log(event, "applied", "gui_append")
	default:
		result.log(event, "applied", "")
	}
	if event.CallID != "" {
		return false, result.receipt(event, task, dispatchErr), nil
	}
	if dispatchErr != nil {
		return false, nil, d.reportRoutingFailure(ctx, event)
	}
	return false, nil, d.bind(ctx, event, result.actions, task)
}

func (r delegationResult) receipt(event realtimevoice.Event, task agenttask.Task, err error) *realtimeToolResult {
	receipt := &realtimeToolResult{call: event}
	if err != nil {
		receipt.isError = true
		receipt.output = `{"error":"The latest request was not submitted. Earlier work is unaffected. Do not infer its outcome."}`
		return receipt
	}
	names := r.actionNames()
	if len(names) == 1 {
		receipt.output = realtimeToolJSON(map[string]string{"status": "accepted", "action": names[0]})
	} else {
		receipt.output = realtimeToolJSON(map[string]any{"status": "accepted", "actions": names})
	}
	if names[len(names)-1] == "create" {
		// Keep the task link for reconnects without exposing IDs or
		// the helper's rewritten instructions in the wire receipt. Only
		// the queued task needs to retain the screenshot guard.
		task.FirstStep = nil
		receipt.created = &task
	}
	return receipt
}

func (d *realtimeDelegations) reportRoutingFailure(ctx context.Context, event realtimevoice.Event) error {
	id := event.Delegation.ID
	zh := strings.HasPrefix(strings.ToLower(d.executor.runtime.ConfigSnapshot().LocaleOrDefault()), "zh")
	if event.Kind == realtimevoice.EventDelegationCancel {
		message := "I couldn't submit the stop request. This does not tell us whether the earlier work finished."
		if zh {
			message = "这次停止请求没能提交，之前的任务是否已完成要以实际结果为准。"
		}
		_, err := d.session.SendCommentary(ctx, message, "failed", "")
		return err
	}
	if event.Delegation.Supplement && d.boundTaskID(id) != "" {
		id = "" // Keep the original Worker's result channel open.
	} else {
		d.closed[id] = true
		d.terminal[id] = agenttask.StatusFailed
	}
	message := "I couldn't submit the latest request. Earlier work is unaffected."
	if zh {
		message = "这次新请求没能提交，不影响之前的任务。"
	}
	_, err := d.session.SendCommentary(ctx, message, "failed", id)
	return err
}

func (d *realtimeDelegations) bind(ctx context.Context, event realtimevoice.Event, actions []agent.DelegationAction, task agenttask.Task) error {
	id := event.Delegation.ID
	if event.Kind == realtimevoice.EventDelegationCancel {
		d.closed[id] = true // Don't echo the provider's own cancellation.
	}
	// Only the surviving goal owns the new delegation. Detach every stopped
	// Worker so its eventual cancellation can't close the replacement channel.
	for _, op := range actions {
		if event.Delegation.TargetID != "" && op.Continues != "" {
			d.closed[event.Delegation.TargetID] = true
			delete(d.byTask, op.Continues)
		}
		if op.Action != "cancel" {
			continue
		}
		previous := d.byTask[op.TaskID]
		delete(d.byTask, op.TaskID)
		if err := d.retire(ctx, previous); err != nil {
			return err
		}
	}
	if actions[len(actions)-1].Action == "cancel" {
		// There's no new Worker to close this request. Actual stop results
		// arrive via the normal session-wide terminal notifications.
		return d.retire(ctx, id)
	}
	previous := d.byTask[task.ID]
	d.byTask[task.ID] = id
	if previous == id {
		return nil // Supplement to a Live delegation, not a replacement ID.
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

var errInvalidDelegationPlan = errors.New("invalid delegation target or action")

func (d *realtimeDelegations) dispatch(ctx context.Context, event realtimevoice.Event, result *delegationResult) (agenttask.Task, error) {
	if result.err != nil || len(result.actions) == 0 || d.executor.tasks == nil || ctx.Err() != nil {
		return agenttask.Task{}, errInvalidDelegationPlan
	}
	request := event.Delegation
	withdrawal := event.Kind == realtimevoice.EventDelegationCancel
	if !withdrawal && strings.TrimSpace(request.Objective) == "" {
		return agenttask.Task{}, errInvalidDelegationPlan
	}
	last := result.actions[len(result.actions)-1]
	if request.TargetID != "" {
		// Recheck ownership after the helper returns. The task may have
		// finished, or been withdrawn, while the correction was in flight.
		bound := d.boundTaskID(request.TargetID)
		if bound == "" || (d.closed[request.TargetID] && !d.waitingTakeover(request.TargetID)) {
			return agenttask.Task{}, errInvalidDelegationPlan
		}
		first := result.actions[0]
		revises := len(result.actions) == 1 && last.Action == "update" && last.TaskID == bound
		resumes := len(result.actions) == 1 && last.Action == "create" && last.Continues == bound
		replaces := len(result.actions) == 2 && first.Action == "cancel" && first.TaskID == bound && last.Action == "create"
		if !(revises || resumes || replaces) {
			return agenttask.Task{}, errInvalidDelegationPlan
		}
	}
	if request.Supplement {
		if bound := d.boundTaskID(request.ID); bound != "" && (len(result.actions) != 1 || last.Action != "update" || last.TaskID != bound) {
			return agenttask.Task{}, errInvalidDelegationPlan
		}
	}
	known := make(map[string]bool, len(result.candidates))
	waiting := make(map[string]bool)
	for _, candidate := range result.candidates {
		if candidate.Status == agent.DelegationWaiting {
			waiting[candidate.ID] = true
		} else {
			known[candidate.ID] = true
		}
	}
	var stops, settled []string
	var updateID string
	var next *agenttask.Request
	for i, op := range result.actions {
		if op.Continues != "" && (op.Action != "create" || !waiting[op.Continues] || slices.Contains(settled, op.Continues)) {
			return agenttask.Task{}, errInvalidDelegationPlan
		}
		if withdrawal && d.byTask[op.TaskID] != request.ID && (d.seen[request.ID] ||
			(request.Objective == "" && request.Reason == "" && len(request.Context) == 0)) {
			return agenttask.Task{}, errInvalidDelegationPlan
		}
		if op.Action == "cancel" && waiting[op.TaskID] && op.Task == "" && op.Kind == "" && !slices.Contains(settled, op.TaskID) {
			settled = append(settled, op.TaskID)
			continue
		}
		if op.Action == "cancel" {
			if !known[op.TaskID] || op.Task != "" || op.Kind != "" {
				return agenttask.Task{}, errInvalidDelegationPlan
			}
			stops = append(stops, op.TaskID)
			continue
		}
		// One delegation can own only one ongoing progress/result channel.
		if withdrawal || i != len(result.actions)-1 || op.Task == "" {
			return agenttask.Task{}, errInvalidDelegationPlan
		}
		switch {
		case op.Action == "create" && op.TaskID == "":
			if op.Continues != "" {
				req, err := d.executor.tasks.SpokenAnswer(op.Continues, request.Objective, d.executor.runtime.TaskRequest)
				if err != nil {
					return agenttask.Task{}, err
				}
				next = &req
				settled = append(settled, op.Continues)
				break
			}
			req, err := d.executor.taskRequest(op.Kind, op.Task)
			if err != nil {
				return agenttask.Task{}, errInvalidDelegationPlan
			}
			if len(result.actions) == 1 && !request.Supplement && req.Kind == agenttask.KindGUI && op.CanStart(result.candidates) {
				req.FirstStep = op.Step
			}
			next = &req
		case op.Action == "update" && known[op.TaskID]:
			updateID = op.TaskID
			next = &agenttask.Request{Prompt: op.Task}
		default:
			return agenttask.Task{}, errInvalidDelegationPlan
		}
		next.Prompt = withAttachmentPaths(next.Prompt, request.Attachments)
		next.Cause = agenttask.Cause{TurnID: request.TurnID, ResponseID: event.ResponseID, ItemID: event.ItemID, CallID: request.ID}
	}
	if withdrawal && len(stops) == 1 {
		// Only a provider withdrawal can also retract a pending result.
		task, _, err := d.executor.tasks.Cancel(stops[0])
		return task, err
	}
	if next != nil {
		_, next.AllowCommentary = d.session.(realtimevoice.ProgressCommentarySender)
	}
	if request.TargetID != "" {
		// Even when replacing a waiting handoff, never append the new
		// goal to a different GUI Worker or retry it as a local shortcut.
		return d.executor.tasks.ApplyTaskChanges(stops, updateID, next, settled...)
	}
	task, err := d.executor.tasks.ApplyDelegation(stops, updateID, next, settled...)
	if !errors.Is(err, agenttask.ErrTaskFinished) || updateID == "" || len(result.actions) != 1 ||
		request.Supplement || request.ID != d.latestRequest || ctx.Err() != nil {
		return task, err
	}

	// The phone may have become idle while the helper was deciding. Only
	// submit the caller's own shortcut, never the helper's revised old goal.
	old, ok := d.executor.tasks.Query(updateID)
	if !ok || old.Kind != agenttask.KindGUI || old.Status != agenttask.StatusCompleted || old.Takeover != nil ||
		request.CallerPartial || request.CallerTooLong {
		return task, err
	}
	text := request.Objective
	if request.CallerText != "" {
		text = request.CallerText
	}
	action, ok := d.executor.runtime.MatchVoiceTranscript(text)
	if !ok || request.CallerText != "" && d.executor.runtime.VoiceCommandKey(request.Objective) != action.Step.Command {
		return task, err
	}
	handoffs := d.waitingCandidates()
	if action.MayAnswerHandoff(handoffs) {
		return task, err
	}
	task, err = d.executor.tasks.SubmitIfIdle(agenttask.Request{
		Kind: agenttask.KindGUI, Prompt: action.Task, FirstStep: action.Step,
		Cause: next.Cause, AllowCommentary: next.AllowCommentary,
	})
	if err == nil {
		// SubmitIfIdle ruled out another GUI owner. Use the new action and
		// free phone state for the receipt and the step completion wait.
		action.HelperCalls = last.HelperCalls
		result.actions[0], result.candidates = action, handoffs
		logging.Infof("agent", "realtime", "delegation_guard reason=completed_gui_step delegation_id=%s", request.ID)
	}
	return task, err
}

// withAttachmentPaths names every file sent with the request in the goal, so the
// Worker finds them even when the voice model or the helper dropped a path.
func withAttachmentPaths(goal string, files []realtimevoice.DelegationAttachment) string {
	if len(files) == 0 {
		return goal
	}
	goal += "\n\nFiles the user sent with this request:"
	for _, file := range files {
		goal += "\n- " + file.Path
	}
	return goal
}

// Running milestones need an active binding. After reconnect, a finished
// task's queued findings follow the same session-wide route as its result.
func (d *realtimeDelegations) reportProgress(ctx context.Context, task agenttask.Task) (bool, error) {
	id := d.byTask[task.ID]
	if d.cancelling(id) {
		return false, nil
	}
	if d.closed[id] {
		id = ""
	}
	if id == "" && (!task.AnnounceProgress || task.Status == agenttask.StatusRunning) {
		return false, nil
	}
	if sender, ok := d.session.(realtimevoice.ProgressCommentarySender); ok && task.AnnounceProgress {
		err := sender.SendProgressCommentary(ctx, task.Progress, id)
		return err == nil, err
	}
	_, err := d.session.SendCommentary(ctx, task.Progress, "in_progress", id)
	return err == nil, err
}

func (d *realtimeDelegations) report(ctx context.Context, task agenttask.Task, locale string) ([]string, error) {
	id := d.byTask[task.ID]
	if id != "" && task.Status == agenttask.StatusCancelled && d.closed[id] {
		// A targeted stop owns the single reply for the whole operation.
		d.terminal[id] = task.Status
		delete(d.byTask, task.ID)
		return nil, nil
	}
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
		d.terminal[id] = task.Status
	}
	if d.voiceStep.taskID == task.ID {
		d.voiceStep.reported = true
	}
	for i := range d.submittedSteps {
		if d.submittedSteps[i].taskID == task.ID {
			d.submittedSteps[i].reported = true
		}
	}
	if task.Takeover == nil {
		delete(d.byTask, task.ID)
	}
	return ids, nil
}
