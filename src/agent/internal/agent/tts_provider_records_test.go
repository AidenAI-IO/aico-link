package agent

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"aico-agent/internal/agent/tts"
)

// Runtime switching must read the target provider's own credentials instead of
// falling back to the active provider's key.
func TestBuildTTSProviderConfigForUsesRecords(t *testing.T) {
	cfg := Config{
		TTSProviders: map[string]TTSProvider{
			"minimax-main": {Type: "minimax", APIKey: "sk-minimax", VoiceID: "male-qn-qingse"},
			"fish-main":    {Type: "fish-audio", APIKey: "sk-fish", ReferenceID: "ref-abc"},
			"local":        {Type: "ekho"},
		},
		TTS: TTSConfig{Provider: "minimax", APIKey: "sk-minimax", VoiceID: "male-qn-qingse"},
	}

	// Switching to fish-audio must pick up the fish record, not the active
	// minimax key.
	got := buildTTSProviderConfigFor(cfg, "fish-audio")
	if got.Provider != "fish-audio" {
		t.Errorf("provider = %q, want %q", got.Provider, "fish-audio")
	}
	if got.APIKey != "sk-fish" {
		t.Errorf("api_key = %q, want %q (fell back to the active provider's key)", got.APIKey, "sk-fish")
	}
	if ref, _ := got.Extra["reference_id"].(string); ref != "ref-abc" {
		t.Errorf("reference_id = %q, want %q", ref, "ref-abc")
	}
	// Fish Audio does not use voice, and must not inherit minimax's.
	if got.Voice != "" {
		t.Errorf("voice = %q, want empty for fish-audio", got.Voice)
	}
	local := buildTTSProviderConfigFor(cfg, "local")
	if local.Provider != "ekho" || local.APIKey != "" || local.Voice != "" || len(local.Extra) != 1 || local.Extra["pace_audio"] != true {
		t.Fatalf("local provider inherited cloud settings: %#v", local)
	}
}

// A record can also be addressed by name, which is what the config page passes.
func TestBuildTTSProviderConfigForAcceptsRecordName(t *testing.T) {
	cfg := Config{
		TTSProviders: map[string]TTSProvider{
			"fish-main": {Type: "fish-audio", APIKey: "sk-fish", ReferenceID: "ref-abc"},
		},
		TTS: TTSConfig{Provider: "fish-main"},
	}

	got := buildTTSProviderConfigFor(cfg, "fish-main")
	if got.Provider != "fish-audio" {
		t.Errorf("provider = %q, want the record's type %q", got.Provider, "fish-audio")
	}
	if got.APIKey != "sk-fish" {
		t.Errorf("api_key = %q, want %q", got.APIKey, "sk-fish")
	}
}

func TestBuildTTSProviderConfigForResolvesAPIKeyEnvironmentReference(t *testing.T) {
	t.Setenv("AICO_TEST_SWITCH_KEY", "sk-env-switch")
	cfg := Config{
		TTSProviders: map[string]TTSProvider{
			"fish-main": {Type: "fish-audio", APIKey: "$AICO_TEST_SWITCH_KEY"},
		},
	}

	got := buildTTSProviderConfigFor(cfg, "fish-audio")
	if got.APIKey != "sk-env-switch" {
		t.Errorf("api_key = %q, want %q from environment reference", got.APIKey, "sk-env-switch")
	}
}

func TestBuildTTSProviderConfigForDoesNotFallbackWhenRecordEnvironmentReferenceIsUnavailable(t *testing.T) {
	t.Setenv("AICO_TEST_MISSING_SWITCH_KEY", "")
	cfg := Config{
		TTSProviders: map[string]TTSProvider{
			"fish-main": {Type: "fish-audio", APIKey: "$AICO_TEST_MISSING_SWITCH_KEY"},
		},
		TTS: TTSConfig{Provider: "minimax", APIKey: "active-provider-secret"},
	}

	got := buildTTSProviderConfigFor(cfg, "fish-main")
	if got.APIKey != "" {
		t.Fatalf("api_key = %q, want empty resolved record credential without active-provider fallback", got.APIKey)
	}
}

func TestBuildTTSProviderConfigForFallsBackWhenRecordCredentialIsBlank(t *testing.T) {
	cfg := Config{
		TTSProviders: map[string]TTSProvider{
			"fish-main": {Type: "fish-audio"},
		},
		TTS: TTSConfig{Provider: "minimax", APIKey: "active-provider-secret"},
	}

	got := buildTTSProviderConfigFor(cfg, "fish-main")
	if got.APIKey != "active-provider-secret" {
		t.Fatalf("api_key = %q, want blank record to use the flat TTS fallback", got.APIKey)
	}
}

func TestLocalTTSDefaultsAndSwitching(t *testing.T) {
	cfg := DefaultConfig()
	if cfg.TTS.Provider != "ltvox" {
		t.Fatalf("default provider = %q", cfg.TTS.Provider)
	}
	cfg.TTS.APIKey = "cloud-key"
	cfg.TTS.VoiceID = "cloud-voice"
	cfg.TTSProviders = map[string]TTSProvider{"ltvox-local": {Type: "ltvox"}, "ekho-local": {Type: "ekho"}}
	for name, rate := range map[string]int{"ltvox": 16000, "ekho": 22050} {
		local := buildTTSProviderConfigFor(cfg, name+"-local")
		if local.Provider != name || local.APIKey != "" || local.Voice != "" || len(local.Extra) != 1 || local.Extra["pace_audio"] != true {
			t.Fatalf("local config: %#v", local)
		}
		p, err := tts.New(local)
		if err != nil {
			t.Fatal(err)
		}
		if f := ttsPlaybackFormat(cfg, p.Capabilities()); f.SampleRate != rate || f.BitWidth != 16 || f.Channels != 1 {
			t.Fatal(f)
		}
		p.Close()
	}
}

func TestLocalTTSTemplate(t *testing.T) {
	data, err := os.ReadFile("../../config/agent.toml")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"ltvox", "ekho"} {
		path := filepath.Join(t.TempDir(), "agent.toml")
		source := strings.Replace(string(data), `provider = "ltvox-local"`, `provider = "`+want+`-local"`, 1)
		if err := os.WriteFile(path, []byte(source), 0600); err != nil {
			t.Fatal(err)
		}
		cfg, err := LoadRuntimeConfig(path)
		if err != nil {
			t.Fatal(err)
		}
		if cfg.TTS.Provider != want {
			t.Fatalf("resolved %q, want %q", cfg.TTS.Provider, want)
		}
	}
}
