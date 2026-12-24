package agent

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/tmc/langchaingo/llms"
)

const (
	CodexProvider = "openai-codex"
	codexBaseURL  = "https://chatgpt.com/backend-api/codex"
	codexAuthURL  = "https://auth.openai.com"
	// Public client identifier used by Codex device authorization (as in Pi).
	codexClientID = "app_EMoamEEZ73f0CkXaXp7hrann"
)

const CodexUnsupportedRegion = "unsupported_country_region_territory"

var ErrCodexUnsupportedRegion = errors.New("OpenAI does not support sign-in from the device's network region")

// Only match known codes. Upstream messages and bodies may contain credentials.
func codexAuthErrorCode(body io.Reader) string {
	var failure struct {
		Error struct{ Code string }
	}
	if json.NewDecoder(io.LimitReader(body, 64<<10)).Decode(&failure) != nil {
		return ""
	}
	return failure.Error.Code
}

type codexAccount struct {
	path   string
	record string
}

func (p ModelProvider) UsesCodexLogin() bool {
	return normalizedProviderName(p.Type) == CodexProvider
}

func hasCodexProvider(providers map[string]ModelProvider) bool {
	for _, provider := range providers {
		if provider.UsesCodexLogin() {
			return true
		}
	}
	return false
}

type codexToken struct {
	Access  string    `json:"access_token"`
	Refresh string    `json:"refresh_token"`
	Expires time.Time `json:"expires"`
}

// The token comes from the fixed TLS token endpoint. Read its routing claim;
// this is not used to authenticate an incoming request.
func (t codexToken) accountID() string {
	parts := strings.Split(t.Access, ".")
	if len(parts) != 3 {
		return ""
	}
	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	var claims struct {
		Auth struct {
			AccountID string `json:"chatgpt_account_id"`
		} `json:"https://api.openai.com/auth"`
	}
	if err != nil || json.Unmarshal(payload, &claims) != nil {
		return ""
	}
	return claims.Auth.AccountID
}

func noCodexRedirect(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }

func postCodexAuth(ctx context.Context, transport http.RoundTripper, path, contentType string, body io.Reader) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, codexAuthURL+path, body)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", contentType)
	client := http.Client{Transport: transport, CheckRedirect: noCodexRedirect, Timeout: 15 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return nil, errors.New("cannot reach OpenAI sign-in service")
	}
	return resp, nil
}

func exchangeCodexToken(ctx context.Context, transport http.RoundTripper, form url.Values) (codexToken, error) {
	form.Set("client_id", codexClientID)
	resp, err := postCodexAuth(ctx, transport, "/oauth/token", "application/x-www-form-urlencoded", strings.NewReader(form.Encode()))
	if err != nil {
		return codexToken{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		if codexAuthErrorCode(resp.Body) == CodexUnsupportedRegion {
			return codexToken{}, ErrCodexUnsupportedRegion
		}
		return codexToken{}, fmt.Errorf("OpenAI token exchange failed (%d); sign in again", resp.StatusCode)
	}
	var result struct {
		Access  string `json:"access_token"`
		Refresh string `json:"refresh_token"`
		Seconds int    `json:"expires_in"`
	}
	if json.NewDecoder(io.LimitReader(resp.Body, 64<<10)).Decode(&result) != nil || result.Seconds <= 0 {
		return codexToken{}, errors.New("invalid OpenAI token response")
	}
	token := codexToken{
		Access: result.Access, Refresh: firstNonEmpty(result.Refresh, form.Get("refresh_token")),
		Expires: time.Now().Add(time.Duration(result.Seconds) * time.Second),
	}
	if token.Refresh == "" || token.accountID() == "" {
		return codexToken{}, errors.New("missing ChatGPT account or refresh token")
	}
	return token, nil
}

// Keep rotating credentials outside TOML, config exports and revision tracking.
func codexPath(configPath string) string {
	if target, err := filepath.EvalSymlinks(configPath); err == nil {
		configPath = target
	}
	return configPath + ".codex.json"
}

func readCodexTokens(path string) (map[string]codexToken, error) {
	tokens := make(map[string]codexToken)
	data, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return tokens, nil
	}
	if err != nil || json.Unmarshal(data, &tokens) != nil || tokens == nil {
		return nil, errors.New("cannot read GPT subscription credentials")
	}
	return tokens, nil
}

