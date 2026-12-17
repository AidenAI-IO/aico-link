package main

import (
	"context"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"aico-agent/internal/agent/speech"
	"aico-agent/internal/agenttask"
	"aico-agent/internal/eventqueue"
	"aico-agent/internal/logging"
)

// realtimeTaskEvents owns only the current delivery attempts. The queue owns
// all pending outcomes and retains them across provider and process restarts.
type realtimeTaskEvents struct {
	queue  *eventqueue.Queue
	tasks  *agenttask.Manager
	acking map[string]struct{}
}

func newRealtimeTaskEvents(tasks *agenttask.Manager) *realtimeTaskEvents {
	return &realtimeTaskEvents{queue: tasks.DeliveryQueue(), tasks: tasks}
}

// followDeliveryQueue returns a reader for the manager's current queue. ACKs
// still owed for notices already committed carry over: a reopened queue that
// kept those events settles them instead of offering them again, and a reset
// queue no longer holds them, so acknowledging them does nothing.
func followDeliveryQueue(previous *realtimeTaskEvents, tasks *agenttask.Manager) *realtimeTaskEvents {
	next := newRealtimeTaskEvents(tasks)
	if previous != nil && len(previous.acking) > 0 {
		next.acking = previous.acking
	}
	return next
}

func (e *realtimeTaskEvents) subscribe() <-chan struct{} {
	if e.queue == nil {
		return nil
	}
	return e.queue.Subscribe()
}

func (e *realtimeTaskEvents) initialSignal() <-chan struct{} {
	if e.queue == nil {
		return nil
	}
	ready := make(chan struct{})
	close(ready)
	return ready
}

func (e *realtimeTaskEvents) pending() (out []agenttask.Task) {
	if e.queue == nil {
		return nil
	}
	for _, record := range e.queue.ListPending() {
		if _, settling := e.acking[record.ID]; settling {
			continue
		}
		switch record.Kind {
		case agenttask.EventFinished:
			if task, ok := agenttask.DecodeFinished(record.Event); ok {
				out = append(out, task)
			}
		case agenttask.EventUserAction:
			if task, ok := agenttask.DecodeUserAction(record.Event); ok && e.tasks.ActionDelivery(task.ID, record.ID) == agenttask.ActionNeedsPrompt {
				out = append(out, task)
			}
		}
	}
	return out
}

// Reconcile applies task lifecycle changes to the delivery queue. Reads used
// for batching and send admission have no settlement side effects.
func (e *realtimeTaskEvents) reconcile() {
	if e.queue == nil {
		return
	}
	e.flushAcks()
	for _, record := range e.queue.ListPending() {
		if record.Kind != agenttask.EventUserAction {
			continue
		}
		task, ok := agenttask.DecodeUserAction(record.Event)
		if !ok {
			continue
		}
		var err error
		switch e.tasks.ActionDelivery(task.ID, record.ID) {
		case agenttask.ActionObsolete:
			err = e.queue.Withdraw(record.ID)
		case agenttask.ActionConfirmed:
			err = e.queue.Ack(record.ID)
		}
		if err != nil {
			logging.Warnf("agent", "realtime", "Settle action event %s: %v", record.ID, err)
		}
	}
}

func (e *realtimeTaskEvents) settle(updates []agenttask.Task) {
	if e.queue == nil {
		if e.tasks != nil {
			e.tasks.CompleteTaskUpdateDelivery(updates)
		}
		return
	}
	for _, task := range updates {
		if task.PendingUserAction == nil {
			if e.acking == nil {
				e.acking = make(map[string]struct{})
			}
			e.acking[agenttask.FinishedEventID(task.ID)] = struct{}{}
		}
	}
	e.flushAcks()
}

func (e *realtimeTaskEvents) delivered(updates []agenttask.Task) {
	defer e.settle(updates)
	if e.queue == nil {
		return
	}
	for _, task := range updates {
		if action := task.PendingUserAction; action != nil {
			if err := e.tasks.MarkActionPrompted(task.ID, action.ID); err != nil {
				logging.Warnf("agent", "realtime", "Persist delivered action prompt %s: %v", action.ID, err)
			}
		}
	}
}

func deliveryEventID(task agenttask.Task) string {
	if action := task.PendingUserAction; action != nil {
		return action.ID
	}
	return agenttask.FinishedEventID(task.ID)
}

