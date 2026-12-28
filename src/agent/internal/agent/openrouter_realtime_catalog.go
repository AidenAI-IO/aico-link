package agent

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"slices"
	"strings"

	"aico-agent/internal/agent/realtimevoice"
	"aico-agent/internal/openrouterapp"
)

const OpenRouterRealtimeModelsURL = "https://openrouter.ai/api/alpha/realtime/models"

// SavedRealtimeCatalogProvider resolves a named realtime voice record without
// borrowing credentials from another record of the same provider type.
func (c Config) SavedRealtimeCatalogProvider(provider, recordName string) (VoiceModelProvider, bool) {
	provider = normalizeVoiceModelProviderType(provider)
	if recordName != "" {
		record, ok := c.VoiceModelProviders[recordName]
		if !ok || normalizeVoiceModelProviderType(record.Type) != provider {
			return VoiceModelProvider{}, false
		}
		record.Type = provider
		return record, true
	}
	if record, ok := c.VoiceModelProviders[provider]; ok && normalizeVoiceModelProviderType(record.Type) == provider {
		record.Type = provider
		return record, true
	}
	if normalizeVoiceModelProviderType(c.VoiceModel.Provider) == provider {
		return VoiceModelProvider{
			Type:     provider,
			APIKey:   c.VoiceModel.APIKey,
			Endpoint: c.VoiceModel.Endpoint,
			BaseURL:  c.VoiceModel.BaseURL,
		}, true
	}
	return VoiceModelProvider{Type: provider}, true
}

type openRouterRealtimeModelRecommendation struct {
	id            string
	recommended   bool
	descriptionEN string
	descriptionZH string
}

var openRouterRealtimeRecommendations = []openRouterRealtimeModelRecommendation{
	{
		id:            "openai/gpt-realtime-2.1",
		recommended:   true,
		descriptionEN: "Speech-to-speech with delegate tool calling and transcripts",
		descriptionZH: "语音对话，支持 delegate 工具委派与双向转录",
	},
	{
		id:            "openai/gpt-realtime-2.1-mini",
		recommended:   true,
		descriptionEN: "Lower-cost speech-to-speech with delegate tool calling",
		descriptionZH: "低成本语音对话，支持 delegate 工具委派",
	},
	{
		id:            "openai/gpt-live-1.2",
		recommended:   true,
		descriptionEN: "Full-duplex GPT-Live over WebSocket with native client delegation (no screen video)",
		descriptionZH: "全双工 GPT-Live（WebSocket 原生委派，不支持屏幕视频）",
	},
	{
		id:            "x-ai/grok-voice",
		recommended:   true,
		descriptionEN: "Grok Voice speech-to-speech with delegate tool calling and transcripts",
		descriptionZH: "Grok 语音对话，支持 delegate 工具委派与双向转录",
	},
	{
		id:            "elevenlabs/realtime-v1-mini",
		recommended:   false,
		descriptionEN: "Semantic turn detection with delegate tool calling and transcripts",
		descriptionZH: "语义轮次检测，支持 delegate 工具委派与双向转录",
	},
	{
		id:            "elevenlabs/realtime-v1-max",
		recommended:   false,
		descriptionEN: "Larger ElevenLabs voice agent model with delegate tool calling",
		descriptionZH: "ElevenLabs 高阶语音模型，支持 delegate 工具委派",
	},
	{
		id:            "qwen/qwen3.8-omni-flash-realtime",
		recommended:   false,
		descriptionEN: "Low-cost Qwen-Omni speech-to-speech with delegate tool calling and transcripts",
		descriptionZH: "低成本 Qwen-Omni 语音对话，支持 delegate 工具委派与双向转录",
	},
	{
		id:            "qwen/qwen-audio-3.1-realtime-plus",
		recommended:   false,
		descriptionEN: "Qwen Audio 3.1 Realtime Plus (no caller transcript during alpha)",
		descriptionZH: "Qwen Audio 3.1 Realtime Plus（Alpha 期间无用户侧文字转录）",
	},
	{
		id:            "qwen/qwen-audio-3.1-realtime-flash",
		recommended:   false,
		descriptionEN: "Qwen Audio 3.1 Realtime Flash (no caller transcript during alpha)",
		descriptionZH: "Qwen Audio 3.1 Realtime Flash（Alpha 期间无用户侧文字转录）",
	},
	{
		id:            "google/gemini-4-live",
		recommended:   false,
		descriptionEN: "Gemini 4 Live speech-to-speech with delegate tool calling and transcripts",
		descriptionZH: "Gemini 4 Live 语音对话，支持 delegate 工具委派与双向转录",
	},
	{
		id:            "google/gemini-live-1",
		recommended:   false,
		descriptionEN: "Gemini Live 1 speech-to-speech with delegate tool calling and transcripts",
		descriptionZH: "Gemini Live 1 语音对话，支持 delegate 工具委派与双向转录",
	},
	{
		id:            "microsoft/realtime-flash-1",
		recommended:   false,
		descriptionEN: "Low-latency Azure Voice Live (no caller transcript during alpha)",
		descriptionZH: "低延迟 Azure Voice Live（Alpha 期间无用户侧文字转录）",
	},
	{
		id:            "fish-audio/realtime-1-mini",
		recommended:   false,
		descriptionEN: "Fish Audio Realtime-1 Mini (no caller transcript during alpha)",
		descriptionZH: "Fish Audio Realtime-1 Mini（Alpha 期间无用户侧文字转录）",
	},
}

