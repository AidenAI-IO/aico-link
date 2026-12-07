package agenttask

import (
	"context"
	"encoding/json"
	"time"

	"aico-agent/internal/eventqueue"
	"aico-agent/internal/logging"
)

const EventFinished = "task.finished"

// FinishedEventID identifies the one terminal outcome of a task.
func FinishedEventID(taskID string) string { return EventFinished + "/" + taskID }

type FinishedEvent struct {
	Task     Task   `json:"task"`
	Revision uint64 `json:"goal_revision"`
}

// SetDeliveryQueue is called before the manager is made available to callers.
func (m *Manager) SetDeliveryQueue(queue *eventqueue.Queue) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.deliveryQueue = queue
	if queue == nil {
		return nil
	}
	return m.restoreActionsLocked()
}

// Suspend releases the delivery queue so its storage can be reset or
// reopened, as closing a per-session manager did, while the manager and its
// silent work keep running. A task waiting for a user action leaves memory and
// is restored from its checkpoint when a queue is attached again; if its
// runner is still returning, Suspend waits for it first so the restored copy
// never runs beside it. Other visible work is cancelled, and its outcome, like
// one whose write is being retried, is recorded before the queue is released.
func (m *Manager) Suspend() {
	if m == nil {
		return
	}
	m.mu.Lock()
	var stops []context.CancelFunc
	var settling []string
	leaving := make(map[string]chan struct{})
	for id, item := range m.tasks {
		if item.task.Silent || item.task.Status.terminal() {
			continue
		}
		if item.hasResumableAction() && m.deliveryQueue != nil {
			if item.inFlight {
				item.suspending = true
				if item.released == nil {
					item.released = make(chan struct{})
				}
				leaving[id] = item.released
				continue
			}
			m.releaseToCheckpointLocked(id)
			continue
		}
		if item.finishing {
			settling = append(settling, id)
			continue
		}
		if stop := m.cancelLocked(item); stop != nil {
			stops = append(stops, stop)
			settling = append(settling, id)
		}
	}
	m.mu.Unlock()
	for _, stop := range stops {
		stop()
	}
	ctx, cancel := context.WithTimeout(context.Background(), suspendTimeout)
	defer cancel()
	for _, released := range leaving {
		select {
		case <-released:
		case <-ctx.Done():
		}
	}
	for _, id := range settling {
		_, _ = m.Wait(ctx, id)
	}
	m.mu.Lock()
	for id := range leaving {
		item := m.tasks[id]
		if item == nil {
			continue
		}
		// A runner that outlived the wait keeps its task live and resumes
		// it normally; restoring skips a live task.
		item.suspending = false
		if !item.inFlight && item.hasResumableAction() {
			m.releaseToCheckpointLocked(id)
		}
	}
	m.mu.Unlock()
	_ = m.SetDeliveryQueue(nil)
}

// releaseToCheckpointLocked removes a waiting task from memory; its action
// checkpoint restores it when a queue is attached again.
func (m *Manager) releaseToCheckpointLocked(id string) {
	m.dequeueLocked(id)
	delete(m.tasks, id)
	delete(m.timelines, id)
}

// suspendTimeout bounds how long Suspend waits for runs to return and for
// outcomes to be recorded. One that has not settled by then stays in memory.
const suspendTimeout = 10 * time.Second

func (m *Manager) DeliveryQueue() *eventqueue.Queue {
	if m == nil {
		return nil
	}
	return m.deliveryQueue
}

// Persist the terminal snapshot before exposing it. A failed store write
// leaves the outcome in memory for retry without rerunning backend work.
func (m *Manager) persistFinishLocked(item *entry, task Task) {
	payload, err := json.Marshal(FinishedEvent{Task: task, Revision: task.GoalRevision})
	if err != nil {
		panic(err) // Task is a value snapshot containing only JSON types.
	}
	event := eventqueue.Event{
		ID: FinishedEventID(task.ID), Kind: EventFinished, Version: 1,
		OccurredAt: task.UpdatedAt, Payload: payload,
	}
	// The outcome belongs to the queue it finished under. Once that queue is
	// detached or replaced, as by a history clear, the outcome stays in
	// memory, as it does for a manager without a queue.
	queue := m.deliveryQueue
	persist := func() error {
		if queue == nil || m.deliveryQueue != queue {
			return nil
		}
		if item.silent {
			return m.saveActionLocked(item, nil)
		}
		return queue.PublishWithCheckpoint(event, actionCheckpointPrefix+task.ID, nil)
	}
	if err := persist(); err == nil {
		m.applyFinishLocked(item, task)
		return
	} else {
		logging.Errorf("agent", "tasks", "Persist task result %s: %v", task.ID, err)
	}
	item.finishing = true
	m.wg.Add(1)
	go func() {
		defer m.wg.Done()
		ticker := time.NewTicker(time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-m.ctx.Done():
				return
			case <-ticker.C:
				m.mu.Lock()
				err := persist()
				if err == nil {
					m.applyFinishLocked(item, task)
				}
				m.mu.Unlock()
				if err == nil {
					return
				}
			}
		}
	}()
}

func DecodeFinished(event eventqueue.Event) (Task, bool) {
	var payload FinishedEvent
	if event.Kind != EventFinished || event.Version != 1 || json.Unmarshal(event.Payload, &payload) != nil ||
		payload.Task.ID == "" || event.ID != FinishedEventID(payload.Task.ID) || !payload.Task.Status.terminal() {
		return Task{}, false
	}
	payload.Task.GoalRevision = payload.Revision
	return payload.Task, true
}

func (m *Manager) pendingFinishes() map[string]Task {
	if m.deliveryQueue == nil {
		return nil
	}
	pending := make(map[string]Task)
	for _, event := range m.deliveryQueue.ListPending() {
		if task, ok := DecodeFinished(event.Event); ok {
			pending[task.ID] = task
		}
	}
	return pending
}

func logSettlementFailure(id string, err error) {
	logging.Errorf("agent", "tasks", "Settle task event %s: %v", id, err)
}
