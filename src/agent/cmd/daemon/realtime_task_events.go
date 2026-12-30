package main

import (
	"context"
	"strings"
	"time"

	"aico-agent/internal/agent"
	"aico-agent/internal/agent/speech"
	"aico-agent/internal/agenttask"
	"aico-agent/internal/eventqueue"
	"aico-agent/internal/logging"
)

// realtimeTaskEvents owns only the current delivery attempts. The queue owns
// pending progress and retains terminal outcomes across process restarts.
type realtimeTaskEvents struct {
	queue  *eventqueue.Queue
	tasks  *agenttask.Manager
	acking map[string]struct{}
}

func newRealtimeTaskEvents(tasks *agenttask.Manager) *realtimeTaskEvents {
	return &realtimeTaskEvents{queue: tasks.DeliveryQueue(), tasks: tasks}
}

func (e realtimeVoiceToolExecutor) taskDelivery(bridge *realtimeChatBridge) *realtimeTaskEvents {
	if e.tasks != nil && bridge != nil && bridge.delivery != nil && bridge.delivery.tasks == e.tasks {
		return bridge.delivery
	}
	return newRealtimeTaskEvents(e.tasks)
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

// Only terminal outcomes participate in batching, playback and phone notices.
func (e *realtimeTaskEvents) pending() (out []agenttask.Task) {
	if e.queue == nil {
		return nil
	}
	for _, record := range e.queue.ListPending() {
		if _, settling := e.acking[record.ID]; settling {
			continue
		}
		if task, ok := agenttask.DecodeFinished(record.Event); ok {
			out = append(out, task)
		}
	}
	return out
}

func (e *realtimeTaskEvents) reconcile() {
	if e.queue == nil {
		return
	}
	for id := range e.acking {
		e.acknowledge(id)
	}
}

func (e *realtimeTaskEvents) acknowledge(id string) {
	if err := e.tasks.AckDelivery(e.queue, id); err != nil {
		logging.Warnf("agent", "realtime", "Persist acknowledgement for %s: %v", id, err)
		if e.acking == nil {
			e.acking = make(map[string]struct{})
		}
		e.acking[id] = struct{}{}
		return
	}
	delete(e.acking, id)
}

func (e *realtimeTaskEvents) delivered(updates []agenttask.Task) {
	if e.queue == nil {
		if e.tasks != nil {
			e.tasks.CompleteTaskUpdateDelivery(updates)
		}
		return
	}
	for _, task := range updates {
		e.acknowledge(deliveryEventID(task))
	}
}

func deliveryEventID(task agenttask.Task) string {
	return agenttask.FinishedEventID(task.ID)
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
		e.tasks.RestoreTerminalTasks(updates)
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
	record    func(agenttask.Task)
}

func taskNoticeText(task agenttask.Task) string {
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

// pushUpdates settles each event after a successful write. A nil handler
// leaves that kind pending, e.g. for batched results that require playback.
// Progress can also be deferred per task when its Live delegation is absent.
func (e *realtimeTaskEvents) pushUpdates(progress func(agenttask.Task) (bool, error), finished func(agenttask.Task) error) error {
	if e.queue == nil {
		if finished == nil {
			return nil
		}
		pending := e.tasks.BeginTaskUpdateDelivery(e.tasks.DrainTerminalTasks())
		for i, task := range pending {
			if err := finished(task); err != nil {
				e.restore(pending[i:])
				return err
			}
			e.delivered(pending[i : i+1])
		}
		return nil
	}
	// A task can finish between two ResolveProgress calls, making an
	// unbound finding eligible for session-wide delivery. Retry from the
	// first deferred finding on the next wake rather than overtaking it.
	deferred := make(map[string]bool)
	for _, record := range e.queue.ListPending() {
		if _, settling := e.acking[record.ID]; settling {
			continue
		}
		switch {
		case record.Kind == agenttask.EventProgress && progress != nil:
			task, ok := e.tasks.ResolveProgress(record.Event)
			if !ok || deferred[task.ID] {
				continue
			}
			sent, err := progress(task)
			if err != nil {
				return err
			}
			if !sent {
				if task.AnnounceProgress {
					deferred[task.ID] = true
				}
				continue
			}
		case record.Kind == agenttask.EventFinished && finished != nil:
			task, ok := agenttask.DecodeFinished(record.Event)
			if !ok || deferred[task.ID] {
				continue
			}
			if err := finished(task); err != nil {
				return err
			}
		default:
			continue
		}
		// A new milestone or final result may have arrived during the write.
		e.acknowledge(record.ID)
	}
	return nil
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

// recordStandbyResult shows a result the phone was only notified about as a
// reply in the conversation.
func recordStandbyResult(server *agent.Server) func(agenttask.Task) {
	return func(task agenttask.Task) {
		if server == nil {
			return
		}
		server.BroadcastMessage(agent.Message{Type: "assistant", RequestID: deliveryEventID(task), Content: taskNoticeText(task), Source: "worker", Timestamp: time.Now()})
	}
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
		// A notification disappears, so the conversation keeps the result.
		committed, _ := events.tasks.CommitTaskUpdate(s.task, func() error {
			s.record(s.task)
			return nil
		})
		if committed {
			events.delivered([]agenttask.Task{s.task})
		}
	}
	s.cancel, s.done, s.task = nil, nil, agenttask.Task{}
}

func (s *standbyDelivery) poll(events *realtimeTaskEvents, notify func(context.Context, string) (bool, error), record func(agenttask.Task)) {
	if events.queue == nil {
		return
	}
	s.record = record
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
	before := len(b.pending)
	for _, task := range pending {
		if !occupied[deliveryEventID(task)] {
			b.pending = append(b.pending, task)
		}
	}
	if len(b.pending) > before {
		b.debounce()
	}
}

func (b *realtimeTaskBatch) prepare(events *realtimeTaskEvents) (sending, remaining []agenttask.Task) {
	if events.queue == nil {
		b.pending = events.tasks.BeginTaskUpdateDelivery(b.pending)
		return b.pending, nil
	}
	b.pending = events.resolve(b.pending)
	if b.deadline != nil {
		return nil, b.pending
	}
	return b.pending, nil
}

func (b *realtimeTaskBatch) sent(remaining []agenttask.Task) {
	b.pending = remaining
	b.ready = false
	if len(remaining) != 0 && b.deadline == nil {
		b.ready = true
	}
}
