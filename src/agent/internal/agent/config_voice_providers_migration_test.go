package agent

import (
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// loadVoiceProviderConfigErr loads a config and returns the error, for the
// validation cases where loading must fail.
func loadVoiceProviderConfigErr(t *testing.T, body string) error {
	t.Helper()
	path := filepath.Join(t.TempDir(), "agent.toml")
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatalf("write config: %v", err)
	}
	_, err := LoadRuntimeConfig(path)
	return err
}

// Strict voice-provider checks belong to the config page's save path, NOT to
// boot. A TTS init failure is a logger.Warn today and the agent still starts
// without voice; Config.Validate() never checks the provider type either. So a
// device whose provider name went stale must keep booting -- refusing to start
// would be a regression on the most core scenario. ValidateVoiceProviders is
// the strict pass, called only when saving.
func TestVoiceProviderMisconfigurationDoesNotBlockBoot(t *testing.T) {
	// A record whose type is an LLM type, referenced by [tts].
	cfg := writeVoiceProviderConfig(t, `
[voice_settings.classic.tts.providers.bad]
type = "openai"

[voice_settings.classic.tts]
provider = "bad"
`)
	// Boot survived. The provider is left unresolved so tts.New() reports it.
	if cfg.TTS.Provider == "" {
		t.Error("tts.provider was blanked, which reads as 'TTS disabled' rather than 'misconfigured'")
	}

	// A reference left behind after its record was deleted.
	cfg = writeVoiceProviderConfig(t, `
[voice_settings.classic.tts.providers.fish]
type = "fish-audio"

[voice_settings.classic.tts]
provider = "typo-name"
`)
	if cfg.TTS.Provider != "typo-name" {
		t.Errorf("tts.provider = %q, want the raw ref preserved for the warning", cfg.TTS.Provider)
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

	// And the converse: a TTS type must not satisfy [model]. This one IS fatal
	// at load, because [model] is not optional the way voice is.
	loadErr := loadVoiceProviderConfigErr(t, `
[model_settings.providers.bad]
type = "minimax"

[model_settings.model]
provider = "bad"
model = "gpt-4o"
`)
	if loadErr == nil {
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

func TestVoiceModelProviderRealtimeProtocolValidation(t *testing.T) {
	for _, protocol := range []string{"", "ga", "legacy", "beta"} {
		cfg := Config{
			VoiceModelProviders: map[string]VoiceModelProvider{"gateway": {Type: "openai", RealtimeProtocol: protocol}},
			VoiceModel:          VoiceModelConfig{Provider: "gateway"},
		}
		if err := cfg.ValidateVoiceProviders(); err != nil {
			t.Errorf("protocol %q rejected: %v", protocol, err)
		}
	}
	for _, tc := range []struct {
		name, provider, protocol, want string
	}{
		{name: "unsupported protocol", provider: "openai", protocol: "v2", want: "unsupported protocol"},
		{name: "non-openai provider", provider: "gemini", protocol: "legacy", want: "only supported for provider=openai"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := Config{
				VoiceModelProviders: map[string]VoiceModelProvider{"gateway": {Type: tc.provider, RealtimeProtocol: tc.protocol}},
				VoiceModel:          VoiceModelConfig{Provider: "gateway"},
			}
			err := cfg.ValidateVoiceProviders()
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("ValidateVoiceProviders() error = %v, want %q", err, tc.want)
			}
		})
	}
}

func TestVoiceModelProviderTurnDetectionValidation(t *testing.T) {
	floatPtr := func(value float64) *float64 { return &value }
	for _, tc := range []struct {
		name         string
		providerType string
		turnType     string
		threshold    *float64
		silenceMs    int
		eagerness    string
	}{
		{name: "omitted values"},
		{name: "server VAD lower bounds", turnType: "server_vad", threshold: floatPtr(-1), silenceMs: 200},
		{name: "server VAD upper bounds", turnType: "server_vad", threshold: floatPtr(1), silenceMs: 6000},
		{name: "smart turn ignores the server VAD silence range", turnType: "smart_turn", threshold: floatPtr(0.3), silenceMs: 1},
		{name: "smart turn v2", turnType: "smart_turn_v2", threshold: floatPtr(-1)},
		{name: "OpenAI default server VAD tuning", providerType: "openai", threshold: floatPtr(0.8), silenceMs: 500},
		{name: "OpenAI semantic VAD", providerType: "openai", turnType: "semantic_vad", eagerness: "low"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			providerType := tc.providerType
			if providerType == "" {
				providerType = "qwen"
			}
			cfg := Config{
				VoiceModelProviders: map[string]VoiceModelProvider{
					"qwen-main": {
						Type: providerType, TurnDetection: tc.turnType,
						TurnDetectionThreshold: tc.threshold, TurnDetectionSilenceMs: tc.silenceMs,
						TurnDetectionEagerness: tc.eagerness,
					},
				},
				VoiceModel: VoiceModelConfig{Provider: "qwen-main"},
			}
			if err := cfg.ValidateVoiceProviders(); err != nil {
				t.Fatalf("valid Qwen turn detection rejected: %v", err)
			}
		})
	}

	for _, tc := range []struct {
		name   string
		record VoiceModelProvider
		want   string
	}{
		{name: "unknown mode", record: VoiceModelProvider{Type: "qwen", TurnDetection: "semantic_vad"}, want: "unsupported type"},
		{name: "negative silence", record: VoiceModelProvider{Type: "qwen", TurnDetectionSilenceMs: -1}, want: "must be >= 0"},
		{name: "threshold below minimum", record: VoiceModelProvider{Type: "qwen", TurnDetection: "server_vad", TurnDetectionThreshold: floatPtr(-1.01)}, want: "between -1 and 1"},
		{name: "smart turn threshold above maximum", record: VoiceModelProvider{Type: "qwen", TurnDetection: "smart_turn_v2", TurnDetectionThreshold: floatPtr(1.5)}, want: "between -1 and 1"},
		{name: "default threshold above maximum", record: VoiceModelProvider{Type: "qwen", TurnDetectionThreshold: floatPtr(1.01)}, want: "between -1 and 1"},
		{name: "threshold is NaN", record: VoiceModelProvider{Type: "qwen", TurnDetection: "server_vad", TurnDetectionThreshold: floatPtr(math.NaN())}, want: "finite value"},
		{name: "threshold is infinite", record: VoiceModelProvider{Type: "qwen", TurnDetection: "server_vad", TurnDetectionThreshold: floatPtr(math.Inf(1))}, want: "finite value"},
		{name: "silence below minimum", record: VoiceModelProvider{Type: "qwen", TurnDetection: "server_vad", TurnDetectionSilenceMs: 199}, want: "between 200 and 6000"},
		{name: "silence above maximum", record: VoiceModelProvider{Type: "qwen", TurnDetection: "server_vad", TurnDetectionSilenceMs: 6001}, want: "between 200 and 6000"},
		{name: "unsupported provider", record: VoiceModelProvider{Type: "xai", TurnDetection: "server_vad"}, want: "only supported for provider=qwen or provider=openai"},
		{name: "Qwen eagerness", record: VoiceModelProvider{Type: "qwen", TurnDetectionEagerness: "low"}, want: "only supported for provider=openai"},
		{name: "OpenAI Qwen mode", record: VoiceModelProvider{Type: "openai", TurnDetection: "smart_turn_v2"}, want: "unsupported type"},
		{name: "OpenAI threshold above maximum", record: VoiceModelProvider{Type: "openai", TurnDetectionThreshold: floatPtr(1.1)}, want: "between 0 and 1"},
		{name: "OpenAI eagerness without semantic VAD", record: VoiceModelProvider{Type: "openai", TurnDetectionEagerness: "high"}, want: "requires turn_detection"},
		{name: "OpenAI semantic VAD with server VAD tuning", record: VoiceModelProvider{Type: "openai", TurnDetection: "semantic_vad", TurnDetectionSilenceMs: 500}, want: "server_vad only"},
		{name: "OpenAI unknown eagerness", record: VoiceModelProvider{Type: "openai", TurnDetection: "semantic_vad", TurnDetectionEagerness: "eager"}, want: "unsupported value"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := Config{
				VoiceModelProviders: map[string]VoiceModelProvider{"voice": tc.record},
				VoiceModel:          VoiceModelConfig{Provider: "voice"},
			}
			err := cfg.ValidateVoiceProviders()
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("ValidateVoiceProviders() error = %v, want %q", err, tc.want)
			}
		})
	}
}

func TestLegacyQwenTurnDetectionValidationUsesServerVADRanges(t *testing.T) {
	threshold := 1.01
	err := (VoiceModelConfig{
		Provider: "qwen", TurnDetection: "server_vad",
		TurnDetectionThreshold: &threshold, TurnDetectionSilenceMs: 800,
	}).Validate()
	if err == nil || !strings.Contains(err.Error(), "voice_model.turn_detection_threshold") {
		t.Fatalf("VoiceModelConfig.Validate() error = %v, want threshold range error", err)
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