func (e *realtimeTaskEvents) flushAcks() {
	for id := range e.acking {
		if err := e.queue.Ack(id); err != nil {
			logging.Warnf("agent", "realtime", "Persist acknowledgement for %s: %v", id, err)
			continue
		}
		delete(e.acking, id)
	}
}

func (e *realtimeTaskEvents) resolve(updates []agenttask.Task) []agenttask.Task {
	live := e.pending()
	ids := make(map[string]bool, len(live))
	for _, task := range live {
		ids[deliveryEventID(task)] = true
	}
	out := updates[:0]
	for _, task := range updates {
		if ids[deliveryEventID(task)] {
			out = append(out, task)
		}
	}
	return out
}

// The volatile task manager is also used by standalone callers and tests.
func (e *realtimeTaskEvents) restore(updates []agenttask.Task) {
	if e.queue == nil && e.tasks != nil && len(updates) != 0 {
		restoreRealtimeTaskUpdates(e.tasks, updates)
	}
}

func (e *realtimeTaskEvents) endSession(updates []agenttask.Task) {
	e.restore(updates)
	if e.queue == nil && e.tasks != nil {
		e.tasks.RestoreUserActionTasks(e.tasks.PendingUserActionTasks())
	}
}

// standbyDelivery has the same serial owner as the foreground reader. Only
// the phone I/O runs asynchronously. On activation, join the attempt before
// offering any pending event to the session (including a text-only session).
type standbyDelivery struct {
	attempted map[string]bool
	cancel    context.CancelFunc
	done      <-chan bool
	changed   <-chan struct{}
	task      agenttask.Task
}

func taskNoticeText(task agenttask.Task) string {
	if action := task.PendingUserAction; action != nil {
		return strings.TrimSpace(action.Reason + "\n" + action.Details + "\n" + action.SuggestedAction)
	}
	if task.Error != "" {
		return task.Error
	}
	if text := speech.ExtractText(task.Result); text != "" {
		return text
	}
	if result := strings.TrimSpace(task.Result); result != "" {
		return result
	}
	return string(task.Status) + ": " + task.Prompt
}

// A commentary event has one status and a bounded user-facing body. Leave
// tasks that need another event in the queue until this one has played.
func realtimeCommentaryBatch(tasks []agenttask.Task, unheard map[string]realtimeRetelling, locale string, limit int) (content, status string, count int) {
	var body strings.Builder
	used := 0
	for i, task := range tasks {
		state := "completed"
		switch {
		case realtimeTaskAwaitsUserAction(task):
			state = "in_progress"
		case task.Status == agenttask.StatusFailed || task.Error != "":
			state = "failed"
		}
		if i > 0 && status != state {
			break
		}
		part := spokenRealtimeTaskUpdates(tasks[i:i+1], unheard, locale)
		size := utf8.RuneCountInString(part)
		if i > 0 {
			size++ // separator
		}
		if limit > 0 && used+size > limit {
			if i == 0 {
				return limitRealtimeTaskField(part, limit-1), state, 1
			}
			break
		}
		if i > 0 {
			body.WriteByte(' ')
		}
		body.WriteString(part)
		used += size
		status, count = state, i+1
	}
	return body.String(), status, count
}

// Direct speech and commentary need user-facing content. Never read the
// task prompt, identifiers or raw errors aloud.
func spokenRealtimeTaskUpdates(tasks []agenttask.Task, unheard map[string]realtimeRetelling, locale string) string {
	localized := func(zh, en string) string {
		if strings.HasPrefix(strings.ToLower(locale), "zh") {
			return zh
		}
		return en
	}
	var parts []string
	ask := false
	for _, task := range tasks {
		var text string
		switch {
		case realtimeTaskAwaitsUserAction(task):
			text = speech.FallbackText(taskNoticeText(task))
			text = strings.TrimSpace(text + " " + localized("完成后请告诉我。", "Let me know when you're done."))
		case unheard[task.ID] == realtimeAskToRetell:
			ask = true
			continue
		case task.Status == agenttask.StatusCancelled:
			text = localized("已取消刚才的任务。", "I've canceled the task.")
		case task.Status == agenttask.StatusFailed || task.Error != "":
			text = localized("刚才的任务没能完成。", "I couldn't complete the task.")
		case task.Status == agenttask.StatusCompleted:
			if strings.TrimSpace(task.Result) != "" {
				text = speech.FallbackText(taskNoticeText(task))
			}
			if text == "" {
				text = localized("刚才的任务已完成。", "The task is complete.")
			}
		}
		if text != "" {
			parts = append(parts, text)
		}
	}
	if ask {
		parts = append(parts, classicAskToRetell(locale))
	}
	return strings.Join(parts, " ")
}

