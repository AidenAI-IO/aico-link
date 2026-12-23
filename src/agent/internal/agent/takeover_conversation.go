package agent

import (
	"slices"
	"time"

	"aico-agent/internal/agenttask"
	"aico-agent/internal/eventqueue"
)

// messageTypeTakeover is a conversation row for a finished task that needs
// the user. The row keeps its ID while its status moves from waiting to
// answered (by a button) or closed (in the conversation, or dropped).
const (
	messageTypeTakeover = "takeover"

	takeoverWaiting  = "waiting"
	takeoverAnswered = "answered"
	takeoverClosed   = "closed"

	// takeoverReportWait is how long a new row waits for the result to be
	// told first, so the question follows its explanation.
	takeoverReportWait  = 5 * time.Second
	takeoverReportCheck = 250 * time.Millisecond
)

type MessageTakeover struct {
	agenttask.Takeover
	TaskID string `json:"task_id"`
	Goal   string `json:"goal"`
	// Answer is the ID of the option the user tapped.
	Answer string `json:"answer,omitempty"`
}

func takeoverRowID(taskID string) string { return messageTypeTakeover + ":" + taskID }

// syncTakeovers makes the rows match the takeovers still pending. The queue
// is the source of truth, so every way to settle one, and a restart, ends up
// here. It reports whether a row still waits for the reply that tells the
// result: a delivered result only means the voice model has it, not that it
// has spoken.
func (s *conversationStore) syncTakeovers(pending []agenttask.Task) (held bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	waiting := make(map[string]bool, len(pending))
	for _, task := range pending {
		id := takeoverRowID(task.ID)
		waiting[id] = true
		if _, exists := s.indices[id]; exists {
			continue
		}
		if time.Since(task.UpdatedAt) < takeoverReportWait && !s.repliedSince(task.UpdatedAt) {
			held = true
			continue
		}
		s.publish(takeoverRow(task), true)
	}
	for _, row := range slices.Clone(s.messages) {
		if row.Type == messageTypeTakeover && row.Status == takeoverWaiting && !waiting[row.ID] {
			row.Status = takeoverClosed
			s.publish(row, true)
		}
	}
	return held
}

// repliedSince reports whether a reply started after the given time.
func (s *conversationStore) repliedSince(at time.Time) bool {
	return slices.ContainsFunc(s.messages, func(row ConversationMessage) bool {
		return (row.Type == "assistant" || row.Type == "notice") && row.Timestamp.After(at)
	})
}

func takeoverRow(task agenttask.Task) ConversationMessage {
	return ConversationMessage{ID: takeoverRowID(task.ID), Message: Message{
		Type: messageTypeTakeover, Status: takeoverWaiting, Source: "worker",
		Content:  task.Takeover.Instruction,
		Takeover: &MessageTakeover{Takeover: *task.Takeover, TaskID: task.ID, Goal: task.Prompt},
	}}
}

// answerTakeover can precede publication. Use the queued request captured
// before settlement, but never restore a row across a history reset.
func (s *conversationStore) answerTakeover(sessionID string, task agenttask.Task, optionID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.sessionID != sessionID {
		return
	}
	row := takeoverRow(task)
	if index, exists := s.indices[row.ID]; exists {
		row = s.messages[index]
	}
	takeover := *row.Takeover
	takeover.Answer = optionID
	row.Takeover, row.Status = &takeover, takeoverAnswered
	s.publish(row, true)
}

// followTakeovers mirrors the controller's takeovers into the conversation
// and the Live Activity until another controller replaces it.
func (s *Server) followTakeovers(controller AgentTaskController, replaced <-chan struct{}) {
	source, ok := controller.(interface{ DeliveryQueue() *eventqueue.Queue })
	if !ok {
		return
	}
	queue := source.DeliveryQueue()
	if queue == nil {
		return
	}
	go func() {
		store := s.rawConversation()
		for {
			changed := queue.Subscribe()
			pending := s.takeoverViews(controller.Takeovers())
			// SetAgentTasks takes this lock, so nothing is written after a
			// history clear detached the controller.
			s.agentTasks.mu.RLock()
			select {
			case <-replaced:
				s.agentTasks.mu.RUnlock()
				return
			default:
			}
			var recheck <-chan time.Time
			if store.syncTakeovers(pending) {
				recheck = time.After(takeoverReportCheck)
			}
			s.liveActivity.SetWaiting(pending)
			s.agentTasks.mu.RUnlock()
			select {
			case <-replaced:
				return
			case <-changed:
			case <-recheck:
			}
		}
	}()
}
