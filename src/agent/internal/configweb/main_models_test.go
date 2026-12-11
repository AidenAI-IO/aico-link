package configweb

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"aico-agent/internal/agent"
	"aico-agent/internal/agent/workshop"
)

func TestWorkshopModelCatalogIntersectsGatewayInventory(t *testing.T) {
	server, err := NewServer(testOptions(t))
	if err != nil {
		t.Fatal(err)
	}
	server.mainModelsClient = &http.Client{Transport: decisionCatalogTransport(func(req *http.Request) (*http.Response, error) {
		if req.URL.String() != workshop.BaseURL+"/models" ||
			req.Header.Get("Authorization") != "Bearer workshop-key" {
			t.Fatal("catalog request did not use the workshop endpoint and draft key")
		}
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(
			`{"data":[{"id":"google/gemini-3.8-flash"},{"id":"openai/whisper-large-v3"},{"id":"unlisted/text-model"}]}`,
		))}, nil
	})}
	resp := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/api/models",
		strings.NewReader(`{"provider":"aico","api_key":"workshop-key"}`))
	server.APIHandler().ServeHTTP(resp, req)
	if resp.Code != http.StatusOK {
		t.Fatalf("status = %d, response = %s", resp.Code, resp.Body)
	}
	var result struct {
		Default string
		Source  string
		Models  []agent.LocalizedModelInfo
	}
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		t.Fatal(err)
	}
	if result.Default != workshop.Main || result.Source != "provider" ||
		len(result.Models) != 1 || result.Models[0].ID != workshop.Main {
		t.Fatalf("unexpected workshop catalog: %+v", result)
	}
}

func TestMainModelCatalogUsesSelectedRecordAndFallsBack(t *testing.T) {
	options := testOptions(t)
	server, err := NewServer(options)
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("AICO_TEST_SECOND_KEY", "second-key")
	config := `
[model_settings.model]
provider = "first"
model = "saved-id"

[model_settings.providers.first]
type = "openai"
api_key = "first-key"

[model_settings.providers.second]
type = "openai"
api_key = "$AICO_TEST_SECOND_KEY"

[model_settings.providers.relay]
type = "openai"
base_url = "https://relay.example/v1"
api_key = "relay-key"
`
	if err := os.WriteFile(options.AgentConfigPath, []byte(config), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		name, method, query, body, upstreamKey string
		upstreamCode                           int
		source, status                         string
	}{
		{"saved account", "GET", "provider=openai&record=second", "", "Bearer second-key", 200, "provider", ""},
		{"new key", "POST", "", `{"provider":"openai","api_key":"draft-key"}`, "Bearer draft-key", 200, "provider", ""},
		{"rejected", "POST", "", `{"provider":"openai","api_key":"bad-key"}`, "Bearer bad-key", 401, "fallback", "auth_failed"},
		{"unreachable", "GET", "provider=openai&record=first", "", "Bearer first-key", 0, "fallback", "unavailable"},
		{"missing key", "POST", "", `{"provider":"openai"}`, "", 0, "fallback", "missing_key"},
		{"no recommendations", "POST", "", `{"provider":"kimi"}`, "", 0, "fallback", "missing_key"},
		{"wrong record type", "GET", "provider=gemini&record=second", "", "", 0, "fallback", "unavailable"},
		{"manual relay", "GET", "provider=openai&record=relay", "", "", 0, "manual", "manual"},
	} {
		t.Run(test.name, func(t *testing.T) {
			called := false
			server.mainModelsClient = &http.Client{Transport: decisionCatalogTransport(func(req *http.Request) (*http.Response, error) {
				called = true
				if req.URL.String() != "https://api.openai.com/v1/models" || req.Header.Get("Authorization") != test.upstreamKey {
					t.Fatalf("unexpected upstream request %s, authorization %q", req.URL, req.Header.Get("Authorization"))
				}
				if test.upstreamCode == 0 {
					return nil, context.DeadlineExceeded
				}
				return &http.Response{StatusCode: test.upstreamCode, Body: io.NopCloser(strings.NewReader(
					`{"data":[{"id":"provider-inventory-only"},{"id":"gpt-4o"},{"id":"gpt-6.1-terra"},{"id":"text-embedding-3-small"}]}`,
				))}, nil
			})}
			resp := httptest.NewRecorder()
			server.APIHandler().ServeHTTP(resp, httptest.NewRequest(test.method, "/api/models?"+test.query, strings.NewReader(test.body)))
			if resp.Code != http.StatusOK || called != (test.upstreamKey != "") {
				t.Fatalf("status=%d upstream=%t response=%s", resp.Code, called, resp.Body)
			}
			data := decodeJSON(t, resp)
			if data["source"] != test.source || (test.status != "" && data["status"] != test.status) {
				t.Fatalf("source or status mismatch: %s", resp.Body)
			}
			models, ok := data["models"].([]any)
			if !ok {
				t.Fatalf("models must be an array: %s", resp.Body)
			}
			switch test.source {
			case "provider":
				if len(models) != 3 || models[0].(map[string]any)["recommended"] != true ||
					models[1].(map[string]any)["id"] != "provider-inventory-only" ||
					models[1].(map[string]any)["recommended"] != false ||
					models[2].(map[string]any)["id"] != "gpt-4o" {
					t.Fatalf("expected filtered provider inventory: %s", resp.Body)
				}
				if models[2].(map[string]any)["spec"] == nil || models[1].(map[string]any)["spec"] != nil {
					t.Fatalf("expected registry capabilities only for known models: %s", resp.Body)
				}
			case "fallback":
				if test.name == "no recommendations" {
					if len(models) != 0 || data["default"] != agent.GetDefaultModelForProvider("kimi") {
						t.Fatalf("expected separate default and no recommended models: %s", resp.Body)
					}
					return
				}
				if len(models) == 0 {
					t.Fatal("missing recommendations")
				}
				for _, item := range models {
					if item.(map[string]any)["recommended"] != true {
						t.Fatalf("fallback contains nonrecommended model: %v", item)
					}
				}
			case "manual":
				if len(models) != 0 {
					t.Fatalf("manual relay received suggestions: %s", resp.Body)
				}
			}
		})
	}
}

