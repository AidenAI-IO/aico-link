package agent

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"aico-agent/internal/agent/realtimevoice"
	"aico-agent/internal/useragent"
	"github.com/tmc/langchaingo/llms"
)

func TestUserAgentSkydiveSubscription(t *testing.T) {
	path := filepath.Join(t.TempDir(), "agent.toml")
	write := func(provider string) {
		t.Helper()
		data := `[voice_settings.mode]
input_mode = "skydive"
[voice_settings.realtime]
api_key = "unused"
endpoint = "wss://example.org"
[model_settings.model]
provider = "personal"
[model_settings.providers.personal]
type = "` + provider + `"
`
		if err := os.WriteFile(path, []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
	}
	write("openai")
	if _, err := LoadRuntimeConfig(path); err == nil {
		t.Fatal("an API-key provider must not enable Skydive")
	}
	write(CodexProvider)
	cfg, err := LoadRuntimeConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	if userAgentMode(cfg) != useragent.Skydive {
		t.Fatal("missing OAuth must not fall back to Classic or Realtime")
	}
	client, err := cfg.SkydiveClient()
	if err != nil {
		t.Fatal(err)
	}
	transport := client.Transport.(codexTransport)
	var posts int
	transport.base = roundTripFunc(func(req *http.Request) (*http.Response, error) {
		posts++
		if req.URL.String() != realtimevoice.SkydiveEndpoint || req.Header.Get("ChatGPT-Account-ID") != "personal" || !strings.HasPrefix(req.Header.Get("Authorization"), "Bearer test.") {
			t.Fatal("incorrect signaling destination or account")
		}
		if !strings.HasSuffix(req.UserAgent(), " SkydiveEvents/1") || req.Header.Get("Accept") != "application/json" || req.Header.Get("oai-client-version") != "" {
			t.Fatal("missing Skydive protocol identification or unexpected desktop version")
		}
		return &http.Response{StatusCode: 307, Header: http.Header{"Location": {"https://example.org"}}, Body: http.NoBody}, nil
	})
	client.Transport = transport
	for _, plan := range []string{"", "free", "plus"} {
		if plan != "" {
			claims := `{"https://api.openai.com/auth":{"chatgpt_account_id":"personal","chatgpt_plan_type":"` + plan + `"}}`
			access := "test." + base64.RawURLEncoding.EncodeToString([]byte(claims)) + ".signature"
			if err := writeCodexTokens(codexPath(path), map[string]codexToken{"personal": {access, "refresh", time.Now().Add(time.Hour)}}); err != nil {
				t.Fatal(err)
			}
		}
		connected, eligible := CodexLoginStatus(path, "personal")
		if connected != (plan != "") || eligible != (plan == "plus") {
			t.Fatalf("plan %q: connected=%t eligible=%t", plan, connected, eligible)
		}
		resp, err := client.Post(realtimevoice.SkydiveEndpoint, "application/json", nil)
		if plan != "plus" {
			if err == nil || posts != 0 {
				t.Fatal("missing or free login reached signaling")
			}
		} else if err != nil || resp.StatusCode != 307 || posts != 1 {
			t.Fatalf("subscription request failed or followed a redirect: %v", err)
		}
	}
}

func TestCodexRefreshAndResponses(t *testing.T) {
	path := filepath.Join(t.TempDir(), "agent.toml")
	if err := os.WriteFile(path, []byte(`
[model_settings.model]
provider = "personal"
model = "gpt-5.5"
helper_model = "gpt-5.4-mini"
[model_settings.providers.personal]
type = "openai-codex"
base_url = "https://relay.example"
`), 0600); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadRuntimeConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	helper := configuredHelper(NewModelManager(cfg.Model, ProxyConfig{}))
	if helper == nil || helper.config.codex != cfg.Model.codex {
		t.Fatal("the helper must use the same subscription record")
	}
	access := "test." + base64.RawURLEncoding.EncodeToString([]byte(`{"https://api.openai.com/auth":{"chatgpt_account_id":"personal-account"}}`)) + ".signature"
	err = updateCodexTokens(codexPath(path), func(tokens map[string]codexToken) (bool, error) {
		tokens["personal"] = codexToken{access, "expired-refresh", time.Now().Add(-time.Minute)}
		return true, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	refreshes := 0
	interrupted, cancel := context.WithCancel(context.Background())
	defer cancel()
	client := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		var body string
		switch req.URL.String() {
		case codexAuthURL + "/oauth/token":
			refreshes++
			if req.PostFormValue("refresh_token") != "expired-refresh" || req.PostFormValue("grant_type") != "refresh_token" {
				t.Fatal("incorrect refresh grant")
			}
			cancel()
			if err := req.Context().Err(); err != nil {
				return nil, err
			}
			body = fmt.Sprintf(`{"access_token":%q,"refresh_token":"rotated","expires_in":3600}`, access)
		case "https://chatgpt.com/backend-api/codex/responses":
			if req.Header.Get("Authorization") != "Bearer "+access || req.Header.Get("ChatGPT-Account-Id") != "personal-account" {
				t.Fatal("missing subscription auth headers")
			}
			var data map[string]any
			if err := json.NewDecoder(req.Body).Decode(&data); err != nil {
				t.Fatal(err)
			}
			if data["stream"] != true || data["store"] != false || data["instructions"] != "system" ||
				len(data["input"].([]any)) != 1 || data["temperature"] != nil || data["max_output_tokens"] != nil {
				t.Fatalf("invalid subscription request: %v", data)
			}
			body = "data: " + `{"type":"response.completed","response":{"status":"completed","output":[{"type":"message","content":[{"type":"output_text","text":"hello"}]}]}}` + "\n\n"
		default:
			t.Fatalf("unexpected endpoint %s", req.URL)
		}
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body))}, nil
	})}
	model, err := buildCodexModel(ModelBuildContext{HTTPClient: client}, cfg.Model)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := model.Call(interrupted, "hello"); !errors.Is(err, context.Canceled) {
		t.Fatalf("model request should still be canceled after refresh, got %v", err)
	}
	for range 2 {
		response, err := model.GenerateContent(context.Background(), []llms.MessageContent{
			llms.TextParts(llms.ChatMessageTypeSystem, "system"),
			llms.TextParts(llms.ChatMessageTypeHuman, "hello"),
		}, llms.WithMaxTokens(4), llms.WithTemperature(0.4))
		if err != nil || response.Choices[0].Content != "hello" {
			t.Fatalf("non-streaming caller failed: %v", err)
		}
	}
	tokens, err := readCodexTokens(codexPath(path))
	if err != nil || refreshes != 1 || tokens["personal"].Refresh != "rotated" {
		t.Fatal("refresh token rotation was not persisted")
	}
	if info, err := os.Stat(codexPath(path)); err != nil || info.Mode().Perm() != 0600 {
		t.Fatal("credentials must be owner-only")
	}
}

func TestCodexCredentialCommitFailure(t *testing.T) {
	path := filepath.Join(t.TempDir(), "agent.toml")
	old := map[string]ModelProvider{"personal": {Type: CodexProvider}}
	next := map[string]ModelProvider{"work": {Type: CodexProvider}}
	rename := map[string]string{"work": "personal"}
	if err := writeCodexTokens(codexPath(path), map[string]codexToken{"personal": {Refresh: "original"}}); err != nil {
		t.Fatal(err)
	}
	failed := errors.New("config rename failed")
	err := CommitWithCodexLogins(path, old, next, rename, func() error {
		if HasCodexLogin(path, "personal") || !HasCodexLogin(path, "work") {
			t.Fatal("credentials were not moved before config replacement")
		}
		return failed
	})
	if !errors.Is(err, failed) || !HasCodexLogin(path, "personal") || HasCodexLogin(path, "work") {
		t.Fatalf("failed replacement must restore the previous login: %v", err)
	}
}
