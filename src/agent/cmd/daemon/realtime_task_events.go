package main

import (
	"encoding/json"
	"slices"
	"time"

	"aico-agent/internal/agenttask"
	"aico-agent/internal/eventqueue"
	"aico-agent/internal/logging"
)

// realtimeTaskEvents owns only the current delivery attempts. The queue owns
// all pending outcomes and retains them across provider and process restarts.
type realtimeTaskEvents struct {
	queue      *eventqueue.Queue
	tasks      *agenttask.Manager
	acking     map[string]struct{}
	wake       taskWakeState
	retry      <-chan time.Time
	retryDelay time.Duration
}

func newRealtimeTaskEvents(tasks *agenttask.Manager) *realtimeTaskEvents {
	return &realtimeTaskEvents{queue: tasks.DeliveryQueue(), tasks: tasks, retryDelay: time.Second}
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

func (e *realtimeTaskEvents) pending() (out []agenttask.Task, sequence uint64) {
	if e.queue == nil {
		return nil, 0
	}
	for _, record := range e.queue.ListPending() {
		if _, settling := e.acking[record.ID]; settling {
			continue
		}
		task, ok := agenttask.DecodeFinished(record.Event)
		if !ok {
			task, ok = decodeRealtimeAction(record)
			if !ok || e.tasks.ActionDelivery(task.ID, record.ID) != agenttask.ActionNeedsPrompt {
				continue
			}
		}
		out = append(out, task)
		sequence = max(sequence, record.Sequence)
	}
	return out, sequence
}

func decodeRealtimeAction(record eventqueue.Pending) (agenttask.Task, bool) {
	var payload agenttask.UserActionEvent
	if record.Kind != agenttask.EventUserAction || record.Version != 1 || json.Unmarshal(record.Payload, &payload) != nil ||
		payload.Task.PendingUserAction == nil || payload.Task.PendingUserAction.ID != record.ID {
		return agenttask.Task{}, false
	}
	payload.Task.GoalRevision = payload.Revision
	return payload.Task, true
}

// Reconcile applies task lifecycle changes to the delivery queue. Reads used
// for wakeup, batching and send admission have no settlement side effects.
func (e *realtimeTaskEvents) reconcile() {
	if e.queue == nil {
		return
	}
	e.flushAcks()
	for _, record := range e.queue.ListPending() {
		task, ok := decodeRealtimeAction(record)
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
	live, _ := e.pending()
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
	pending, _ := events.pending()
	added := false
	for _, task := range pending {
		if !occupied[deliveryEventID(task)] {
			b.pending = append(b.pending, task)
			added = true
		}
	}
	if slices.ContainsFunc(b.pending, realtimeTaskAwaitsUserAction) {
		b.ready = true
	} else if added {
		b.debounce()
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
		b.debounce()
	}
}

func (e *realtimeTaskEvents) newWork() bool {
	e.reconcile()
	_, sequence := e.pending()
	return e.wake.shouldActivate(sequence)
}

func (e *realtimeTaskEvents) retryWork() bool {
	e.retry = nil
	e.reconcile()
	if pending, _ := e.pending(); len(pending) != 0 {
		return true
	}
	if len(e.acking) != 0 {
		e.retry = time.After(e.retryDelay)
	}
	return false
}

// A provider can end its event stream before delivering the reply without
// reporting an error. Remaining work determines whether a retry is needed.
func (e *realtimeTaskEvents) afterSession(retryDelivery bool) {
	if e.queue == nil {
		return
	}
	e.reconcile()
	pending, sequence := e.pending()
	switch {
	case retryDelivery && len(pending) != 0:
		e.wake.observeSession(sequence)
		e.retry = time.After(e.retryDelay)
		e.retryDelay = min(e.retryDelay*2, time.Minute)
	case len(e.acking) != 0:
		e.retry = time.After(e.retryDelay)
	case len(pending) == 0:
		e.retry, e.retryDelay = nil, time.Second
	}
}
