package agent

import (
	"encoding/json"
	"strings"
	"time"

	"aico-agent/internal/agenttask"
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

// PublishTaskCard updates the original row. Replaying a finish can repair an
// interrupted preview, but must not recreate a cleared task or scheduled report.
func (s *Server) PublishTaskCard(task agenttask.Task) {
	store := s.rawConversation()
	store.mu.Lock()
	defer store.mu.Unlock()
	id := "task:" + task.ID
	index, exists := store.indices[id]
	final := task.CompletedAt != nil
	if !exists && task.Status != agenttask.StatusQueued {
		return
	}
	if !final || store.messages[index].Status != string(task.Status) {
		title := truncateRunes(task.Prompt, 100)
		summary := task.Progress
		if final {
			summary = task.Result
		}
		if task.Error != "" {
			summary = task.Error
		}
		if task.Takeover != nil {
			summary = task.Takeover.Instruction
		}
		summary = truncateRunes(summary, 600)
		data, _ := json.Marshal(map[string]any{"summary": summary, "handoff": task.Takeover != nil})
		card := &Card{
			CardID: id, Kind: "task", SchemaVersion: 1, TaskID: task.ID,
			SourceTool: "task_manager", Locale: liveActivityLocale(s.runtime.ConfigSnapshot().LocaleOrDefault()),
			Title: title, CreatedAt: task.CreatedAt, Data: data,
		}
		store.publish(ConversationMessage{ID: id, Card: card, Message: Message{
			Type: "card", Source: "worker", Status: string(task.Status),
			Timestamp: task.CreatedAt, Content: strings.TrimSpace(title + "\n" + summary),
		}}, final)
	}
}
