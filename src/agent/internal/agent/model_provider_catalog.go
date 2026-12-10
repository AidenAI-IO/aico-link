package agent

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"

	"aico-agent/internal/agent/workshop"
)

// SavedModelCatalogProvider resolves a named record without borrowing credentials
// from another account of the same provider type.
func (c Config) SavedModelCatalogProvider(provider, recordName string) (ModelProvider, bool) {
	if recordName != "" {
		record, ok := c.ModelProviders[recordName]
		if !ok || normalizedProviderName(record.Type) != provider {
			return ModelProvider{}, false
		}
		record.Type = provider
		return record, true
	}
	if record, ok := c.ModelProviders[provider]; ok && normalizedProviderName(record.Type) == provider {
		return record, true
	}
	if c.Model.Provider == provider {
		return ModelProvider{Type: provider, APIKey: c.Model.APIKey, BaseURL: c.Model.BaseURL}, true
	}
	return ModelProvider{Type: provider}, true
}

type ModelCatalogStatus string

const (
	ModelCatalogAvailable  ModelCatalogStatus = ""
	ModelCatalogMissingKey ModelCatalogStatus = "missing_key"
	ModelCatalogRejected   ModelCatalogStatus = "auth_failed"
	ModelCatalogForbidden  ModelCatalogStatus = "access_denied"
	ModelCatalogOffline    ModelCatalogStatus = "unavailable"
	ModelCatalogManual     ModelCatalogStatus = "manual"
)

// manualModelCatalog identifies the custom OpenAI/Anthropic relay records.
func manualModelCatalog(provider ModelProvider) bool {
	base := strings.TrimRight(strings.TrimSpace(provider.BaseURL), "/")
	return (provider.Type == "openai" || provider.Type == "anthropic") &&
		base != "" && base != modelAPIEndpoint(provider.Type, "")
}

type providerCatalogPage struct {
	Data          []providerModelEntry `json:"data"`
	Models        []providerModelEntry `json:"models"`
	HasMore       bool                 `json:"has_more"`
	LastID        string               `json:"last_id"`
	NextPageToken string               `json:"nextPageToken"`
}

type providerModelEntry struct {
	ID                   string   `json:"id"`
	Name                 string   `json:"name"`
	DisplayName          string   `json:"displayName"`
	AnthropicDisplayName string   `json:"display_name"`
	Methods              []string `json:"supportedGenerationMethods"`
	Endpoints            []string `json:"endpoints"`
	SupportedParams      []string `json:"supported_parameters"`
	Architecture         struct {
		InputModalities  []string `json:"input_modalities"`
		OutputModalities []string `json:"output_modalities"`
	} `json:"architecture"`
}

const openRouterChatEndpoint = "/api/v1/chat/completions"

// ListProviderModels returns inventory from the selected provider. Status
// values never include upstream bodies, URLs, or credentials.
func ListProviderModels(ctx context.Context, client *http.Client, provider ModelProvider, saved bool) ([]LocalizedModelInfo, ModelCatalogStatus) {
	kind := normalizedProviderName(provider.Type)
	provider.Type = kind
	if manualModelCatalog(provider) {
		return nil, ModelCatalogManual
	}
	baseURL := provider.BaseURL
	switch kind {
	case "openai", "anthropic", "openrouter", "kimi", "kimi-cn", "volcengine", "deepseek", workshop.Provider:
		baseURL = ""
	case "gemini", "ollama":
	default:
		return nil, ModelCatalogManual
	}
	key := strings.TrimSpace(provider.APIKey)
	anthropicBearer := false
	if saved {
		if kind == "anthropic" {
			key, anthropicBearer = resolveAnthropicToken(provider.APIKey)
		} else {
			key = strings.TrimSpace(resolveProviderAPIKey(provider.APIKey))
		}
	}
	if key == "" && kind != "openrouter" && kind != "ollama" {
		return nil, ModelCatalogMissingKey
	}
	endpoint, err := url.Parse(modelAPIEndpoint(kind, baseURL))
	if err != nil || endpoint.Hostname() == "" || endpoint.User != nil || endpoint.RawQuery != "" ||
		endpoint.Fragment != "" || (endpoint.Scheme != "http" && endpoint.Scheme != "https") {
		return nil, ModelCatalogOffline
	}
	// Make redirect behavior independent of the caller's HTTP transport. In
	// particular, Go's default redirect policy can forward custom key headers.
	httpClient := *client
	httpClient.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	listURL := endpoint.JoinPath("models")
	switch {
	case kind == "openrouter":
		query := url.Values{"output_modalities": {"text"}}
		if key == "" {
			query.Set("input_modalities", "text,image")
			query.Set("supported_parameters", "tools")
			query.Set("endpoints", openRouterChatEndpoint)
		} else {
			listURL = listURL.JoinPath("user")
		}
		listURL.RawQuery = query.Encode()
	case kind == "ollama":
		listURL = endpoint.JoinPath("api", "tags")
	}
	var workshopModels map[string]bool
	if kind == workshop.Provider {
		workshopModels = make(map[string]bool)
		for _, model := range GetDisplayModelsForProvider(kind) {
			workshopModels[model.ID] = true
		}
	}
	models := make([]LocalizedModelInfo, 0)
	seen := make(map[string]bool)
	for range 100 {
		var page providerCatalogPage
		if status := readProviderCatalog(ctx, &httpClient, listURL, kind, key, anthropicBearer, &page); status != ModelCatalogAvailable {
			return nil, status
		}
		entries := page.Data
		if kind == "gemini" || kind == "ollama" {
			entries = page.Models
		}
		if entries == nil {
			return nil, ModelCatalogOffline
		}
		for _, entry := range entries {
			id := strings.TrimSpace(entry.ID)
			if kind == "gemini" {
				id = strings.TrimPrefix(strings.TrimSpace(entry.Name), "models/")
			} else if kind == "ollama" {
				id = strings.TrimSpace(entry.Name)
			}
			if seen[id] || !isMainModelCandidate(id, entry) ||
				(workshopModels != nil && !workshopModels[id]) ||
				(kind == "openrouter" && !entry.supportsOpenRouterMainModel()) {
				continue
			}
			seen[id] = true
			description := entry.DisplayName
			if kind == "anthropic" {
				description = entry.AnthropicDisplayName
			}
			models = append(models, LocalizedModelInfo{
				ID: id, Description: description, Spec: catalogModelSpec(kind, id),
			})
		}
		param, cursor := "", ""
		switch {
		case kind == "anthropic" && page.HasMore:
			param, cursor = "after_id", page.LastID
		case kind == "gemini" && page.NextPageToken != "":
			param, cursor = "pageToken", page.NextPageToken
		default:
			return models, ModelCatalogAvailable
		}
		query := listURL.Query()
		if cursor == "" || cursor == query.Get(param) {
			break
		}
		query.Set(param, cursor)
		listURL.RawQuery = query.Encode()
	}
	return nil, ModelCatalogOffline
}

