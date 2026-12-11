package agent

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"

	"aico-agent/internal/agent/workshop"
	"github.com/tmc/langchaingo/llms"
)

func TestWorkshopMainUsesFixedEndpointAndDefault(t *testing.T) {
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.URL.String() != workshop.BaseURL+"/chat/completions" ||
			r.Header.Get("Authorization") != "Bearer workshop-test-key" {
			t.Fatal("chat request did not use the workshop endpoint and credential")
		}
		var payload struct{ Model string }
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil || payload.Model != workshop.Main {
			t.Fatalf("chat model = %q, decode error = %v", payload.Model, err)
		}
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(
			`{"choices":[{"index":0,"message":{"role":"assistant","content":"ready"},"finish_reason":"stop"}]}`,
		))}, nil
	})}
	definition, _ := lookupModelProviderDefinition(workshop.Provider)
	model, err := definition.build(ModelBuildContext{HTTPClient: client}, ModelConfig{
		Provider: workshop.Provider, APIKey: "workshop-test-key", BaseURL: "https://other.example",
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := model.GenerateContent(context.Background(), []llms.MessageContent{
		llms.TextParts(llms.ChatMessageTypeHuman, "Hello"),
	}); err != nil {
		t.Fatal(err)
	}
}

func TestWorkshopSTTPostsMultipart(t *testing.T) {
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.URL.String() != workshop.BaseURL+"/audio/transcriptions" ||
			r.Header.Get("Authorization") != "Bearer workshop-test-key" {
			t.Fatal("transcription request did not use the workshop endpoint and credential")
		}
		if err := r.ParseMultipartForm(1024); err != nil {
			t.Fatal(err)
		}
		if r.FormValue("model") != workshop.STT {
			t.Fatal("transcription request omitted the workshop default model")
		}
		f, _, err := r.FormFile("file")
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		audio, err := io.ReadAll(f)
		if err != nil || string(audio) != "RIFF audio" {
			t.Fatalf("audio = %q, err = %v", audio, err)
		}
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(`{"text":"hello"}`))}, nil
	})}
	definition, _ := lookupSTTProviderDefinition(workshop.Provider)
	stt, err := definition.build(Config{STT: STTConfig{APIKey: "workshop-test-key"}}, ProxyConfig{}, client, "zh")
	if err != nil {
		t.Fatal(err)
	}
	if got, err := stt.TranscribeWAV([]byte("RIFF audio")); err != nil || got != "hello" {
		t.Fatalf("transcript = %q, err = %v", got, err)
	}
}

func TestWorkshopTTSUsesSelectedRecordOnly(t *testing.T) {
	cfg := Config{
		TTS: TTSConfig{Provider: "my-workshop"},
		TTSProviders: map[string]TTSProvider{
			"aico":        {Type: workshop.Provider},
			"my-workshop": {Type: workshop.Provider, APIKey: "workshop-test-key"},
			"official":    {Type: "openrouter"},
		},
	}
	resolveTTSProvider(&cfg)
	if got := buildTTSProviderConfig(cfg); got.Provider != workshop.Provider || got.APIKey != "workshop-test-key" {
		t.Fatal("current workshop record was replaced by a different record")
	}
	for _, provider := range []string{"aico", "official"} {
		if got := buildTTSProviderConfigFor(cfg, provider); got.APIKey != "" {
			t.Fatalf("provider %s inherited the workshop key", provider)
		}
	}
}

func TestWorkshopTTSPlaybackTestUsesExplicitCandidates(t *testing.T) {
	cfg := Config{
		TTS: TTSConfig{Provider: "active-workshop"},
		TTSProviders: map[string]TTSProvider{
			"active-workshop": {Type: workshop.Provider, APIKey: "active-key"},
			"test-workshop":   {Type: workshop.Provider},
		},
	}
	resolveTTSProvider(&cfg)
	req := TTSPlaybackTestRequest{Provider: "test-workshop", APIKey: "candidate-key", Model: "example/model"}
	applyTTSPlaybackTestRequest(&cfg, req)
	got := buildTTSPlaybackTestProviderConfig(cfg, req)
	if got.Provider != workshop.Provider || got.APIKey != req.APIKey || got.Extra["model"] != req.Model {
		t.Fatal("playback test lost the candidate key or model")
	}
	if got := buildTTSPlaybackTestProviderConfig(cfg, TTSPlaybackTestRequest{}); got.APIKey != "" {
		t.Fatal("playback test inherited a key without an explicit candidate")
	}
}