func TestMainModelCatalogOpenRouterAndOllama(t *testing.T) {
	const openRouterResponse = `{"data":[
		{"id":"example/agent","architecture":{"input_modalities":["text","image"],"output_modalities":["text"]},"supported_parameters":["tools"],"endpoints":["/api/v1/chat/completions"]},
		{"id":"example/text-only","architecture":{"input_modalities":["text"],"output_modalities":["text"]},"supported_parameters":["tools"],"endpoints":["/api/v1/chat/completions"]},
		{"id":"example/no-tools","architecture":{"input_modalities":["text","image"],"output_modalities":["text"]},"supported_parameters":[],"endpoints":["/api/v1/chat/completions"]},
		{"id":"example/no-chat","architecture":{"input_modalities":["text","image"],"output_modalities":["text"]},"supported_parameters":["tools"],"endpoints":["/api/v1/responses"]},
		{"id":"example/nontext-output","architecture":{"input_modalities":["text","image"],"output_modalities":["image"]},"supported_parameters":["tools"],"endpoints":["/api/v1/chat/completions"]}
	]}`
	for _, test := range []struct{ name, provider, body, endpoint, key, response, model, description string }{
		{"public", "openrouter", "", "https://openrouter.ai/api/v1/models", "",
			openRouterResponse, "example/agent", ""},
		{"account", "openrouter", `,"api_key":"draft-key"`, "https://openrouter.ai/api/v1/models/user", "Bearer draft-key",
			openRouterResponse, "example/agent", ""},
		{"Ollama", "ollama", `,"base_url":"http://ollama.local:11434"`, "http://ollama.local:11434/api/tags", "",
			`{"models":[{"name":"local-model:8b"}]}`, "local-model:8b", ""},
		{"Anthropic display name", "anthropic", `,"api_key":"draft-key"`, "https://api.anthropic.com/v1/models", "",
			`{"data":[{"id":"claude-inventory","display_name":"Claude Inventory"}]}`, "claude-inventory", "Claude Inventory"},
	} {
		t.Run(test.name, func(t *testing.T) {
			server, err := NewServer(testOptions(t))
			if err != nil {
				t.Fatal(err)
			}
			server.mainModelsClient = &http.Client{Transport: decisionCatalogTransport(func(req *http.Request) (*http.Response, error) {
				endpoint := req.URL.Scheme + "://" + req.URL.Host + req.URL.Path
				if endpoint != test.endpoint || req.Header.Get("Authorization") != test.key {
					t.Fatalf("unexpected upstream request: %s", req.URL)
				}
				query := req.URL.Query()
				if test.name == "public" && (query.Get("input_modalities") != "text,image" ||
					query.Get("supported_parameters") != "tools" || query.Get("endpoints") != "/api/v1/chat/completions") {
					t.Fatalf("public catalog request is missing capability filters: %s", req.URL)
				}
				if test.name == "account" && (query.Has("input_modalities") || query.Has("supported_parameters") || query.Has("endpoints")) {
					t.Fatalf("account catalog requested unsupported filters: %s", req.URL)
				}
				return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(test.response))}, nil
			})}
			resp := httptest.NewRecorder()
			body := fmt.Sprintf(`{"provider":%q%s}`, test.provider, test.body)
			server.APIHandler().ServeHTTP(resp, httptest.NewRequest(http.MethodPost, "/api/models", strings.NewReader(body)))
			var catalog struct {
				Source string                     `json:"source"`
				Models []agent.LocalizedModelInfo `json:"models"`
			}
			if resp.Code != http.StatusOK || json.Unmarshal(resp.Body.Bytes(), &catalog) != nil ||
				catalog.Source != "provider" || len(catalog.Models) != 1 ||
				catalog.Models[0].ID != test.model || catalog.Models[0].Description != test.description {
				t.Fatalf("status=%d body=%s", resp.Code, resp.Body)
			}
		})
	}
}

