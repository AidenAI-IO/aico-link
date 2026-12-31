package realtimevoice

import (
	"encoding/json"
	"testing"
)

func TestSupportsImageInput(t *testing.T) {
	for _, tc := range []struct {
		provider, model string
		want            bool
	}{
		{ProviderOpenAI, "", false},
		{ProviderOpenAI, "gpt-live-1.1", false},
		{ProviderGemini, "models/gemini-3.8-live", true},
		{ProviderGemini, Gemini38ThinkingModel, true},
		{ProviderGemini, "", false},
		{ProviderGemini, DefaultGeminiLiveModel, false},
		{ProviderQwen, "", false},
		{ProviderXAI, "", false},
		{ProviderMoss, "", false},
	} {
		if got := SupportsImageInput(tc.provider, tc.model); got != tc.want {
			t.Errorf("SupportsImageInput(%q, %q) = %t, want %t", tc.provider, tc.model, got, tc.want)
		}
	}
}

func TestImageWirePayloads(t *testing.T) {
	image := Image{Caption: "screen", MIMEType: "image/jpeg", Data: []byte("jpeg")}
	gemini, _ := json.Marshal(geminiFunctionResponse("call_1", "screenshot", `"ok"`, []Image{image}))
	if want := `{"id":"call_1","name":"screenshot","parts":[{"inlineData":{"data":"anBlZw==","mimeType":"image/jpeg"}}],"response":{"image_caption":"screen","result":"ok"}}`; string(gemini) != want {
		t.Fatalf("gemini function response = %s, want %s", gemini, want)
	}
	typed, _ := json.Marshal(geminiMessageParts(ContextItem{Content: "what is this?", Images: []Image{{MIMEType: "image/png", Data: []byte("png")}}}))
	if want := `[{"text":"what is this?"},{"inlineData":{"data":"cG5n","mimeType":"image/png"}}]`; string(typed) != want {
		t.Fatalf("typed gemini turn = %s, want %s", typed, want)
	}
	// A replayed message whose text is only its image caption keeps the
	// caption and sends no empty text part.
	captionOnly := ContextItem{Type: "message", Role: "user", Images: []Image{image}}
	geminiReplay, _ := json.Marshal(geminiMessageParts(captionOnly))
	if want := `[{"text":"screen"},{"inlineData":{"data":"anBlZw==","mimeType":"image/jpeg"}}]`; string(geminiReplay) != want {
		t.Fatalf("replayed gemini turn = %s, want %s", geminiReplay, want)
	}
}
