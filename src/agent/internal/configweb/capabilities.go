package configweb

import (
	"context"
	"net/http"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"aico-agent/internal/agent"
	"aico-agent/internal/agent/realtimevoice"
	"aico-agent/internal/decision"
)

const mainModelListTimeout = 5 * time.Second

func (s *Server) handleModels(w http.ResponseWriter, r *http.Request) {
	if !isSameOriginBrowserRequest(r) {
		writeJSONError(w, http.StatusForbidden, "cross-origin requests are not allowed")
		return
	}
	query := r.URL.Query()
	provider := strings.ToLower(strings.TrimSpace(query.Get("provider")))
	var draft struct {
		Provider string `json:"provider"`
		Record   string `json:"record"`
		APIKey   string `json:"api_key"`
		BaseURL  string `json:"base_url"`
	}
	if r.Method == http.MethodPost {
		if !readJSONBody(w, r, &draft) {
			return
		}
		provider = strings.ToLower(strings.TrimSpace(draft.Provider))
	}
	if provider == "" {
		writeJSONError(w, http.StatusBadRequest, "provider parameter is required")
		return
	}
	if r.Method == http.MethodGet && query.Get("output_modalities") == "decisions" {
		if provider != decision.ProviderOpenRouter {
			writeJSONError(w, http.StatusBadRequest, "decisions catalog requires provider=openrouter")
			return
		}
		client := s.decisionModelsClient
		if client == nil {
			client = &http.Client{Transport: agent.ProxyConfigFromEnvironment().Transport()}
		}
		ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
		defer cancel()
		models, err := decision.ListOpenRouterModels(ctx, client)
		if err != nil {
			writeJSONError(w, http.StatusBadGateway, "OpenRouter decision model catalog unavailable")
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"provider": provider, "models": models})
		return
	}
	if r.Method == http.MethodGet && query.Get("kind") == "realtime" {
		s.handleRealtimeModels(w, r, provider)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	runtimeConfig, configErr := agent.LoadRuntimeConfig(s.options.AgentConfigPath)
	locale := strings.TrimSpace(query.Get("locale"))
	if locale == "" {
		locale = "en-US"
		if configErr == nil {
			locale = runtimeConfig.LocaleOrDefault()
		}
	}
	connection := agent.ModelProvider{Type: provider}
	status := agent.ModelCatalogAvailable
	savedRequest := r.Method == http.MethodGet
	recordName := query.Get("record")
	if !savedRequest {
		recordName = draft.Record
	}
	if configErr == nil {
		if saved, ok := runtimeConfig.SavedModelCatalogProvider(provider, recordName); ok {
			if savedRequest || recordName != "" {
				connection = saved
			}
		} else {
			status = agent.ModelCatalogOffline
		}
	} else if recordName != "" {
		status = agent.ModelCatalogOffline
	}
	if r.Method == http.MethodPost {
		connection.APIKey = draft.APIKey
		if strings.TrimSpace(draft.BaseURL) != "" {
			if provider != "ollama" {
				writeJSONError(w, http.StatusBadRequest, "a draft base URL is only supported for Ollama")
				return
			}
			connection.BaseURL = draft.BaseURL
		}
	}
	var modelName string
	if savedRequest {
		modelName = strings.TrimSpace(query.Get("model"))
	}
	response := map[string]any{"provider": provider}
	if modelName != "" {
		spec, _ := agent.LookupModelSpec(provider, modelName)
		if configErr == nil && status != agent.ModelCatalogOffline {
			settings := runtimeConfig.Model
			if recordName != "" {
				settings = agent.ModelConfig{Provider: provider, APIKey: connection.APIKey, BaseURL: connection.BaseURL}
				// The OpenRouter transport always uses the official endpoint.
				if provider == "openrouter" {
					settings.BaseURL = ""
				}
			}
			manager := agent.NewModelManager(settings, agent.ProxyConfigFromEnvironment(),
				agent.WithProviderMetadataHTTPClient(s.mainModelsClient),
				agent.WithProviderModelMetadataCachePath(filepath.Join(filepath.Dir(s.options.AgentConfigPath), "cache", "provider_model_metadata.json")))
			ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
			spec = manager.SpecForModel(ctx, provider, modelName)
			cancel()
		}
		if spec.Provider != "" || spec.Name != "" || spec.Reasoning != nil || spec.ContextWindow > 0 || spec.MaxOutput > 0 {
			response["spec"] = spec
		}
		writeJSON(w, http.StatusOK, response)
		return
	}

	var models []agent.LocalizedModelInfo
	// Codex subscriptions don't expose the OpenAI platform's /v1/models.
	if provider == agent.CodexProvider && status == agent.ModelCatalogAvailable {
		response["models"] = agent.GetLocalizedModelsForProvider(provider, locale)
		response["default"] = agent.GetDefaultModelForProvider(provider)
		response["source"] = "local"
		writeJSON(w, http.StatusOK, response)
		return
	}
	if status == agent.ModelCatalogAvailable {
		client := s.mainModelsClient
		if client == nil {
			client = &http.Client{Transport: agent.ProxyConfigFromEnvironment().Transport()}
			defer client.CloseIdleConnections()
		}
		ctx, cancel := context.WithTimeout(r.Context(), mainModelListTimeout)
		models, status = agent.ListProviderModels(ctx, client, connection, savedRequest)
		cancel()
	}
	source := "fallback"
	if status == agent.ModelCatalogManual {
		source = "manual"
		models = []agent.LocalizedModelInfo{}
	} else {
		if defaultModel := agent.GetDefaultModelForProvider(provider); defaultModel != "" {
			response["default"] = defaultModel
		}
		local := agent.GetLocalizedModelsForProvider(provider, locale)
		recommended := slices.DeleteFunc(local, func(model agent.LocalizedModelInfo) bool {
			return !model.Recommended
		})
		if status == agent.ModelCatalogAvailable {
			source = "provider"
			markRecommendedModels(models, recommended)
		} else {
			models = recommended
		}
	}
	response["models"] = models
	response["source"] = source
	if status != agent.ModelCatalogAvailable {
		response["status"] = status
	}
	writeJSON(w, http.StatusOK, response)
}

