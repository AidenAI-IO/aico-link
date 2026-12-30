package agenttask

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"time"

	"aico-agent/internal/eventqueue"
	"aico-agent/internal/logging"
)

type TakeoverType string

const (
	// TakeoverUserAction needs the user to operate the device themselves.
	TakeoverUserAction TakeoverType = "user_action"
	// TakeoverApproval needs a yes or no before the work can continue.
	TakeoverApproval TakeoverType = "approval"
	// TakeoverChoice needs the user to pick one of the options.
	TakeoverChoice TakeoverType = "choice"
)

// Takeover describes what a completed run needs from the user. The task is
// over and holds no device: continuing takes a new task. A task finishes at
// most once, so its ID also identifies the takeover.
type Takeover struct {
	Type   TakeoverType `json:"type"`
	Reason string       `json:"reason"`
	// Instruction is one short sentence: the action to take or the question.
	Instruction string           `json:"instruction"`
	Options     []TakeoverOption `json:"options,omitempty"`
}

type TakeoverOption struct {
	ID    string `json:"id"`
	Label string `json:"label"`
}

type takeoverRecorderContextKey struct{}

// TakeoverRecorderFromContext returns the hook a runner calls when its final
// answer hands over to the user, or nil outside a managed task. It must be
// called before the runner returns.
func TakeoverRecorderFromContext(ctx context.Context) func(Takeover) {
	recorder, _ := ctx.Value(takeoverRecorderContextKey{}).(func(Takeover))
	return recorder
}

func TakeoverEventID(taskID string) string { return EventTakeover + "/" + taskID }

func takeoverEvent(task Task) eventqueue.Event {
	event := finishedEvent(task)
	event.ID, event.Kind, event.Priority = TakeoverEventID(task.ID), EventTakeover, eventqueue.High
	return event
}

func DecodeTakeover(event eventqueue.Event) (Task, bool) {
	var payload FinishedEvent
	if event.Kind != EventTakeover || event.Version != 1 || json.Unmarshal(event.Payload, &payload) != nil ||
		payload.Task.Takeover == nil || event.ID != TakeoverEventID(payload.Task.ID) {
		return Task{}, false
	}
	payload.Task.GoalRevision = payload.Revision
	return payload.Task, true
}

// Answers to an approval. TakeoverReject also dismisses a choice.
const (
	TakeoverApprove = "approve"
	TakeoverReject  = "reject"
)

var (
	// ErrTakeoverSettled means the takeover was already answered or withdrawn.
	ErrTakeoverSettled = errors.New("this request was already handled")
	// ErrTakeoverOption means the answer is not one the takeover offers.
	ErrTakeoverOption = errors.New("unknown answer for this request")
)

// answer returns the user's decision in words, or "" when they declined.
func (t Takeover) answer(optionID string) (string, error) {
	switch {
	case t.Type == TakeoverUserAction:
		return "", ErrTakeoverOption
	case optionID == TakeoverReject:
		return "", nil
	case t.Type == TakeoverApproval && optionID == TakeoverApprove:
		return "The user approved this step.", nil
	case t.Type == TakeoverChoice:
		for _, option := range t.Options {
			if option.ID == optionID {
				return "The user chose: " + option.Label, nil
			}
		}
	}
	return "", ErrTakeoverOption
}

// Resume makes a new task pick up the conversation of the one that handed
// over, with the user's answer as its next message.
type Resume struct {
	TaskID string `json:"task_id"`
	Answer string `json:"answer"`
}

func (t Task) resume(answer string, build func(kind Kind, goal string) Request) Request {
	next := build(t.Kind, t.Prompt)
	next.Resume = &Resume{TaskID: t.ID,
		Answer: fmt.Sprintf("Reply to %q: %s", t.Takeover.Instruction, answer)}
	return next
}

// ResolveTakeover settles a takeover with the user's answer. Unless they
// declined, it queues a new task that continues the work; build supplies the
// definition for its kind. The foreground is told the answer, because it did
// not come through the conversation.
func (m *Manager) ResolveTakeover(taskID, optionID string, build func(kind Kind, goal string) Request) (*Task, error) {
	m.mu.RLock()
	task, ok := m.pendingTakeovers()[taskID]
	m.mu.RUnlock()
	if !ok {
		return nil, ErrTakeoverSettled
	}
	answer, err := task.Takeover.answer(optionID)
	if err != nil {
		return nil, err
	}
	var request *Request
	if answer != "" {
		next := task.resume(answer, build)
		request = &next
	}
	next, err := m.applyTaskChanges(nil, "", request, submitNew, taskID)
	if err != nil {
		return nil, err
	}
	m.publishAnswer(task, cmp.Or(answer, "The user declined, so the work stays as it is."))
	if request == nil {
		return nil, nil
	}
	return &next, nil
}

// SpokenAnswer builds the request that continues a waiting takeover with what
// the user said. It carries their words, not a router's reading of them, so no
// choice or approval can be made up on the way.
func (m *Manager) SpokenAnswer(taskID, said string, build func(kind Kind, goal string) Request) (Request, error) {
	m.mu.RLock()
	task, ok := m.pendingTakeovers()[taskID]
	m.mu.RUnlock()
	if !ok {
		return Request{}, ErrTakeoverSettled
	}
	return task.resume(strconv.Quote(said), build), nil
}

