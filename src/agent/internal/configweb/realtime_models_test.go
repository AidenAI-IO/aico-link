package configweb

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"aico-agent/internal/agent"
)

func TestRealtimeModelsCatalogFiltersNonConversationalModelsAndHandlesAuth(t *testing.T) {
	options := testOptions(t)
	t.Setenv("TEST_OR_RT_KEY", "or-rt-secret")
	const configTOML = `[voice_settings.realtime.providers.or-live]
type = "openrouter"
api_key = "$TEST_OR_RT_KEY"
[voice_settings.realtime]
provider = "or-live"
`
	if err := os.WriteFile(options.AgentConfigPath, []byte(configTOML), 0600); err != nil {
		t.Fatal(err)
	}
	server, err := NewServer(options)
	if err != nil {
		t.Fatal(err)
	}

	upstreamStatus := http.StatusOK
	redirectTargetHit := false
	server.mainModelsClient = &http.Client{Transport: decisionCatalogTransport(func(req *http.Request) (*http.Response, error) {
		if req.URL.Host == "evil.example" {
			redirectTargetHit = true
			t.Errorf("followed cross-host redirect with auth=%q", req.Header.Get("Authorization"))
		}
		if req.URL.Host != "openrouter.ai" || req.URL.Path != "/api/alpha/realtime/models" {
			t.Errorf("realtime catalog URL = %s", req.URL)
		}
		if got := req.Header.Get("Authorization"); got != "Bearer or-rt-secret" {
			t.Errorf("Authorization = %q, want Bearer or-rt-secret", got)
		}
		if req.Header.Get("HTTP-Referer") == "" || req.Header.Get("X-OpenRouter-Title") == "" {
			t.Errorf("missing OpenRouter attribution headers: %+v", req.Header)
		}
		if upstreamStatus == http.StatusFound {
			h := make(http.Header)
			h.Set("Location", "https://evil.example/steal")
			return &http.Response{StatusCode: http.StatusFound, Header: h, Body: io.NopCloser(strings.NewReader(""))}, nil
		}
		return &http.Response{StatusCode: upstreamStatus, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(`{"data":[
			{"id":"elevenlabs/scribe-v3-live","name":"Scribe v3 Live","output_modalities":[{"type":"text"}],"endpoints":[{"protocol":"elevenlabs_scribe","event_schema":"elevenlabs_scribe"}]},
			{"id":"inworld/inworld-tts-2-realtime","name":"Inworld TTS 2","output_modalities":[{"type":"audio"}],"endpoints":[{"protocol":"inworld_tts","event_schema":"inworld_tts"}]},
			{"id":"meta/muse-realtime-voice-1.0","name":"Muse Realtime","output_modalities":[{"type":"audio"}],"endpoints":[{"protocol":"meta_realtime","event_schema":"openai_realtime"}]},
			{"id":"google/gemini-live-duplex-1","name":"Gemini Duplex","output_modalities":[{"type":"audio"}],"endpoints":[{"protocol":"gemini_duplex","event_schema":"openai_realtime"}]},
			{"id":"vendor/custom-voice-1","name":"Custom Voice 1","output_modalities":[{"type":"audio"}],"endpoints":[{"protocol":"custom","event_schema":"openai_realtime"}]},
			{"id":"openai/gpt-live-1.2","name":"GPT-Live 1.2","output_modalities":[{"type":"audio"}],"endpoints":[{"protocol":"gpt_live","event_schema":"gpt_live"}]},
			{"id":"openai/gpt-realtime-2.1","name":"GPT Realtime 2.1","output_modalities":[{"type":"audio"}],"endpoints":[{"protocol":"openai_realtime","event_schema":"openai_realtime"}]}
		]}`))}, nil
	}), CheckRedirect: nil}

	get := func(query string) *httptest.ResponseRecorder {
		resp := httptest.NewRecorder()
		server.APIHandler().ServeHTTP(resp, httptest.NewRequest(http.MethodGet, "/api/models?"+query, nil))
		return resp
	}

	resp := get("provider=openrouter&kind=realtime&record=or-live&locale=en-US")
	var payload struct {
		Source string                     `json:"source"`
		Status agent.ModelCatalogStatus   `json:"status"`
		Models []agent.LocalizedModelInfo `json:"models"`
	}
	if resp.Code != http.StatusOK || json.Unmarshal(resp.Body.Bytes(), &payload) != nil {
		t.Fatalf("status=%d body=%s", resp.Code, resp.Body.String())
	}
	if payload.Source != "provider" || payload.Status != "" {
		t.Fatalf("source=%q status=%q", payload.Source, payload.Status)
	}
	if len(payload.Models) != 3 {
		t.Fatalf("expected 3 conversational models after filtering STT/TTS/deferred, got %+v", payload.Models)
	}
	if !payload.Models[0].Recommended || payload.Models[0].ID != "openai/gpt-live-1.2" ||
		!payload.Models[1].Recommended || payload.Models[1].ID != "openai/gpt-realtime-2.1" ||
		payload.Models[2].Recommended || payload.Models[2].ID != "vendor/custom-voice-1" {
		t.Fatalf("unexpected filtered/sorted catalog: %+v", payload.Models)
	}

	// 403 (e.g. non-Global region or workspace without Realtime alpha access) surfaces access_denied with fallback suggestions.
	upstreamStatus = http.StatusForbidden
	resp = get("provider=openrouter&kind=realtime&record=or-live")
	payload = struct {
		Source string                     `json:"source"`
		Status agent.ModelCatalogStatus   `json:"status"`
		Models []agent.LocalizedModelInfo `json:"models"`
	}{}
	if resp.Code != http.StatusOK || json.Unmarshal(resp.Body.Bytes(), &payload) != nil {
		t.Fatalf("403 status=%d body=%s", resp.Code, resp.Body.String())
	}
	if payload.Status != agent.ModelCatalogForbidden || payload.Source != "fallback" || len(payload.Models) == 0 {
		t.Fatalf("expected access_denied fallback, got %+v", payload)
	}

	// Redirects must not leak Authorization to another host.
	upstreamStatus = http.StatusFound
	resp = get("provider=openrouter&kind=realtime&record=or-live")
	if redirectTargetHit || resp.Code != http.StatusOK {
		t.Fatalf("redirect handling failed: hit=%v code=%d", redirectTargetHit, resp.Code)
	}

	// Non-OpenRouter providers reject kind=realtime.
	if resp = get("provider=qwen&kind=realtime"); resp.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for unsupported realtime catalog provider, got %d", resp.Code)
	}
}
