package agenttask

import (
	"encoding/json"
	"strings"
	"time"

	"github.com/google/uuid"

	"aico-agent/internal/eventqueue"
	"aico-agent/internal/logging"
)

const (
	EventProgress = "task.progress"
	EventFinished = "task.finished"
	// EventTakeover stays pending until the user acts on it, unlike
	// EventFinished, which settles once the result has been delivered.
	EventTakeover = "task.takeover"
	// EventTakeoverAnswered tells the foreground about an answer given on a
	// screen instead of in the conversation.
	EventTakeoverAnswered = "task.takeover_answered"
)

// FinishedEventID identifies the one terminal outcome of a task.
func FinishedEventID(taskID string) string { return EventFinished + "/" + taskID }

type FinishedEvent struct {
	Cards    []Card `json:"cards,omitempty"`
	Task     Task   `json:"task"`
	Revision uint64 `json:"goal_revision"`
}

// SetDeliveryQueue is called before the manager is made available to callers.
// Attaching a queue also resumes a manager that Suspend paused.
func (m *Manager) SetDeliveryQueue(queue *eventqueue.Queue) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	// Retire pre-upgrade action prompts and checkpoints. They must never
	// restart device work or leave an undeliverable event in the queue.
	if queue != nil {
		for _, pending := range queue.ListPending() {
			if pending.Kind == EventFinished && m.cardSink != nil {
				if payload, ok := decodeFinish(pending.Event); ok {
					m.cardSink(payload.Task, payload.Cards)
				}
			}
			if pending.Kind == "task.user_action_required" {
				if err := queue.Withdraw(pending.ID); err != nil {
					return err
				}
			}
		}
		for key := range queue.Checkpoints() {
			if strings.HasPrefix(key, "task-action/") {
				if err := queue.SaveCheckpoint(key, nil); err != nil {
					return err
				}
			}
		}
	}
	m.deliveryQueue = queue
	if queue == nil {
		return nil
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
// later, and cancellation does not count against it. Suspend returns once every runner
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
		if stop := m.cancelLocked(item); stop != nil {
			stop()
		}
	}
	m.mu.Unlock()
	m.runs.Wait()
	m.mu.Lock()
	defer m.mu.Unlock()
	// A result whose write is still being retried settles in memory once its
	// queue is detached.
	m.deliveryQueue = nil
}

func (m *Manager) DeliveryQueue() *eventqueue.Queue {
	if m == nil {
		return nil
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.deliveryQueue
}

// AckDelivery settles foreground context only on the queue it came from.
// A Classic turn can overlap a history clear that replaces the queue file.
func (m *Manager) AckDelivery(queue *eventqueue.Queue, id string) error {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if queue == nil || m.deliveryQueue != queue || m.paused {
		return nil
	}
	return queue.Ack(id)
}

type progressEvent struct {
	TaskID   string `json:"task_id"`
	Revision uint64 `json:"goal_revision"`
	Progress string `json:"progress"`
}

func (m *Manager) publishProgressLocked(item *entry) {
	if m.deliveryQueue == nil {
		return
	}
	task := item.task
	payload, err := json.Marshal(progressEvent{TaskID: task.ID, Revision: task.GoalRevision, Progress: task.Progress})
	if err != nil {
		panic(err)
	}
	key := EventProgress + "/" + task.ID
	event := eventqueue.Event{
		ID:         key + "/" + uuid.NewString(),
		Kind:       EventProgress,
		Version:    1,
		OccurredAt: task.UpdatedAt,
		Payload:    payload,
	}
	if err := m.deliveryQueue.PublishLatest(key, event); err != nil {
		logging.Warnf("agent", "tasks", "Publish progress for %s: %v", task.ID, err)
		return
	}
	item.progressID = event.ID
}

func (m *Manager) clearProgressLocked(item *entry) {
	if item.progressID != "" && m.deliveryQueue != nil {
		if err := m.deliveryQueue.Withdraw(item.progressID); err != nil {
			logSettlementFailure(item.progressID, err)
		}
	}
	item.progressID = ""
	item.task.Progress = ""
}

// ResolveProgress rejects a snapshot superseded since ListPending, even if
// the Worker has since reported the same text again.
func (m *Manager) ResolveProgress(event eventqueue.Event) (Task, bool) {
	var payload progressEvent
	if event.Kind != EventProgress || event.Version != 1 || json.Unmarshal(event.Payload, &payload) != nil {
		return Task{}, false
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	item := m.tasks[payload.TaskID]
	if item == nil || item.task.Status != StatusRunning || item.progressID != event.ID ||
		item.goalRevision != payload.Revision || item.task.Progress == "" || item.task.Progress != payload.Progress {
		return Task{}, false
	}
	return item.task, true
}

func finishedEvent(task Task, cards ...Card) eventqueue.Event {
	version := uint16(1)
	if len(cards) > 0 {
		version = 2
	}
	payload, err := json.Marshal(FinishedEvent{Cards: cards, Task: task, Revision: task.GoalRevision})
	if err != nil {
		panic(err) // Task snapshots contain only JSON values.
	}
	return eventqueue.Event{
		ID:         FinishedEventID(task.ID),
		Kind:       EventFinished,
		Version:    version,
		OccurredAt: task.UpdatedAt,
		Payload:    payload,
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
	events := []eventqueue.Event{finishedEvent(task, item.cards...)}
	if task.Takeover != nil {
		events = append(events, takeoverEvent(task))
	}
	queue := m.deliveryQueue
	item.finishing = true
	m.persistResultLocked(task.ID, func() error {
		if queue != nil && m.deliveryQueue == queue {
			if err := queue.Publish(events...); err != nil {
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

func decodeFinish(event eventqueue.Event) (FinishedEvent, bool) {
	var payload FinishedEvent
	if event.Kind != EventFinished || (event.Version != 1 && event.Version != 2) || json.Unmarshal(event.Payload, &payload) != nil ||
		payload.Task.ID == "" || event.ID != FinishedEventID(payload.Task.ID) || !payload.Task.Status.terminal() {
		return FinishedEvent{}, false
	}
	if event.Version == 1 || payload.Task.Status != StatusCompleted || payload.Task.Takeover != nil {
		payload.Cards = nil
	}
	payload.Task.GoalRevision = payload.Revision
	return payload, true
}

// DecodeFinished projects a queue record for the voice frontend. Task recovery
// uses the original written answer, not the short spoken notification.
func DecodeFinished(event eventqueue.Event) (Task, bool) {
	payload, ok := decodeFinish(event)
	if !ok {
		return Task{}, false
	}
	if len(payload.Cards) > 0 {
		payload.Task.Result = "Details are shown on the card."
		if payload.Cards[0].Locale == "zh-CN" {
			payload.Task.Result = "详情已显示在卡片上。"
		}
	}
	return payload.Task, true
}

func (m *Manager) pendingFinishes() map[string]Task {
	if m.deliveryQueue == nil {
		return nil
	}
	pending := make(map[string]Task)
	for _, event := range m.deliveryQueue.ListPending() {
		if payload, ok := decodeFinish(event.Event); ok {
			pending[payload.Task.ID] = payload.Task
		}
	}
	return pending
}

func logSettlementFailure(id string, err error) {
	logging.Errorf("agent", "tasks", "Settle task event %s: %v", id, err)
}