func markRecommendedModels(models, recommended []agent.LocalizedModelInfo) {
	for i, model := range models {
		if index := slices.IndexFunc(recommended, func(entry agent.LocalizedModelInfo) bool {
			return entry.ID == model.ID
		}); index >= 0 {
			models[i].Recommended = true
			if description := recommended[index].Description; description != "" {
				models[i].Description = description
			}
		}
	}
	slices.SortStableFunc(models, func(a, b agent.LocalizedModelInfo) int {
		if a.Recommended == b.Recommended {
			return 0
		}
		if a.Recommended {
			return -1
		}
		return 1
	})
}

func (s *Server) handleRealtimeModels(w http.ResponseWriter, r *http.Request, provider string) {
	if provider != realtimevoice.ProviderOpenRouter {
		writeJSONError(w, http.StatusBadRequest, "realtime model catalog requires provider=openrouter")
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	query := r.URL.Query()
	runtimeConfig, configErr := agent.LoadRuntimeConfig(s.options.AgentConfigPath)
	if configErr != nil {
		runtimeConfig, configErr = agent.LoadResolvedConfigForUpdate(s.options.AgentConfigPath)
	}
	locale := strings.TrimSpace(query.Get("locale"))
	if locale == "" {
		locale = "en-US"
		if configErr == nil {
			locale = runtimeConfig.LocaleOrDefault()
		}
	}
	connection := agent.VoiceModelProvider{Type: provider}
	status := agent.ModelCatalogAvailable
	recordName := strings.TrimSpace(query.Get("record"))
	if configErr == nil {
		if saved, ok := runtimeConfig.SavedRealtimeCatalogProvider(provider, recordName); ok {
			connection = saved
		} else {
			status = agent.ModelCatalogOffline
		}
	} else if recordName != "" {
		status = agent.ModelCatalogOffline
	}

	var models []agent.LocalizedModelInfo
	if status == agent.ModelCatalogAvailable {
		client := s.mainModelsClient
		if client == nil {
			client = &http.Client{Transport: agent.ProxyConfigFromEnvironment().Transport()}
			defer client.CloseIdleConnections()
		}
		ctx, cancel := context.WithTimeout(r.Context(), mainModelListTimeout)
		models, status = agent.ListOpenRouterRealtimeModels(ctx, client, connection, true)
		cancel()
	}

	local := agent.GetLocalizedOpenRouterRealtimeModels(locale)
	source := "fallback"
	if status == agent.ModelCatalogAvailable {
		source = "provider"
		applyRealtimeCatalogAnnotations(models, local)
	} else {
		models = local
	}
	response := map[string]any{
		"provider": provider,
		"models":   models,
		"default":  realtimevoice.DefaultOpenRouterRealtimeModel,
		"source":   source,
	}
	if status != agent.ModelCatalogAvailable {
		response["status"] = status
	}
	writeJSON(w, http.StatusOK, response)
}

func applyRealtimeCatalogAnnotations(models, curated []agent.LocalizedModelInfo) {
	for i, model := range models {
		if index := slices.IndexFunc(curated, func(entry agent.LocalizedModelInfo) bool {
			return entry.ID == model.ID
		}); index >= 0 {
			models[i].Recommended = curated[index].Recommended
			if description := curated[index].Description; description != "" {
				models[i].Description = description
			}
		}
	}
	slices.SortStableFunc(models, func(a, b agent.LocalizedModelInfo) int {
		if a.Recommended == b.Recommended {
			return 0
		}
		if a.Recommended {
			return -1
		}
		return 1
	})
}
