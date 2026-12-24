package agenttask

import (
	"context"
	"encoding/json"
	"time"
)

// Cards belong to the conversation and delivery envelope, never the Task
// snapshot (which is also sent to timeline and collaboration observers).
type Card struct {
	Fallback      string          `json:"fallback,omitempty"`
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

type cardRecorderKey struct{}

func RecordCards(ctx context.Context, cards []Card) {
	if record, ok := ctx.Value(cardRecorderKey{}).(func([]Card)); ok {
		record(cards)
	}
}

// SetCardSink installs the conversation writer before the queue is attached.
// Like the lifecycle observer, it must not call back into the manager.
func (m *Manager) SetCardSink(sink func(Task, []Card)) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.cardSink = sink
}

func (m *Manager) publishCardsLocked(item *entry) {
	if m.cardSink != nil && !item.task.Silent && item.task.Kind != KindRecap {
		m.cardSink(item.task, item.cards)
	}
}
