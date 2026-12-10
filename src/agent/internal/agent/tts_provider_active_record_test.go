package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"aico-agent/internal/agent/tts"
)

func TestTTSProviderRecordSendsSpeechToConfiguredBaseURL(t *testing.T) {
	const model = "google/gemini-3.1-flash-tts-preview"
	pcm := []byte{1, 2, 3, 4}
	gateway := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/v1/audio/speech" || r.Header.Get("Authorization") != "Bearer relay-key" {
			t.Error("speech request did not use the configured path and credential")
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body["model"] != model ||
			body["voice"] != "Kore" || body["response_format"] != "pcm" {
			t.Errorf("invalid speech request: body=%v err=%v", body, err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		_, _ = w.Write(pcm)
	}))
	defer gateway.Close()

	path := filepath.Join(t.TempDir(), "agent.toml")
	source := fmt.Sprintf(`
[voice_settings.classic.tts.providers.openrouter]
type = "openrouter"

[voice_settings.classic.tts.providers.new-api]
type = "openrouter"
base_url = %q
api_key = "relay-key"
model = %q

[voice_settings.classic.tts]
provider = "new-api"
`, " "+gateway.URL+"/v1/ ", model)
	if err := os.WriteFile(path, []byte(source), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadRuntimeConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	providerConfig := buildTTSProviderConfig(cfg)
	// Fail before opening a stream if resolution would hit a public service.
	if providerConfig.Endpoint != gateway.URL+"/v1/" {
		t.Fatalf("configured endpoint = %q, want mock gateway", providerConfig.Endpoint)
	}
	official := buildTTSProviderConfigFor(cfg, "openrouter")
	if official.Endpoint != "" || official.APIKey != "" {
		t.Fatal("switching to a keyless official record reused the relay's endpoint or key")
	}
	provider, err := tts.New(providerConfig)
	if err != nil {
		t.Fatal(err)
	}
	defer provider.Close()
	sink := &recordingSpeechSink{}
	stream, err := provider.BeginStream(context.Background(), sink)
	if err != nil {
		t.Fatal(err)
	}
	if err := stream.WriteText("Hello."); err != nil {
		t.Fatal(err)
	}
	if err := stream.Close(); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(sink.Bytes(), pcm) {
		t.Fatalf("playback PCM = %v, want %v", sink.Bytes(), pcm)
	}
}

type recordingSpeechSink struct{ bytes.Buffer }

func (*recordingSpeechSink) Format() tts.AudioFormat {
	return tts.AudioFormat{SampleRate: 24000, Channels: 1, BitWidth: 16}
}
func (s *recordingSpeechSink) WritePCM(data []byte) error {
	_, err := s.Write(data)
	return err
}
func (*recordingSpeechSink) Drain(context.Context) error { return nil }
func (*recordingSpeechSink) Stop() error                 { return nil }

// Two records of the same type are the whole point of named records, and they
// expose a seam between the two resolution steps: resolveTTSProvider (at load)
// replaces cfg.TTS.Provider with the resolved TYPE, which loses which record was
// chosen. buildTTSProviderConfig then re-resolves by type at speak time and,
// with two records of that type, can pick the other one -- speaking with the
// wrong account's key while the config page shows the right record selected.
func TestActiveRecordSurvivesSpeakTimeResolution(t *testing.T) {
	// The record names are chosen so the ACTIVE one sorts LAST. The type scan
	// walks names in sorted order, so a fixture whose active record happens to
	// sort first passes even when the seam is broken. "a-minimax" sorting ahead
	// of "z-minimax" is what makes this test able to fail.
	path := filepath.Join(t.TempDir(), "agent.toml")
	body := `
[voice_settings.classic.tts.providers.a-minimax]
type = "minimax"
api_key = "sk-aaa"
voice_id = "male-qn-qingse"

[voice_settings.classic.tts.providers.z-minimax]
type = "minimax"
api_key = "sk-bbb"
voice_id = "female-shaonv"

[voice_settings.classic.tts]
provider = "z-minimax"
`
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatalf("write config: %v", err)
	}
	cfg, err := LoadRuntimeConfig(path)
	if err != nil {
		t.Fatalf("LoadRuntimeConfig: %v", err)
	}

	// Load-time resolution picked the referenced record.
	if cfg.TTS.APIKey != "sk-bbb" {
		t.Fatalf("load resolved api_key = %q, want %q", cfg.TTS.APIKey, "sk-bbb")
	}

	// Speak time must not silently swap to a-minimax just because it sorts
	// first among records of type "minimax".
	got := buildTTSProviderConfig(cfg)
	if got.APIKey != "sk-bbb" {
		t.Errorf("speak-time api_key = %q, want %q (resolution swapped records)", got.APIKey, "sk-bbb")
	}
	if got.Voice != "female-shaonv" {
		t.Errorf("speak-time voice = %q, want %q", got.Voice, "female-shaonv")
	}
}

// Switching to a specific record by name must reach that record even when
// another record shares its type.
func TestSwitchByNameReachesTheNamedRecord(t *testing.T) {
	cfg := Config{
		TTSProviders: map[string]TTSProvider{
			"minimax-main": {Type: "minimax", APIKey: "sk-aaa", VoiceID: "male-qn-qingse"},
			"minimax-alt":  {Type: "minimax", APIKey: "sk-bbb", VoiceID: "female-shaonv"},
		},
		// As if minimax-alt were resolved at load.
		TTS: TTSConfig{Provider: "minimax", APIKey: "sk-bbb", VoiceID: "female-shaonv"},
	}

	got := buildTTSProviderConfigFor(cfg, "minimax-main")
	if got.APIKey != "sk-aaa" {
		t.Errorf("api_key = %q, want %q for an explicit record name", got.APIKey, "sk-aaa")
	}
	if got.Voice != "male-qn-qingse" {
		t.Errorf("voice = %q, want %q", got.Voice, "male-qn-qingse")
	}
}

// Switching by bare type (what the phone sends) to a type that is NOT active
// still resolves through the records.
func TestSwitchByTypeToInactiveProviderUsesItsRecord(t *testing.T) {
	cfg := Config{
		TTSProviders: map[string]TTSProvider{
			"minimax-alt": {Type: "minimax", APIKey: "sk-bbb"},
			"fish":        {Type: "fish-audio", APIKey: "sk-fish", ReferenceID: "ref-abc"},
		},
		TTS: TTSConfig{Provider: "minimax", APIKey: "sk-bbb"},
	}

	got := buildTTSProviderConfigFor(cfg, "fish-audio")
	if got.APIKey != "sk-fish" {
		t.Errorf("api_key = %q, want %q", got.APIKey, "sk-fish")
	}
	if ref, _ := got.Extra["reference_id"].(string); ref != "ref-abc" {
		t.Errorf("reference_id = %q, want %q", ref, "ref-abc")
	}
}
