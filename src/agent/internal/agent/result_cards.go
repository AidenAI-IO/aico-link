package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"aico-agent/internal/agenttask"
)

type resultCardsKey struct{}

type cardCandidate struct {
	callID string
	card   agenttask.Card
}

// Keep structured results local to one Worker execution. Never parse model
// prose or shell stdout as a card; device-cli records the controller reply.
type resultCards struct {
	mu         sync.Mutex
	locale     string
	candidates []cardCandidate
	present    []string
}

type cardAppointment struct {
	Title    string `json:"title"`
	Start    string `json:"start_at"`
	End      string `json:"end_at"`
	Location string `json:"location,omitempty"`
}

func captureCard(ctx context.Context, id, tool, input, output string) {
	c, _ := ctx.Value(resultCardsKey{}).(*resultCards)
	if c == nil {
		return
	}
	switch tool {
	case toolFinish, toolBridgeCalendar, toolBridgeHealth:
	default:
		return
	}
	var args struct {
		Action  string
		Present []string
	}
	if json.Unmarshal([]byte(input), &args) != nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	card := agenttask.Card{SourceTool: tool}
	var data any
	switch tool {
	case toolFinish:
		c.present = args.Present
		return
	case toolBridgeCalendar:
		var resp struct {
			OK     bool
			Events []cardAppointment
		}
		if !strings.EqualFold(args.Action, "query") || json.Unmarshal([]byte(output), &resp) != nil || !resp.OK {
			return
		}
		card.Kind = "calendar_events"
		card.Title = c.title("日程", "Calendar")
		data = map[string]any{"events": append([]cardAppointment{}, resp.Events...)}
	case toolBridgeHealth:
		var resp struct {
			OK                    bool
			From, To, Granularity string
			Metrics               map[string]json.RawMessage
			Unavailable           []struct {
				Metric string `json:"metric"`
			}
		}
		if json.Unmarshal([]byte(output), &resp) != nil || !resp.OK {
			return
		}
		for name := range resp.Metrics {
			if !slices.Contains(healthMetrics, name) {
				delete(resp.Metrics, name)
			}
		}
		card.Kind = "health_summary"
		card.Title = c.title("健康概览", "Health summary")
		data = map[string]any{"from": resp.From, "to": resp.To, "granularity": resp.Granularity, "metrics": resp.Metrics, "unavailable": resp.Unavailable}

	}
	card.Data, _ = json.Marshal(data)
	c.candidates = append(c.candidates, cardCandidate{id, card})
}

func (c *resultCards) title(zh, en string) string {
	if c.locale == localeSimplifiedChinese {
		return zh
	}
	return en
}

func (c *resultCards) build(taskID, answer string) []agenttask.Card {
	c.mu.Lock()
	defer c.mu.Unlock()
	var cards []agenttask.Card
	if c.present != nil {
		seen := map[string]bool{}
		for _, id := range c.present {
			if id == "" || seen[id] {
				continue
			}
			seen[id] = true
			for _, candidate := range c.candidates {
				if candidate.callID == id {
					cards = append(cards, candidate.card)
				}
			}
		}
	} else {
		last := map[string]int{}
		for i, v := range c.candidates {
			last[v.card.SourceTool] = i
		}
		for i, v := range c.candidates {
			if last[v.card.SourceTool] == i {
				cards = append(cards, v.card)
			}
		}
	}
	now := time.Now().UTC()
	for i := range cards {
		card := &cards[i]
		card.Fallback = truncateRunes(answer, 600)
		card.CardID = fmt.Sprintf("card_%s_%d", taskID, i)
		card.SchemaVersion = 1
		card.TaskID = taskID
		card.Locale = c.locale
		card.CreatedAt = now
	}
	return cards
}

// PublishCards updates the task in its original conversation position. Only
// structured tool results get additional rows. A finish replay may repair an
// interrupted row, but must not recreate a cleared task or a scheduled report.
func (s *Server) PublishCards(task agenttask.Task, cards []agenttask.Card) {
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
		card := &agenttask.Card{
			CardID: id, Kind: "task", SchemaVersion: 1, TaskID: task.ID,
			SourceTool: "task_manager", Locale: liveActivityLocale(s.runtime.ConfigSnapshot().LocaleOrDefault()),
			Title: title, CreatedAt: task.CreatedAt, Data: data,
		}
		store.publish(ConversationMessage{ID: id, Card: card, Message: Message{
			Type: "card", Source: "worker", Status: string(task.Status),
			Timestamp: task.CreatedAt, Content: strings.TrimSpace(title + "\n" + summary),
		}}, final)
	}
	for _, card := range cards {
		if _, ok := store.indices[card.CardID]; ok {
			continue
		}
		store.publish(ConversationMessage{ID: card.CardID, Card: &card, Message: Message{Type: "card", Source: "worker", Timestamp: card.CreatedAt, Content: card.Fallback}}, true)
	}
}
