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
// Attaching a queue also resumes a manager that Suspend paused.
func (m *Manager) SetDeliveryQueue(queue *eventqueue.Queue) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.deliveryQueue = queue
	if queue == nil {
		return nil
	}
	if err := m.restoreActionsLocked(); err != nil {
		return err
	}
	// A task whose checkpoint did not come back, as after a queue reset, is
	// gone: wake whoever still waits for it.
	for id, done := range m.releasedWaits {
		close(done)
		delete(m.releasedWaits, id)
	}
	if m.paused {
		m.paused = false
		m.signalPending()
	}
	return nil
}

// Suspend stops all work and releases the delivery queue so its storage can
// be reset or reopened, as closing a per-session manager did, while the
// manager itself stays open for the next queue. Queued and running tasks are
// cancelled, silent recaps included: their producers retry the material
// later, and cancellation does not count against it. A task waiting for a
// user action is left to its checkpoint. Suspend returns once every runner
// has returned, so nothing runs while the queue is detached. Tasks submitted
// meanwhile wait until a queue is attached again.
func (m *Manager) Suspend() {
	if m == nil {
		return
	}
	m.mu.Lock()
	m.paused = true
	for _, item := range m.tasks {
		if item.task.Status.terminal() {
			continue
		}
		if item.hasResumableAction() && m.deliveryQueue != nil {
			// A runner still returning from its action stops without
			// settling the task; see runTask.
			if item.cancel != nil {
				item.cancel()
			}
			continue
		}
		if stop := m.cancelLocked(item); stop != nil {
			stop()
		}
	}
	m.mu.Unlock()
	m.runs.Wait()
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.deliveryQueue != nil {
		for id, item := range m.tasks {
			if !item.task.Status.terminal() && item.hasResumableAction() {
				m.releaseToCheckpointLocked(id)
			}
		}
	}
	// A result whose write is still being retried settles in memory once its
	// queue is detached.
	m.deliveryQueue = nil
}

// releaseToCheckpointLocked removes a waiting task from memory; its action
// checkpoint restores it when a queue is attached again.
func (m *Manager) releaseToCheckpointLocked(id string) {
	if item := m.tasks[id]; item != nil && item.done != nil {
		if m.releasedWaits == nil {
			m.releasedWaits = make(map[string]chan struct{})
		}
		m.releasedWaits[id] = item.done
	}
	m.dequeueLocked(id)
	delete(m.tasks, id)
	delete(m.timelines, id)
}

func (m *Manager) DeliveryQueue() *eventqueue.Queue {
	if m == nil {
		return nil
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.deliveryQueue
}

func finishedEvent(task Task) eventqueue.Event {
	return eventqueue.Event{
		ID:         FinishedEventID(task.ID),
		Kind:       EventFinished,
		Version:    1,
		OccurredAt: task.UpdatedAt,
		Payload:    encodeEvent(FinishedEvent{Task: task, Revision: task.GoalRevision}),
	}
}

// PublishScheduledResult shares the normal terminal event contract without
// submitting another Worker. Never write an old occurrence across a reset.
func (m *Manager) PublishScheduledResult(queue *eventqueue.Queue, task Task) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if queue == nil || m.deliveryQueue != queue || m.paused || m.closed {
		return
	}
	task.Result = limitText(task.Result, maxResultRunes)
	event := finishedEvent(task)
	m.persistResultLocked(task.ID, func() error {
		if m.deliveryQueue != queue {
			return nil
		}
		return queue.Publish(event)
	})
}

// Persist the terminal snapshot before exposing it. If the queue is detached
// during a retry, settle in memory rather than writing across a history clear.
func (m *Manager) persistFinishLocked(item *entry, task Task) {
	event := finishedEvent(task)
	queue := m.deliveryQueue
	item.finishing = true
	m.persistResultLocked(task.ID, func() error {
		if queue != nil && m.deliveryQueue == queue {
			var err error
			if item.silent {
				err = m.saveActionLocked(item, nil)
			} else {
				err = queue.PublishWithCheckpoint(event, actionCheckpointPrefix+task.ID, nil)
			}
			if err != nil {
				return err
			}
		}
		m.applyFinishLocked(item, task)
		return nil
	})
}

// A failed write retries only the snapshot, never the Worker or device work.
func (m *Manager) persistResultLocked(id string, persist func() error) {
	if err := persist(); err == nil {
		return
	} else {
		logging.Errorf("agent", "tasks", "Persist task result %s: %v", id, err)
	}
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