func readProviderCatalog(ctx context.Context, client *http.Client, endpoint *url.URL, kind, key string, anthropicBearer bool, page *providerCatalogPage) ModelCatalogStatus {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint.String(), nil)
	if err != nil {
		return ModelCatalogOffline
	}
	switch kind {
	case "anthropic":
		req.Header.Set("anthropic-version", anthropicAPIVersion)
		if anthropicBearer {
			req.Header.Set("Authorization", "Bearer "+key)
		} else {
			req.Header.Set("x-api-key", key)
		}
	case "gemini":
		req.Header.Set("x-goog-api-key", key)
	default:
		if key != "" {
			req.Header.Set("Authorization", "Bearer "+key)
		}
	}
	response, err := client.Do(req)
	if err != nil {
		return ModelCatalogOffline
	}
	defer response.Body.Close()
	switch response.StatusCode {
	case http.StatusUnauthorized:
		return ModelCatalogRejected
	case http.StatusForbidden:
		return ModelCatalogForbidden
	case http.StatusBadRequest:
		// Gemini documents an invalid key as 400 API_KEY_INVALID.
		if kind == "gemini" {
			var body struct {
				Error struct {
					Details []struct{ Reason string }
				}
			}
			if json.NewDecoder(io.LimitReader(response.Body, 32<<10)).Decode(&body) == nil {
				for _, detail := range body.Error.Details {
					if detail.Reason == "API_KEY_INVALID" {
						return ModelCatalogRejected
					}
				}
			}
		}
		return ModelCatalogOffline
	case http.StatusOK:
		if json.NewDecoder(io.LimitReader(response.Body, 8<<20)).Decode(page) == nil {
			return ModelCatalogAvailable
		}
	}
	return ModelCatalogOffline
}

func isMainModelCandidate(id string, entry providerModelEntry) bool {
	if id == "" || strings.HasSuffix(id, ":batch") {
		return false
	}
	modalities := entry.Architecture.OutputModalities
	if len(modalities) > 0 && !slices.Contains(modalities, "text") {
		return false
	}
	if len(entry.Methods) > 0 && !slices.Contains(entry.Methods, "generateContent") {
		return false
	}
	for _, part := range strings.FieldsFunc(strings.ToLower(id), func(r rune) bool {
		return strings.ContainsRune("/-_.:", r)
	}) {
		switch part {
		case "embedding", "embeddings", "embed", "whisper", "tts", "asr", "transcribe", "transcription",
			"moderation", "rerank", "image", "imagen", "sora", "veo", "dall", "realtime", "audio":
			return false
		}
	}
	return true
}

func (entry providerModelEntry) supportsOpenRouterMainModel() bool {
	return slices.Contains(entry.Architecture.InputModalities, "text") &&
		slices.Contains(entry.Architecture.InputModalities, "image") &&
		slices.Contains(entry.Architecture.OutputModalities, "text") &&
		slices.Contains(entry.SupportedParams, "tools") &&
		slices.Contains(entry.Endpoints, openRouterChatEndpoint)
}