// The daemon, Config Web and config-test are separate processes. A refresh
// token may be single-use, so re-read and rotate it under the same lock.
func updateCodexTokens(path string, edit func(map[string]codexToken) (bool, error)) error {
	lock := FileLock{path: path + ".lock"}
	if err := lock.Lock(20 * time.Second); err != nil {
		return err
	}
	defer lock.Unlock()
	// A handoff reset must also remove unreadable or damaged credentials.
	if edit == nil {
		return os.Remove(path)
	}
	tokens, err := readCodexTokens(path)
	if err != nil {
		return err
	}
	if changed, err := edit(tokens); err != nil || !changed {
		return err
	}
	if len(tokens) == 0 {
		return os.Remove(path)
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), filepath.Base(path)+".*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	err = json.NewEncoder(tmp).Encode(tokens)
	if err == nil {
		err = tmp.Sync()
	}
	if closeErr := tmp.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}

func HasCodexLogin(configPath, record string) bool {
	tokens, _ := readCodexTokens(codexPath(configPath))
	return tokens[record].Refresh != ""
}

func PruneCodexLogins(configPath string, providers map[string]ModelProvider) error {
	path := codexPath(configPath)
	if _, err := os.Stat(path); os.IsNotExist(err) {
		return nil
	}
	if !hasCodexProvider(providers) {
		return updateCodexTokens(path, nil)
	}
	return updateCodexTokens(path, func(tokens map[string]codexToken) (bool, error) {
		before := len(tokens)
		maps.DeleteFunc(tokens, func(name string, _ codexToken) bool {
			return !providers[name].UsesCodexLogin()
		})
		return len(tokens) != before, nil
	})
}

type codexTransport struct {
	account codexAccount
	base    http.RoundTripper
}

func (t codexTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.URL.String() != codexBaseURL+"/responses" {
		return nil, errors.New("unexpected GPT subscription endpoint")
	}
	var token codexToken
	err := updateCodexTokens(t.account.path, func(tokens map[string]codexToken) (bool, error) {
		token = tokens[t.account.record]
		if token.Refresh == "" || token.accountID() == "" {
			return false, errors.New("sign in to GPT Subscription in Config Web")
		}
		if time.Until(token.Expires) > time.Minute {
			return false, nil
		}
		// Do not replay a rotating refresh token through the model retry loop.
		auth := t.base
		if retry, ok := auth.(*retryTransport); ok {
			auth = retry.wrapped
		}
		fresh, err := exchangeCodexToken(req.Context(), auth, url.Values{
			"grant_type": {"refresh_token"}, "refresh_token": {token.Refresh},
		})
		if err != nil {
			return false, err
		}
		token = fresh
		tokens[t.account.record] = fresh
		return true, nil
	})
	if err != nil {
		return nil, err
	}
	out := req.Clone(req.Context())
	out.Header.Set("Authorization", "Bearer "+token.Access)
	out.Header.Set("ChatGPT-Account-ID", token.accountID())
	out.Header.Set("OpenAI-Beta", "responses=experimental")
	out.Header.Set("Originator", "aico")
	return t.base.RoundTrip(out)
}

func buildCodexModel(ctx ModelBuildContext, cfg ModelConfig) (llms.Model, error) {
	if strings.TrimSpace(cfg.APIMode) != "" && normalizeModelAPIMode(cfg.APIMode) != modelAPIModeResponses {
		return nil, errors.New("GPT Subscription requires stateless responses")
	}
	if cfg.codex.record == "" || cfg.codex.path == "" {
		return nil, errors.New("select a GPT Subscription record in Config Web")
	}
	var client http.Client
	if ctx.HTTPClient != nil {
		client = *ctx.HTTPClient
	}
	if client.Transport == nil {
		client.Transport = http.DefaultTransport
	}
	client.CheckRedirect = noCodexRedirect
	client.Transport = codexTransport{cfg.codex, client.Transport}
	return newResponsesModel(codexBaseURL, cfg.Model, "", &client, responsesModelOptions{
		dialect:           responsesDialectCodex,
		rawLogger:         ctx.RawHTTPLogger,
		reasoningEffort:   cfg.ReasoningEffort,
		ignoreTemperature: true,
		include:           []string{"reasoning.encrypted_content"},
	}), nil
}