func TestMainModelSpecUsesSelectedOpenRouterRecord(t *testing.T) {
	t.Setenv("AICO_TEST_CATALOG_KEY", "account-key")
	options := testOptions(t)
	server, err := NewServer(options)
	if err != nil {
		t.Fatal(err)
	}
	// Write the config after startup so the model metadata test skips the storage poller.
	if err := os.WriteFile(options.AgentConfigPath, []byte(`
[model_settings.model]
provider = "openai"
model = "active-model"

[model_settings.providers.other]
type = "openrouter"
api_key = "$AICO_TEST_CATALOG_KEY"
base_url = "https://example.invalid/v1"
`), 0o600); err != nil {
		t.Fatal(err)
	}
	server.mainModelsClient = &http.Client{Transport: decisionCatalogTransport(func(req *http.Request) (*http.Response, error) {
		if req.URL.String() != "https://openrouter.ai/api/v1/models" || req.Header.Get("Authorization") != "Bearer account-key" {
			t.Fatalf("metadata request missed selected credentials or official endpoint: %s", req.URL)
		}
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(
			`{"data":[{"id":"example/new-model","context_length":8192,"top_provider":{"max_completion_tokens":512}}]}`,
		))}, nil
	})}
	resp := httptest.NewRecorder()
	server.APIHandler().ServeHTTP(resp, httptest.NewRequest(http.MethodGet,
		"/api/models?provider=openrouter&record=other&model=example/new-model", nil))
	var result struct {
		Spec struct {
			ContextWindow int `json:"context_window"`
			MaxOutput     int `json:"max_output"`
		} `json:"spec"`
	}
	if resp.Code != http.StatusOK || json.Unmarshal(resp.Body.Bytes(), &result) != nil ||
		result.Spec.ContextWindow != 8192 || result.Spec.MaxOutput != 512 {
		t.Fatalf("status=%d body=%s", resp.Code, resp.Body)
	}
}
