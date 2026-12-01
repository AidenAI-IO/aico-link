package configweb

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
)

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
					`{"data":[{"id":"provider-inventory-only"},{"id":"gpt-6.1-terra"},{"id":"text-embedding-3-small"}]}`,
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
				if len(models) != 2 || models[0].(map[string]any)["recommended"] != true ||
					models[1].(map[string]any)["id"] != "provider-inventory-only" ||
					models[1].(map[string]any)["recommended"] != false {
					t.Fatalf("expected filtered provider inventory: %s", resp.Body)
				}
			case "fallback":
				if test.name == "no recommendations" {
					if len(models) != 0 {
						t.Fatalf("catalog added a nonrecommended default: %s", resp.Body)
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
	for _, test := range []struct{ name, provider, body, endpoint, key, response, model string }{
		{"public", "openrouter", "", "https://openrouter.ai/api/v1/models", "",
			`{"data":[{"id":"example/remote-model"}]}`, "example/remote-model"},
		{"account", "openrouter", `,"api_key":"draft-key"`, "https://openrouter.ai/api/v1/models/user", "Bearer draft-key",
			`{"data":[{"id":"example/account-model"}]}`, "example/account-model"},
		{"Ollama", "ollama", `,"base_url":"http://ollama.local:11434"`, "http://ollama.local:11434/api/tags", "",
			`{"models":[{"name":"local-model:8b"}]}`, "local-model:8b"},
	} {
		t.Run(test.name, func(t *testing.T) {
			server, err := NewServer(testOptions(t))
			if err != nil {
				t.Fatal(err)
			}
			server.mainModelsClient = &http.Client{Transport: decisionCatalogTransport(func(req *http.Request) (*http.Response, error) {
				if req.URL.String() != test.endpoint || req.Header.Get("Authorization") != test.key {
					t.Fatalf("unexpected upstream request: %s", req.URL)
				}
				return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(test.response))}, nil
			})}
			resp := httptest.NewRecorder()
			body := fmt.Sprintf(`{"provider":%q%s}`, test.provider, test.body)
			server.APIHandler().ServeHTTP(resp, httptest.NewRequest(http.MethodPost, "/api/models", strings.NewReader(body)))
			if resp.Code != http.StatusOK || !strings.Contains(resp.Body.String(), test.model) ||
				decodeJSON(t, resp)["source"] != "provider" {
				t.Fatalf("status=%d body=%s", resp.Code, resp.Body)
			}
		})
	}
}
