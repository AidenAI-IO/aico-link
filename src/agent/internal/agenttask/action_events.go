package agenttask

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"aico-agent/internal/eventqueue"
	"aico-agent/internal/logging"
	"github.com/google/uuid"
)

const EventUserAction = "task.user_action_required"

const actionCheckpointPrefix = "task-action/"

type UserActionEvent struct {
	Task     Task   `json:"task"`
	ActionID string `json:"action_id"`
	Revision uint64 `json:"goal_revision"`
}

// DecodeUserAction reads the supported user-action event payload.
func DecodeUserAction(event eventqueue.Event) (Task, bool) {
	var payload UserActionEvent
	if event.Kind != EventUserAction || event.Version != 1 || json.Unmarshal(event.Payload, &payload) != nil ||
		payload.Task.PendingUserAction == nil || payload.ActionID != event.ID || payload.Task.PendingUserAction.ID != event.ID {
		return Task{}, false
	}
	payload.Task.GoalRevision = payload.Revision
	return payload.Task, true
}

type actionCheckpoint struct {
	UserActionEvent
	Prompted       bool   `json:"prompted"`
	Reply          string `json:"reply,omitempty"`
	Started        bool   `json:"started,omitempty"`
	SessionID      string `json:"backend_session_id,omitempty"`
	ResumePrompt   string `json:"resume_prompt,omitempty"`
	ResumeRevision uint64 `json:"resume_revision,omitempty"`
	// Definition keeps the parts of an explicit task definition that the
	// public task view omits. A task without one uses the current defaults.
	Definition *taskDefinition `json:"definition,omitempty"`
}

type taskDefinition struct {
	SystemPrompt  string `json:"system_prompt,omitempty"`
	MaxIterations int    `json:"max_iterations,omitempty"`
	MaxTokens     int    `json:"max_tokens,omitempty"`
}

func definitionOf(req Request) *taskDefinition {
	if req.SystemPrompt == "" && req.MaxIterations == 0 && req.MaxTokens == 0 {
		return nil
	}
	return &taskDefinition{SystemPrompt: req.SystemPrompt, MaxIterations: req.MaxIterations, MaxTokens: req.MaxTokens}
}

type ActionDelivery uint8

const (
	ActionObsolete ActionDelivery = iota
	ActionNeedsPrompt
	ActionAwaitingUser
	ActionConfirmed
)

func (m *Manager) restoreActionsLocked() error {
	for key, data := range m.deliveryQueue.Checkpoints() {
		if !strings.HasPrefix(key, actionCheckpointPrefix) {
			continue
		}
		var cp actionCheckpoint
		if err := json.Unmarshal(data, &cp); err != nil {
			return fmt.Errorf("decode %s: %w", key, err)
		}
		if key != actionCheckpointPrefix+cp.Task.ID || cp.ActionID == "" || cp.Task.PendingUserAction == nil || cp.Revision == 0 {
			return fmt.Errorf("invalid action checkpoint %s", key)
		}
		// A checkpoint restores a task this manager no longer holds. A live
		// entry, which a long-lived manager can keep across queue reattach,
		// is already current.
		if _, live := m.tasks[cp.Task.ID]; live {
			continue
		}
		revision := max(cp.Revision, cp.ResumeRevision)
		cp.Task.GoalRevision = revision
		if d := cp.Definition; d != nil {
			cp.Task.SystemPrompt, cp.Task.MaxIterations, cp.Task.MaxTokens = d.SystemPrompt, d.MaxIterations, d.MaxTokens
		}
		item := &entry{task: cp.Task, goalRevision: revision, appliedRevision: cp.Revision, action: &cp, conversationID: cp.SessionID}
		if done, ok := m.releasedWaits[item.task.ID]; ok {
			item.done = done
			delete(m.releasedWaits, item.task.ID)
		}
		m.tasks[item.task.ID] = item
		if cp.Started {
			// The continuation may have changed device state before the crash.
			m.finishLocked(item, StatusFailed, "", "The program stopped while continuing this task. Check the device before retrying.")
		} else if err := m.validateActionContext(cp.Task.ID, cp.SessionID); err != nil {
			m.finishLocked(item, StatusFailed, "", err.Error())
		} else if cp.Reply != "" {
			item.task.PendingUserAction = nil
			item.nextPrompt = cp.Reply
			if cp.ResumePrompt != "" {
				item.nextPrompt = cp.ResumePrompt
			}
			item.resumeQueued = true
			m.pending = append(m.pending, item.task.ID)
		}
	}
	if len(m.pending) > 0 {
		select {
		case m.pendingChanged <- struct{}{}:
		default:
		}
	}
	return nil
}

