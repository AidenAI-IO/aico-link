package agent

import (
	"encoding/json"
	"time"

	"aico-agent/internal/agenttask"
	"aico-agent/internal/eventqueue"
)

type Card struct {
	CardID        string          `json:"card_id"`
	Kind          string          `json:"kind"`
	SchemaVersion int             `json:"schema_version"`
	TaskID        string          `json:"task_id"`
	SourceTool    string          `json:"source_tool"`
	Locale        string          `json:"locale"`
	Title         string          `json:"title"`
	Data          json.RawMessage `json:"data"`
	CreatedAt     time.Time       `json:"created_at"`
}

// RepairTaskCards reconciles interrupted previews before foreground delivery starts.
func (s *Server) RepairTaskCards(queue *eventqueue.Queue) {
	for _, pending := range queue.ListPending() {
		if task, ok := agenttask.DecodeFinished(pending.Event); ok {
			s.ObserveTaskCard(task, "terminal")
		}
	}
}

// ObserveTaskCard runs under the manager lock. Recovery may precede the first
// preview write, but must never undo a later conversation clear.
func (s *Server) ObserveTaskCard(task agenttask.Task, phase string) {
	if task.ID == "" || task.Silent || task.Kind == agenttask.KindRecap {
		return
	}
	switch phase {
	case "created", "recovered", "queued", "running", "goal_updated", "cancelling", "terminal":
	default:
		return
	}
	store := s.rawConversation()
	store.mu.Lock()
	defer store.mu.Unlock()
	id := "task:" + task.ID
	index, exists := store.indices[id]
	title := truncateRunes(task.Prompt, 100)
	if !exists {
		if phase != "created" && phase != "recovered" {
			return
		}
		// Only recovery can replay work from before a clear. The clock may have
		// stepped back since then, so never compare it for a new task.
		if phase == "recovered" && !store.clearedAt.IsZero() && !task.CreatedAt.After(store.clearedAt) {
			return
		}
	} else {
		previous := store.messages[index]
		switch agenttask.Status(previous.Status) {
		case agenttask.StatusCompleted, agenttask.StatusFailed, agenttask.StatusCancelled:
			return
		}
		if previous.Status == string(task.Status) && previous.Content == title {
			return
		}
	}
	data, _ := json.Marshal(map[string]any{"summary": title, "handoff": task.Takeover != nil})
	card := &Card{
		CardID: id, Kind: "task", SchemaVersion: 1, TaskID: task.ID,
		SourceTool: "task_manager", Locale: liveActivityLocale(s.runtime.ConfigSnapshot().LocaleOrDefault()),
		Title: title, CreatedAt: task.CreatedAt, Data: data,
	}
	store.publish(ConversationMessage{ID: id, Card: card, Message: Message{
		Type: "card", Source: "worker", Status: string(task.Status),
		Timestamp: task.CreatedAt, Content: title,
	}}, phase == "terminal")
}
