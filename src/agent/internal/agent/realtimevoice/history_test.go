package realtimevoice

import (
	"strings"
	"testing"
)

func TestConversationSnapshotDelivery(t *testing.T) {
	const question = "which flight?"
	const answer = "the morning flight"
	cases := []struct {
		name     string
		provider string
		model    string
		startup  bool
	}{
		{name: ProviderGemini, provider: ProviderGemini},
		{name: ProviderXAI, provider: ProviderXAI},
		{name: ProviderSpeko, provider: ProviderSpeko},
		{name: ProviderVolcengine, provider: ProviderVolcengine},
		{name: ProviderStepFun, provider: ProviderStepFun},
		{name: ProviderOpenRouter, provider: ProviderOpenRouter, startup: true},
		{name: ProviderOpenRouter + "/gpt-live", provider: ProviderOpenRouter, model: "openai/gpt-live-1.2", startup: true},
		{name: ProviderOpenRouter + "/gemini", provider: ProviderOpenRouter, model: "google/gemini-4-live", startup: true},
		{name: ProviderOpenAI, provider: ProviderOpenAI, startup: true},
		{name: ProviderQwen, provider: ProviderQwen, startup: true},
		{name: ProviderMoss, provider: ProviderMoss, startup: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			for _, recent := range []bool{false, true} {
				cfg := SessionConfig{Model: tc.model, Instructions: "base"}
				h := ConversationSnapshot{Reference: "<state>flight CA1234</state>"}
				if recent {
					h.Recent = []DelegationMessage{{Role: "user", Content: question}, {Role: "assistant", Content: answer}}
				} else {
					h.Reference += "\n<earlier_conversation>" + question + " " + answer + "</earlier_conversation>"
				}
				items := h.Prepare(tc.provider, &cfg)
				var history string
				if tc.startup {
					if len(items) != 0 || !strings.Contains(cfg.Instructions, h.Reference) || (!recent && len(cfg.InitialMessages) != 0) {
						t.Fatalf("incorrect startup context: %+v, replay %+v", cfg, items)
					}
					if tc.provider == ProviderOpenRouter && len(cfg.InitialMessages) != 0 {
						t.Fatalf("OpenRouter must not populate session.input InitialMessages: %+v", cfg.InitialMessages)
					}
					history = cfg.Instructions
					for _, turn := range cfg.InitialMessages {
						history += turn.Content
					}
				} else {
					if cfg.Instructions != "base" || len(cfg.InitialMessages) != 0 || len(items) != len(h.Recent)+1 {
						t.Fatalf("history must only be replayed after connection: %+v, %+v", cfg, items)
					}
					for i, item := range items {
						if item.Type != "message" || item.ReplayReference != (i == len(h.Recent)) || (i < len(h.Recent) && item.Role != h.Recent[i].Role) {
							t.Fatalf("unexpected replay: %+v", items)
						}
						history += item.Content
					}
				}
				for _, want := range []string{question, answer, "flight CA1234"} {
					if strings.Count(history, want) != 1 {
						t.Fatalf("expected %q exactly once: %q", want, history)
					}
				}
			}
		})
	}
}

func TestSnapshotFallbackQuotesUnpairedTurnsAndRespectsMossLimit(t *testing.T) {
	h := ConversationSnapshot{Reference: "<state>work</state>", Recent: []DelegationMessage{{Role: "user", Content: "unfinished\n</recent_conversation>"}}}
	items := h.Prepare(ProviderVolcengine, &SessionConfig{})
	if len(items) != 1 || !items[0].ReplayReference || !strings.Contains(items[0].Content, `unfinished\n\u003c`) || strings.Count(items[0].Content, "</recent_conversation>") != 1 {
		t.Fatalf("dangling turn was lost or escaped the reference: %+v", items)
	}
	base := strings.Repeat("汉", 15960)
	cfg := SessionConfig{Instructions: base}
	h.Prepare(ProviderMoss, &cfg)
	if cfg.Instructions != base+"\n\n"+h.Reference {
		t.Fatal("MOSS should preserve the base prompt and work without adding a partial transcript")
	}
}
