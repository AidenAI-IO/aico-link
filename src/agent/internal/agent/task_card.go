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

// ProjectTaskCard observes queue publications without claiming foreground delivery.
// Only a fresh enqueue creates a row. A replayed finish can repair an interrupted
// preview but cannot resurrect cleared history or create a scheduled report.
func (s *Server) ProjectTaskCard(event eventqueue.Event) {
	var status agenttask.StatusEvent
	final := event.Kind == agenttask.EventFinished
	handoff := false
	switch event.Kind {
	case agenttask.EventStatus:
		if event.Version != 1 || json.Unmarshal(event.Payload, &status) != nil || status.TaskID == "" {
			return
		}
		switch status.Status {
		case agenttask.StatusQueued, agenttask.StatusRunning, agenttask.StatusCancelling:
		default:
			return
		}
	case agenttask.EventFinished:
		task, ok := agenttask.DecodeFinished(event)
		if !ok {
			return
		}
		status = agenttask.StatusEvent{TaskID: task.ID, Prompt: task.Prompt, Status: task.Status, CreatedAt: task.CreatedAt}
		handoff = task.Takeover != nil
	default:
		return
	}
	store := s.rawConversation()
	store.mu.Lock()
	defer store.mu.Unlock()
	id := "task:" + status.TaskID
	index, exists := store.indices[id]
	title := truncateRunes(status.Prompt, 100)
	if !exists {
		if !status.Initial || status.Status != agenttask.StatusQueued {
			return
		}
	} else {
		previous := store.messages[index]
		switch agenttask.Status(previous.Status) {
		case agenttask.StatusCompleted, agenttask.StatusFailed, agenttask.StatusCancelled:
			return
		}
		if previous.Status == string(status.Status) && previous.Content == title {
			return
		}
	}
	data, _ := json.Marshal(map[string]any{"summary": title, "handoff": handoff})
	card := &Card{
		CardID: id, Kind: "task", SchemaVersion: 1, TaskID: status.TaskID,
		SourceTool: "task_manager", Locale: liveActivityLocale(s.runtime.ConfigSnapshot().LocaleOrDefault()),
		Title: title, CreatedAt: status.CreatedAt, Data: data,
	}
	store.publish(ConversationMessage{ID: id, Card: card, Message: Message{
		Type: "card", Source: "worker", Status: string(status.Status),
		Timestamp: status.CreatedAt, Content: title,
	}}, final)
}