// ContinueTakeover submits work that continues from a takeover the user
// answered in the conversation. It reports ErrTakeoverSettled, and starts
// nothing, when a button already answered it.
func (m *Manager) ContinueTakeover(taskID, said string, cause Cause, build func(kind Kind, goal string) Request) (Task, error) {
	next, err := m.SpokenAnswer(taskID, said, build)
	if err != nil {
		return Task{}, err
	}
	next.Cause = cause
	return m.applyTaskChanges(nil, "", &next, submitNew, taskID)
}

// Settle each wait and its unannounced result in the same queue transaction.
func (m *Manager) settleTakeoversLocked(next Task, taskIDs ...string) error {
	ids := make([]string, 0, 2*len(taskIDs))
	for _, id := range taskIDs {
		ids = append(ids, FinishedEventID(id), TakeoverEventID(id))
	}
	var key string
	var data []byte
	if next.Resume != nil {
		// Only one handoff can be in progress under the manager lock. A failed
		// settlement must leave either the original wait or its replacement.
		if !slices.Contains(taskIDs, next.Resume.TaskID) {
			return ErrTakeoverSettled
		}
		key = continuationKey
		var err error
		data, err = json.Marshal(continuation{Task: next, Cause: next.Cause})
		if err != nil {
			return err
		}
	}
	// This commit accepts the answer. Claim failures after this point are
	// retried against the queued task, not reported as a rejected answer.
	if err := m.deliveryQueue.WithdrawWithCheckpoint(key, data, ids...); err != nil {
		return err
	}
	for _, id := range taskIDs {
		if item := m.tasks[id]; item != nil {
			m.clearProgressLocked(item)
		}
	}
	return nil
}

const continuationKey = "task-continuation/v1"

type continuation struct {
	Task  Task  `json:"task"`
	Cause Cause `json:"cause"`
}

// Keep the queued task visible and cancellable, but never dispatch before
// its recovery record has been durably removed.
func (m *Manager) claimContinuationLocked(item *entry) {
	queue := m.deliveryQueue
	item.claiming = true
	m.persistTaskLocked(item.task.ID, func() error {
		if m.deliveryQueue != queue || m.tasks[item.task.ID] != item || !item.claiming || item.finishing {
			// Once the task is finishing, its finish decides what happens to
			// the record.
			return nil
		}
		claimed, err := queue.ClaimCheckpoint(continuationKey)
		if err != nil {
			return err
		}
		item.claiming = false
		if !claimed {
			m.cancelLocked(item)
		} else {
			m.signalPending()
		}
		return nil
	})
}

type takeoverAnswer struct {
	Goal        string `json:"goal"`
	Instruction string `json:"instruction"`
	Answer      string `json:"answer"`
}

// publishAnswer is best effort: the answer already took effect.
func (m *Manager) publishAnswer(task Task, answer string) {
	payload, _ := json.Marshal(takeoverAnswer{task.Prompt, task.Takeover.Instruction, answer})
	m.mu.RLock()
	defer m.mu.RUnlock()
	if m.deliveryQueue == nil {
		return
	}
	id := EventTakeoverAnswered + "/" + task.ID
	if err := m.deliveryQueue.Publish(eventqueue.Event{ID: id, Kind: EventTakeoverAnswered, Version: 1, OccurredAt: time.Now().UTC(), Payload: payload}); err != nil {
		logging.Warnf("agent", "agent_task", "Publish %s: %v", id, err)
	}
}

// TakeoverAnswers describes the answers given on a screen that the foreground
// has not seen yet, one line each. Settle them once it has accepted the text.
func (m *Manager) TakeoverAnswers() (lines []string, settle func()) {
	queue := m.DeliveryQueue()
	if queue == nil {
		return nil, nil
	}
	var ids []string
	for _, pending := range queue.ListPending() {
		var answered takeoverAnswer
		if pending.Kind != EventTakeoverAnswered || pending.Version != 1 || json.Unmarshal(pending.Payload, &answered) != nil {
			continue
		}
		ids = append(ids, pending.ID)
		lines = append(lines, fmt.Sprintf("- goal=%q asked=%q answer=%q", limitText(answered.Goal, 300), answered.Instruction, answered.Answer))
	}
	return lines, func() {
		for _, id := range ids {
			if err := m.AckDelivery(queue, id); err != nil {
				logSettlementFailure(id, err)
			}
		}
	}
}

// Takeovers lists finished tasks still waiting for the user, oldest first.
func (m *Manager) Takeovers() []Task {
	if m == nil {
		return nil
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	tasks := slices.Collect(maps.Values(m.pendingTakeovers()))
	slices.SortFunc(tasks, func(a, b Task) int {
		return cmp.Or(a.UpdatedAt.Compare(b.UpdatedAt), cmp.Compare(a.ID, b.ID))
	})
	return tasks
}

func (m *Manager) pendingTakeovers() map[string]Task {
	if m.deliveryQueue == nil {
		return nil
	}
	pending := make(map[string]Task)
	for _, event := range m.deliveryQueue.ListPending() {
		if task, ok := DecodeTakeover(event.Event); ok {
			pending[task.ID] = task
		}
	}
	return pending
}
