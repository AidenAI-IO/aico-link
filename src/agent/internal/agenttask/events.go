package agenttask

import (
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/google/uuid"

	"aico-agent/internal/eventqueue"
	"aico-agent/internal/logging"
)

const (
	EventProgress = "task.progress"
	EventFinished = "task.finished"
	// EventResult carries what a finished task shows in the conversation. It
	// settles once the cards are saved, whether or not the result was told.
	EventResult = "task.result"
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
	Task     Task   `json:"task"`
	Revision uint64 `json:"goal_revision"`
}

// SetDeliveryQueue is called before the manager is made available to callers.
// Attaching a queue also resumes a manager that Suspend paused.
func (m *Manager) SetDeliveryQueue(queue *eventqueue.Queue) error {
	return m.AttachDeliveryQueue(queue, nil)
}

// AttachDeliveryQueue rebuilds runtime-only tools for a recovered handoff.
func (m *Manager) AttachDeliveryQueue(queue *eventqueue.Queue, build func(Kind, string) Request) error {
	var recovered continuation
	if queue != nil {
		if data := queue.Checkpoints()[continuationKey]; data != nil {
			if err := json.Unmarshal(data, &recovered); err != nil {
				return err
			}
			t := &recovered.Task
			if t.ID == "" || t.Resume == nil || t.Resume.TaskID == "" || t.Resume.Answer == "" || t.Prompt == "" || (t.Kind != KindGUI && t.Kind != KindBackground) {
				return errors.New("invalid task continuation")
			}
			if build != nil {
				req := build(t.Kind, t.Prompt)
				req.Resume = t.Resume
				t.Request = req
			}
			t.Cause = recovered.Cause
			t.GoalRevision = 1
		}
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	// Retire pre-upgrade action prompts and checkpoints. They must never
	// restart device work or leave an undeliverable event in the queue.
	if queue != nil {
		for _, pending := range queue.ListPending() {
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
	if recovered.Task.ID != "" && len(m.pending) >= m.queueSize {
		return errQueueFull
	}
	m.deliveryQueue = queue
	if id := recovered.Task.ID; id != "" {
		old := m.tasks[id]
		m.enqueueLocked(recovered.Task, true)
		item := m.tasks[id]
		if old != nil && !old.suspended && (old.finishing || old.task.Status.terminal()) {
			// The user cancelled this before its record could be removed.
			item.claiming, item.silent = true, old.silent
			m.cancelLocked(item)
		} else {
			m.claimContinuationLocked(item)
		}
	}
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
		item.suspended = !item.finishing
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
	m.mu.Lock()
	defer m.mu.Unlock()
	if queue == nil || m.deliveryQueue != queue || m.paused {
		return nil
	}
	if err := queue.Ack(id); err != nil {
		return err
	}
	kind, rest, _ := strings.Cut(id, "/")
	taskID, _, _ := strings.Cut(rest, "/")
	if item := m.tasks[taskID]; item != nil {
		switch kind {
		case EventProgress:
			delete(item.commentaryIDs, id)
		case EventFinished:
			// Another foreground (e.g. standby) can settle the result
			// without consuming Live-only milestones.
			m.clearProgressLocked(item)
		}
	}
	return nil
}

type progressEvent struct {
	TaskID   string `json:"task_id"`
	Revision uint64 `json:"goal_revision"`
	Progress string `json:"progress"`
	Announce bool   `json:"announce,omitempty"`
}

func (m *Manager) publishProgressLocked(item *entry) {
	if m.deliveryQueue == nil {
		return
	}
	task := item.task
	payload, err := json.Marshal(progressEvent{
		TaskID: task.ID, Revision: task.GoalRevision, Progress: task.Progress, Announce: task.AnnounceProgress,
	})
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
	if task.AnnounceProgress {
		// Each spoken finding has its own in-memory slot. ListPending
		// orders these by publication sequence, ahead of task.finished.
		key = event.ID
	}
	if err := m.deliveryQueue.PublishLatest(key, event); err != nil {
		logging.Warnf("agent", "tasks", "Publish progress for %s: %v", task.ID, err)
		return
	}
	if task.AnnounceProgress {
		if item.commentaryIDs == nil {
			item.commentaryIDs = make(map[string]bool)
		}
		item.commentaryIDs[event.ID] = true
	} else {
		item.progressID = event.ID
	}
}

func (m *Manager) clearProgressLocked(item *entry) {
	m.clearQuietProgressLocked(item)
	if m.deliveryQueue != nil {
		for id := range item.commentaryIDs {
			if err := m.deliveryQueue.Withdraw(id); err != nil {
				logSettlementFailure(id, err)
			}
		}
	}
	item.commentaryIDs = nil
}

func (m *Manager) clearQuietProgressLocked(item *entry) {
	if item.progressID != "" && m.deliveryQueue != nil {
		if err := m.deliveryQueue.Withdraw(item.progressID); err != nil {
			logSettlementFailure(item.progressID, err)
		}
	}
	item.progressID = ""
	item.task.Progress = ""
	item.task.AnnounceProgress = false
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
	if item == nil || item.goalRevision != payload.Revision || payload.Progress == "" {
		return Task{}, false
	}
	if payload.Announce {
		if !item.commentaryIDs[event.ID] {
			return Task{}, false
		}
	} else if item.task.Status != StatusRunning || item.progressID != event.ID {
		return Task{}, false
	}
	// The task snapshot holds the latest milestone, not necessarily this one.
	task := item.task
	task.Progress, task.AnnounceProgress = payload.Progress, payload.Announce
	return task, true
}

func finishedEvent(task Task) eventqueue.Event {
	payload, err := json.Marshal(FinishedEvent{Task: task, Revision: task.GoalRevision})
	if err != nil {
		panic(err) // Task snapshots contain only JSON values.
	}
	return eventqueue.Event{
		ID:         FinishedEventID(task.ID),
		Kind:       EventFinished,
		Version:    1,
		OccurredAt: task.UpdatedAt,
		Payload:    payload,
	}
}

// ResultEvent is separate from FinishedEvent so that the foreground neither
// receives card data nor settles the cards when it acknowledges the result.
type ResultEvent struct {
	TaskID      string    `json:"task_id"`
	CompletedAt time.Time `json:"completed_at"`
	Previews    []Preview `json:"previews"`
}

func resultEvent(task Task, previews []Preview) eventqueue.Event {
	payload, err := json.Marshal(ResultEvent{TaskID: task.ID, CompletedAt: *task.CompletedAt, Previews: previews})
	if err != nil {
		panic(err) // Previews hold JSON made by this process.
	}
	return eventqueue.Event{ID: EventResult + "/" + task.ID, Kind: EventResult, Version: 1, OccurredAt: *task.CompletedAt, Payload: payload}
}

func DecodeResult(event eventqueue.Event) (ResultEvent, bool) {
	var result ResultEvent
	if event.Kind != EventResult || event.Version != 1 || json.Unmarshal(event.Payload, &result) != nil || event.ID != EventResult+"/"+result.TaskID {
		return ResultEvent{}, false
	}
	return result, true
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
	m.persistTaskLocked(task.ID, func() error {
		if m.deliveryQueue != queue {
			return nil
		}
		return queue.Publish(event)
	})
}

// Persist the terminal snapshot before exposing it. If the queue is detached
// during a retry, settle in memory rather than writing across a history clear.
func (m *Manager) persistFinishLocked(item *entry, task Task) {
	events := []eventqueue.Event{finishedEvent(task)}
	if task.Takeover != nil {
		events = append(events, takeoverEvent(task))
	}
	if len(item.previews) > 0 && !item.silent {
		events = append(events, resultEvent(task, item.previews))
	}
	item.previews = nil
	queue := m.deliveryQueue
	item.finishing = true
	m.persistTaskLocked(task.ID, func() error {
		if m.tasks[task.ID] != item {
			// A reattached queue recovered the same continuation ID.
			return nil
		}
		if queue != nil && m.deliveryQueue == queue {
			if item.claiming {
				if item.suspended {
					// Keep the accepted answer for the next queue.
					return errors.New("waiting for continuation claim")
				}
				// Cancellation must not leave a recoverable continuation behind.
				if err := queue.RetireCheckpoint(continuationKey); err != nil {
					return err
				}
				item.claiming = false
			}
			if !item.silent {
				if err := queue.Publish(events...); err != nil {
					return err
				}
			}
		}
		m.applyFinishLocked(item, task)
		return nil
	})
}

// A failed write retries only the snapshot, never the Worker or device work.
func (m *Manager) persistTaskLocked(id string, persist func() error) {
	if err := persist(); err == nil {
		return
	} else {
		logging.Errorf("agent", "tasks", "Persist task %s: %v", id, err)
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
