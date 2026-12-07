package agenttask

import (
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

// ClearDelivery drops task state together with the conversation history.
// Visible unfinished work is cancelled without an announcement, then the
// queue owner empties its events and checkpoints. Silent maintenance tasks
// are left running.
func (m *Manager) ClearDelivery() error {
	if m == nil {
		return nil
	}
	m.CancelAll()
	m.mu.Lock()
	queue := m.deliveryQueue
	m.mu.Unlock()
	if queue == nil {
		return nil
	}
	return queue.Reset()
}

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
	persist := func() error {
		// A detached queue has no store left to write; the outcome stays in
		// memory, as it does for a manager without a queue.
		if m.deliveryQueue == nil {
			return nil
		}
		if item.silent {
			return m.saveActionLocked(item, nil)
		}
		return m.deliveryQueue.PublishWithCheckpoint(event, actionCheckpointPrefix+task.ID, nil)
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