// GetLocalizedOpenRouterRealtimeModels returns curated conversational realtime
// models for OpenRouter with localized capability and alpha-limitation notes.
func GetLocalizedOpenRouterRealtimeModels(locale string) []LocalizedModelInfo {
	zh := normalizeResponseLocale(locale) == localeSimplifiedChinese
	out := make([]LocalizedModelInfo, 0, len(openRouterRealtimeRecommendations))
	for _, entry := range openRouterRealtimeRecommendations {
		desc := entry.descriptionEN
		if zh {
			desc = entry.descriptionZH
		}
		out = append(out, LocalizedModelInfo{
			ID:          entry.id,
			Description: desc,
			Recommended: entry.recommended,
		})
	}
	return out
}

type openRouterRealtimeCatalogResponse struct {
	Data []openRouterRealtimeCatalogEntry `json:"data"`
}

type openRouterRealtimeCatalogEntry struct {
	ID               string          `json:"id"`
	Name             string          `json:"name"`
	OutputModalities json.RawMessage `json:"output_modalities"`
	Endpoints        []struct {
		Protocol    string `json:"protocol"`
		EventSchema string `json:"event_schema"`
	} `json:"endpoints"`
}

func (e openRouterRealtimeCatalogEntry) supportsConversationalAudio() bool {
	id := strings.TrimSpace(e.ID)
	if id == "" {
		return false
	}
	if _, unsupported := realtimevoice.IsOpenRouterUnsupportedRealtimeModel(id); unsupported {
		return false
	}
	if !openRouterModalitiesIncludeAudio(e.OutputModalities) {
		return false
	}
	if len(e.Endpoints) == 0 {
		return true
	}
	if realtimevoice.IsOpenRouterGPTLiveModel(id) {
		return true
	}
	return slices.ContainsFunc(e.Endpoints, func(ep struct {
		Protocol    string `json:"protocol"`
		EventSchema string `json:"event_schema"`
	}) bool {
		schema := strings.ToLower(strings.TrimSpace(ep.EventSchema))
		protocol := strings.ToLower(strings.TrimSpace(ep.Protocol))
		return schema == "openai_realtime" || protocol == "gpt_live" || protocol == "openai_realtime"
	})
}

func openRouterModalitiesIncludeAudio(raw json.RawMessage) bool {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "null" {
		return true
	}
	var objects []struct {
		Type string `json:"type"`
	}
	if json.Unmarshal(raw, &objects) == nil && len(objects) > 0 {
		hasTyped := false
		for _, item := range objects {
			if item.Type != "" {
				hasTyped = true
			}
			if strings.EqualFold(strings.TrimSpace(item.Type), "audio") {
				return true
			}
		}
		if hasTyped {
			return false
		}
	}
	var names []string
	if json.Unmarshal(raw, &names) == nil {
		if len(names) == 0 {
			return true
		}
		return slices.ContainsFunc(names, func(name string) bool {
			return strings.EqualFold(strings.TrimSpace(name), "audio")
		})
	}
	return true
}

// ListOpenRouterRealtimeModels fetches conversational realtime voice models
// available to the configured OpenRouter API key.
func ListOpenRouterRealtimeModels(ctx context.Context, client *http.Client, provider VoiceModelProvider, saved bool) ([]LocalizedModelInfo, ModelCatalogStatus) {
	if normalizeVoiceModelProviderType(provider.Type) != realtimevoice.ProviderOpenRouter {
		return nil, ModelCatalogManual
	}
	key := strings.TrimSpace(provider.APIKey)
	if saved {
		key = strings.TrimSpace(resolveProviderAPIKey(provider.APIKey))
	}
	if key == "" {
		return nil, ModelCatalogMissingKey
	}
	if client == nil {
		client = http.DefaultClient
	}
	httpClient := *client
	httpClient.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, OpenRouterRealtimeModelsURL, nil)
	if err != nil {
		return nil, ModelCatalogOffline
	}
	openrouterapp.SetHeaders(req.Header)
	req.Header.Set("Authorization", "Bearer "+key)

	resp, err := httpClient.Do(req)
	if err != nil {
		return nil, ModelCatalogOffline
	}
	defer resp.Body.Close()

	switch resp.StatusCode {
	case http.StatusUnauthorized:
		return nil, ModelCatalogRejected
	case http.StatusForbidden:
		return nil, ModelCatalogForbidden
	case http.StatusOK:
	default:
		return nil, ModelCatalogOffline
	}

	var catalog openRouterRealtimeCatalogResponse
	if err := json.NewDecoder(io.LimitReader(resp.Body, 4<<20)).Decode(&catalog); err != nil {
		return nil, ModelCatalogOffline
	}
	models := make([]LocalizedModelInfo, 0, len(catalog.Data))
	seen := make(map[string]bool, len(catalog.Data))
	for _, entry := range catalog.Data {
		id := strings.TrimSpace(entry.ID)
		if seen[id] || !entry.supportsConversationalAudio() {
			continue
		}
		seen[id] = true
		desc := strings.TrimSpace(entry.Name)
		if desc == id {
			desc = ""
		}
		models = append(models, LocalizedModelInfo{
			ID:          id,
			Description: desc,
		})
	}
	return models, ModelCatalogAvailable
}
