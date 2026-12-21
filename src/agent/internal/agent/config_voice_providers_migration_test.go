package agent

import (
	"strings"
	"testing"
)

func TestUnknownVoiceProviderClearsOnlyDependentMode(t *testing.T) {
	for _, tc := range []struct{ mode, want string }{
		{"stt", ""}, {"realtime", "realtime"},
	} {
		t.Run(tc.mode, func(t *testing.T) {
			cfg := writeVoiceProviderConfig(t, `
[voice_settings.mode]
input_mode = "`+tc.mode+`"
[voice_settings.realtime]
provider = "speech"
[voice_settings.realtime.providers.speech]
type = "openai"
api_key = "active-key"
[voice_settings.classic.stt]
provider = "speech"
[voice_settings.classic.stt.providers.speech]
provider = "openai"
[voice_settings.classic.tts]
provider = "speech"
[voice_settings.classic.tts.providers.speech]
type = "openai"
`)
			if cfg.InputMode != tc.want || cfg.TTS.Provider != "" || len(cfg.TTSProviders) != 0 {
				t.Fatalf("mode=%q, TTS=%q", cfg.InputMode, cfg.TTS.Provider)
			}
			if cfg.STT.Provider != "openai" || cfg.VoiceModel.Provider != "openai" || cfg.VoiceModel.APIKey != "active-key" {
				t.Fatal("valid STT alias or realtime provider was lost")
			}
		})
	}
}

// The TTS type whitelist must stay separate from isKnownProviderType. Merging
// them so one list serves all three would let [model] provider = "minimax" pass
// validation and only fail later when the model client is built.
func TestTTSProviderTypeWhitelistIsSeparateFromLLM(t *testing.T) {
	cfg := Config{
		TTSProviders: map[string]TTSProvider{"bad": {Type: "openai"}},
		TTS:          TTSConfig{Provider: "bad"},
	}
	err := cfg.ValidateVoiceProviders()
	if err == nil {
		t.Fatal("expected an error: openai is an LLM type, not a TTS type")
	}
	if !strings.Contains(err.Error(), "tts_providers.bad") {
		t.Errorf("error %q should name the offending record", err.Error())
	}

	if err := validateModelProvider("bad", ModelProvider{Type: "minimax"}); err == nil {
		t.Fatal("expected an error: minimax is a TTS type, not an LLM type")
	}
}

func TestSTTProviderTypeWhitelist(t *testing.T) {
	cfg := Config{
		STTProviders: map[string]STTProvider{"bad": {Type: "minimax"}},
		STT:          STTConfig{Provider: "bad"},
	}
	err := cfg.ValidateVoiceProviders()
	if err == nil {
		t.Fatal("expected an error: minimax is a TTS type, not an STT type")
	}
	if !strings.Contains(err.Error(), "stt_providers.bad") {
		t.Errorf("error %q should name the offending record", err.Error())
	}
}

func TestVoiceProviderRecordRequiresType(t *testing.T) {
	cfg := Config{
		TTSProviders: map[string]TTSProvider{"empty": {APIKey: "sk-xxx"}},
		TTS:          TTSConfig{Provider: "empty"},
	}
	err := cfg.ValidateVoiceProviders()
	if err == nil {
		t.Fatal("expected an error: a record with no provider type is unusable")
	}
	if !strings.Contains(err.Error(), "provider type is required") {
		t.Errorf("error %q should explain the missing type", err.Error())
	}
}

// A reference left behind after its record was deleted is rejected on save, so
// the config page cannot persist a config that silently loses voice.
func TestVoiceProviderDanglingRefRejectedOnSave(t *testing.T) {
	cfg := Config{
		TTSProviders: map[string]TTSProvider{"fish": {Type: "fish-audio"}},
		TTS:          TTSConfig{Provider: "typo-name"},
	}
	if err := cfg.ValidateVoiceProviders(); err == nil {
		t.Fatal("expected an error: typo-name is neither a record nor a TTS type")
	}
}

// An unreferenced record is user data parked for later. It must not block a
// save even when this build has no adapter for its provider type.
func TestUnreferencedVoiceRecordToleratedOnSave(t *testing.T) {
	cfg := Config{
		TTSProviders: map[string]TTSProvider{
			"fish":     {Type: "fish-audio"},
			"cartesia": {Type: "cartesia"},
		},
		TTS: TTSConfig{Provider: "fish"},
	}
	if err := cfg.ValidateVoiceProviders(); err != nil {
		t.Errorf("unreferenced cartesia record should be tolerated, got: %v", err)
	}
}

// The legacy flat [stt] credential set upgrades the same way, so both voice
// sections reach the config page in one shape.
func TestLegacySTTFlatFieldsMigrateToRecord(t *testing.T) {
	cfg := writeVoiceProviderConfig(t, `
[voice_settings.classic.stt]
provider = "tencent-asr"
app_id = "1234"
secret_id = "AKID-xxx"
secret_key = "secret-yyy"
region = "ap-shanghai"
language = "zh"
`)

	rec, ok := cfg.STTProviders["tencent-asr"]
	if !ok {
		t.Fatalf("expected a tencent-asr record, got %v", sttRecordNames(cfg.STTProviders))
	}
	if rec.AppID != "1234" || rec.SecretID != "AKID-xxx" || rec.SecretKey != "secret-yyy" {
		t.Errorf("record did not carry the Tencent credentials: %+v", rec)
	}
	if rec.Region != "ap-shanghai" {
		t.Errorf("record region = %q, want %q", rec.Region, "ap-shanghai")
	}
	// language is global and must not migrate into the record.
	if cfg.STT.Language != "zh" {
		t.Errorf("stt.language = %q, want %q to stay on the flat section", cfg.STT.Language, "zh")
	}
}

// With no TTS configured at all, nothing is invented: TTS stays opt-in.
func TestNoVoiceProviderStaysEmpty(t *testing.T) {
	cfg := writeVoiceProviderConfig(t, `
[model_settings.model]
provider = "openai"
model = "gpt-4o"
api_key = "sk-test"
`)
	if cfg.TTS.Provider != "" {
		t.Errorf("tts.provider = %q, want empty", cfg.TTS.Provider)
	}
	if len(cfg.TTSProviders) != 0 {
		t.Errorf("len(tts_providers) = %d, want 0", len(cfg.TTSProviders))
	}
	if len(cfg.STTProviders) != 0 {
		t.Errorf("len(stt_providers) = %d, want 0", len(cfg.STTProviders))
	}
}

func recordNames(records map[string]TTSProvider) []string {
	names := make([]string, 0, len(records))
	for name := range records {
		names = append(names, name)
	}
	return names
}

func sttRecordNames(records map[string]STTProvider) []string {
	names := make([]string, 0, len(records))
	for name := range records {
		names = append(names, name)
	}
	return names
}