func (m *Manager) publishActionLocked(item *entry, action UserAction) error {
	for _, tool := range item.task.Tools {
		if tool.Implementation != nil {
			return fmt.Errorf("task with bound in-memory tool %q cannot pause for a checkpointed user action", tool.Name())
		}
	}
	action.ID = uuid.NewString()
	task := item.task
	task.PendingUserAction = &action
	task.UpdatedAt = m.now().UTC()
	payload := UserActionEvent{Task: task, ActionID: action.ID, Revision: task.GoalRevision}
	cp := actionCheckpoint{UserActionEvent: payload, SessionID: action.BackendSessionID, Definition: definitionOf(task.Request)}
	err := m.deliveryQueue.PublishWithCheckpoint(eventqueue.Event{
		ID: action.ID, Kind: EventUserAction, Version: 1, Priority: eventqueue.High,
		OccurredAt: task.UpdatedAt, Payload: encodeEvent(payload),
	}, actionCheckpointPrefix+task.ID, encodeEvent(cp))
	if err != nil {
		return err
	}
	item.task = task
	item.action = &cp
	m.observeLocked(item, "user_action_required")
	return nil
}

func encodeEvent(value any) json.RawMessage {
	data, err := json.Marshal(value)
	if err != nil {
		panic(err) // Event and checkpoint types contain only JSON values.
	}
	return data
}

func (m *Manager) ActionDelivery(taskID, actionID string) ActionDelivery {
	m.mu.RLock()
	defer m.mu.RUnlock()
	item := m.tasks[taskID]
	if item == nil || item.action == nil || item.action.ActionID != actionID {
		return ActionObsolete
	}
	if item.action.Reply != "" {
		return ActionConfirmed
	}
	if item.finishing || item.task.Status != StatusRunning || item.task.PendingUserAction == nil {
		return ActionObsolete
	}
	if item.action.Prompted {
		return ActionAwaitingUser
	}
	return ActionNeedsPrompt
}

func (m *Manager) MarkActionPrompted(taskID, actionID string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	item := m.tasks[taskID]
	if item == nil || !item.hasResumableAction() || item.task.PendingUserAction == nil ||
		item.task.PendingUserAction.ID != actionID || item.action.ActionID != actionID || item.action.Prompted {
		return nil
	}
	next := *item.action
	next.Prompted = true
	return m.saveActionLocked(item, &next)
}

func (m *Manager) saveActionLocked(item *entry, next *actionCheckpoint) error {
	if m.deliveryQueue == nil {
		// Detached: the action survives only in memory.
		item.action = next
		return nil
	}
	var data json.RawMessage
	if next != nil {
		data = encodeEvent(next)
	}
	if err := m.deliveryQueue.SaveCheckpoint(actionCheckpointPrefix+item.task.ID, data); err != nil {
		return err
	}
	item.action = next
	return nil
}

func (m *Manager) confirmActionLocked(item *entry, actionID string, revision uint64, reply string) error {
	cp := item.action
	if cp == nil || cp.ActionID != actionID || cp.Revision != revision {
		return errors.New("user action is no longer current")
	}
	if err := m.validateActionContext(cp.Task.ID, cp.SessionID); err != nil {
		return err
	}
	next := *cp
	next.Reply = reply
	return m.saveActionLocked(item, &next)
}

// BackendContextValidator binds a resumed task to the conversation that
// requested the action. Runners that have no conversation can omit it.
type BackendContextValidator interface {
	ValidateBackendContext(taskID, sessionID string) error
}

func (m *Manager) validateActionContext(taskID, sessionID string) error {
	if validator, ok := m.runner.(BackendContextValidator); ok {
		return validator.ValidateBackendContext(taskID, sessionID)
	}
	return nil
}

// A paused task can be recovered after restart. Save the final revision
// alongside the action so recovery and in-process continuation restore the
// same conversation.
func (m *Manager) recordConversationLocked(item *entry, id string) {
	item.conversationID = id
	if cp := item.action; cp != nil && !cp.Started && id != "" && cp.SessionID != id {
		next := *cp
		next.SessionID = id
		if err := m.saveActionLocked(item, &next); err != nil {
			logging.Warnf("agent", "tasks", "Persist conversation revision for %s: %v", item.task.ID, err)
		}
	}
}