func (s *standbyDelivery) finish(events *realtimeTaskEvents) {
	if s.cancel == nil {
		return
	}
	s.cancel()
	s.settle(events, <-s.done)
}

func (s *standbyDelivery) settle(events *realtimeTaskEvents, delivered bool) {
	s.cancel()
	if delivered {
		events.delivered([]agenttask.Task{s.task})
	}
	s.cancel, s.done, s.task = nil, nil, agenttask.Task{}
}

func (s *standbyDelivery) poll(events *realtimeTaskEvents, notify func(context.Context, string) (bool, error)) {
	if events.queue == nil {
		return
	}
	if s.done != nil {
		select {
		case delivered := <-s.done:
			s.settle(events, delivered)
		default:
			return
		}
	} else if s.changed != nil && len(events.acking) == 0 {
		select {
		case <-s.changed:
		default:
			return
		}
	}
	s.changed = events.subscribe()
	events.reconcile()
	// An unavailable route or a rejected command leaves the event for the
	// next activation. Queue changes must not spam the phone with retries.
	attempted := make(map[string]bool)
	for _, task := range events.pending() {
		id := deliveryEventID(task)
		if s.attempted[id] {
			attempted[id] = true
			continue
		}
		if s.done != nil {
			continue
		}
		attempted[id] = true
		body := taskNoticeText(task)
		if body == "" {
			continue
		}
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan bool, 1)
		s.cancel, s.done, s.task = cancel, done, task
		go func() {
			delivered, err := notify(ctx, body)
			if err != nil && ctx.Err() == nil {
				logging.Warnf("agent", "user_agent", "App notification for %s failed: %v", id, err)
			}
			done <- delivered && err == nil
		}()
	}
	s.attempted = attempted
}

// realtimeTaskBatch is session-local. A successful send transfers the batch
// to the response and playback lifecycle. Pending events stay in the queue.
type realtimeTaskBatch struct {
	pending  []agenttask.Task
	ready    bool
	timer    *time.Timer
	deadline <-chan time.Time
}

func (b *realtimeTaskBatch) debounce() {
	b.ready = false
	if b.timer == nil {
		b.timer = time.NewTimer(realtimeTaskResultDebounce)
	} else {
		b.timer.Reset(realtimeTaskResultDebounce)
	}
	b.deadline = b.timer.C
}

func (b *realtimeTaskBatch) expire() {
	b.deadline = nil
	b.ready = true
}

func (b *realtimeTaskBatch) close() {
	if b.timer != nil {
		b.timer.Stop()
	}
}

func (b *realtimeTaskBatch) collect(events *realtimeTaskEvents, inFlight ...[]agenttask.Task) {
	occupied := make(map[string]bool)
	for _, tasks := range append(inFlight, b.pending) {
		for _, task := range tasks {
			occupied[deliveryEventID(task)] = true
		}
	}
	pending := events.pending()
	addedNormal := false
	for _, task := range pending {
		if !occupied[deliveryEventID(task)] {
			b.pending = append(b.pending, task)
			addedNormal = addedNormal || !realtimeTaskAwaitsUserAction(task)
		}
	}
	if addedNormal {
		b.debounce()
	}
	if slices.ContainsFunc(b.pending, realtimeTaskAwaitsUserAction) {
		b.ready = true
	}
}

func (b *realtimeTaskBatch) prepare(events *realtimeTaskEvents) (sending, remaining []agenttask.Task) {
	if events.queue == nil {
		b.pending = events.tasks.BeginTaskUpdateDelivery(b.pending)
		return b.pending, nil
	}
	b.pending = events.resolve(b.pending)
	var urgent, normal []agenttask.Task
	for _, task := range b.pending {
		if realtimeTaskAwaitsUserAction(task) {
			urgent = append(urgent, task)
		} else {
			normal = append(normal, task)
		}
	}
	if len(urgent) != 0 {
		return urgent, normal
	}
	if b.deadline != nil {
		return nil, b.pending
	}
	return normal, nil
}

func (b *realtimeTaskBatch) sent(remaining []agenttask.Task) {
	b.pending = remaining
	b.ready = false
	if len(remaining) != 0 && b.deadline == nil {
		b.ready = true
	}
}
