package agent

import (
	"context"
	"errors"
	"strings"
)

type STTTranscriptionTestRequest struct {
	Provider        string
	Language        string
	APIKey          string
	Model           string
	BaseURL         string
	AppID           string
	SecretID        string
	SecretKey       string
	Region          string
	EngineModelType string
	WAVData         []byte
}

type STTTranscriptionTestResult struct {
	Provider   string `json:"provider"`
	Transcript string `json:"transcript"`
}

type STTProviderTestResult struct {
	Provider string `json:"provider"`
}

func RunSTTProviderTest(ctx context.Context, cfg Config, req STTTranscriptionTestRequest) (STTProviderTestResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return STTProviderTestResult{}, err
	}

	applySTTTranscriptionTestRequest(&cfg, req)
	if strings.TrimSpace(cfg.STT.Provider) == "" {
		return STTProviderTestResult{}, errors.New("stt.provider is required")
	}
	if _, err := NewSTTClientFromConfig(cfg); err != nil {
		return STTProviderTestResult{Provider: cfg.STT.Provider}, err
	}
	return STTProviderTestResult{Provider: cfg.STT.Provider}, nil
}

func RunSTTTranscriptionTest(ctx context.Context, cfg Config, req STTTranscriptionTestRequest) (STTTranscriptionTestResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return STTTranscriptionTestResult{}, err
	}

	applySTTTranscriptionTestRequest(&cfg, req)
	if strings.TrimSpace(cfg.STT.Provider) == "" {
		return STTTranscriptionTestResult{}, errors.New("stt.provider is required")
	}
	if len(req.WAVData) == 0 {
		return STTTranscriptionTestResult{Provider: cfg.STT.Provider}, errors.New("audio data is required")
	}

	client, err := NewSTTClientFromConfig(cfg)
	if err != nil {
		return STTTranscriptionTestResult{Provider: cfg.STT.Provider}, err
	}
	transcript, err := client.TranscribeWAV(req.WAVData)
	result := STTTranscriptionTestResult{
		Provider:   cfg.STT.Provider,
		Transcript: strings.TrimSpace(transcript),
	}
	if err != nil {
		return result, err
	}
	if result.Transcript == "" {
		return result, errors.New("STT returned empty transcript")
	}
	return result, nil
}

func applySTTTranscriptionTestRequest(cfg *Config, req STTTranscriptionTestRequest) {
	if cfg == nil {
		return
	}
	wasOpenRouterGateway := strings.EqualFold(strings.TrimSpace(cfg.STT.Provider), "openrouter") && openRouterSTTUsesGateway(cfg.STT)
	if provider := strings.TrimSpace(req.Provider); provider != "" {
		if _, isRecord := cfg.STTProviders[provider]; isRecord {
			// Runtime config has already expanded the active provider record, so
			// its provider-specific values must not become fallbacks when the test
			// request selects another record. Rebuild from the selected record and
			// retain only the global preference shared by all STT providers.
			cfg.STT = STTConfig{
				Provider: provider,
				Language: cfg.STT.Language,
			}
		} else {
			cfg.STT.Provider = provider
		}
	}
	if language := strings.TrimSpace(req.Language); language != "" {
		cfg.STT.Language = language
	}
	if wasOpenRouterGateway && strings.TrimSpace(req.BaseURL) == "" {
		// An official endpoint test may use a supplied key or a named record's key.
		cfg.STT.APIKey = ""
	}
	if req.APIKey != "" {
		cfg.STT.APIKey = req.APIKey
	}
	// Always apply these — empty means the field was hidden/cleared by the UI.
	cfg.STT.Model = req.Model
	cfg.STT.BaseURL = req.BaseURL
	cfg.STT.UseNewAPI = false // A named record can restore this flag below.
	cfg.STT.AppID = req.AppID
	cfg.STT.SecretID = req.SecretID
	cfg.STT.SecretKey = req.SecretKey
	cfg.STT.Region = req.Region
	cfg.STT.EngineModelType = req.EngineModelType

	// Resolve an [stt_providers] reference last, for the same reason as TTS: the
	// form posts only the reference plus language. Without this the reference
	// reaches NewSTTClientFromConfig, which dispatches on the raw value, matches
	// no provider type, and reports "unsupported STT provider: <record name>"
	// for a record that is configured correctly. This also covers the live
	// session path, which reuses this request type.
	resolveSTTProvider(cfg)
}
