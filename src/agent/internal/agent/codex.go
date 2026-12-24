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
	"runtime"
	"strings"
	"time"

	"aico-agent/internal/agent/realtimevoice"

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

type codexToken struct {
	Access  string    `json:"access_token"`
	Refresh string    `json:"refresh_token"`
	Expires time.Time `json:"expires"`
}

type codexClaims struct {
	AccountID string `json:"chatgpt_account_id"`
	Plan      string `json:"chatgpt_plan_type"`
}

// The token comes from the fixed TLS token endpoint. These claims are not
// used to authenticate an incoming request; ChatGPT checks service access.
func (t codexToken) claims() codexClaims {
	parts := strings.Split(t.Access, ".")
	if len(parts) != 3 {
		return codexClaims{}
	}
	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	var claims struct {
		Auth codexClaims `json:"https://api.openai.com/auth"`
	}
	if err != nil || json.Unmarshal(payload, &claims) != nil {
		return codexClaims{}
	}
	return claims.Auth
}

func (t codexToken) accountID() string { return t.claims().AccountID }

func (t codexToken) checkSkydive() error {
	claims := t.claims()
	if t.Refresh == "" || claims.AccountID == "" {
		return errors.New("sign in to GPT Subscription in Config Web to use Skydive")
	}
	// Match Codex's KnownPlan claim values. Do not assume that an unknown
	// tier (or a token with no plan claim) represents a subscription.
	switch strings.ToLower(claims.Plan) {
	case "go", "plus", "pro", "prolite", "promax", "team", "business",
		"self_serve_business_prolite", "self_serve_business_usage_based",
		"enterprise", "ent26", "hc", "hc_consumption", "law", "finserv",
		"enterprise_cbp_automation", "enterprise_cbp_usage_based",
		"edu", "education", "edu_plus", "edu_pro", "sci", "sci_plus":
		return nil
	}
	return errors.New("Skydive requires a paid ChatGPT subscription; check your plan and sign in again")
}

// ValidateSkydiveLogin uses the real config path, not the temporary TOML
// candidate. Refresh and verify the account again when signaling.
func (c Config) ValidateSkydiveLogin(configPath string, renames map[string]string) error {
	if c.InputModeOrDefault() != "skydive" {
		return nil
	}
	record := strings.TrimSpace(c.Model.Provider)
	if previous := renames[record]; previous != "" {
		record = previous
	}
	tokens, err := readCodexTokens(codexPath(configPath))
	if err != nil {
		return err
	}
	if err := tokens[record].checkSkydive(); err != nil {
		return fmt.Errorf("input_mode=skydive: %w", err)
	}
	return nil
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
func withCodexLock(path string, run func() error) error {
	lock := FileLock{path: path + ".lock"}
	if err := lock.Lock(20 * time.Second); err != nil {
		return err
	}
	defer lock.Unlock()
	return run()
}

func updateCodexTokens(path string, edit func(map[string]codexToken) (bool, error)) error {
	return withCodexLock(path, func() error {
		tokens, err := readCodexTokens(path)
		if err != nil {
			return err
		}
		if changed, err := edit(tokens); err != nil || !changed {
			return err
		}
		return writeCodexTokens(path, tokens)
	})
}

func writeCodexTokens(path string, tokens map[string]codexToken) error {
	if len(tokens) == 0 {
		if err := os.Remove(path); !os.IsNotExist(err) {
			return err
		}
		return nil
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

// CodexLoginStatus checks both capabilities against the same stored token.
// An ordinary Codex login does not imply a paid Skydive subscription.
func CodexLoginStatus(configPath, record string) (connected, skydiveEligible bool) {
	tokens, _ := readCodexTokens(codexPath(configPath))
	token := tokens[record]
	return token.Refresh != "", token.checkSkydive() == nil
}

func HasCodexLogin(configPath, record string) bool {
	connected, _ := CodexLoginStatus(configPath, record)
	return connected
}

// ClearCodexLogins also removes unreadable or damaged credentials during handoff.
func ClearCodexLogins(configPath string) error {
	path := codexPath(configPath)
	if _, err := os.Stat(path); os.IsNotExist(err) {
		return nil
	}
	return withCodexLock(path, func() error { return writeCodexTokens(path, nil) })
}

// CommitWithCodexLogins keeps sign-in and refresh from racing provider removal
// or rename. A failed credential write leaves the old config available for retry.
// Renames have already been validated and map new record names to old ones.
func CommitWithCodexLogins(configPath string, current, next map[string]ModelProvider, renames map[string]string, commit func() error) error {
	removed := func(before, after map[string]ModelProvider) bool {
		for name, provider := range before {
			if provider.UsesCodexLogin() && !after[name].UsesCodexLogin() {
				return true
			}
		}
		return false
	}
	if !removed(current, next) && !removed(next, current) {
		return commit()
	}
	path := codexPath(configPath)
	return withCodexLock(path, func() error {
		old, err := readCodexTokens(path)
		if err != nil {
			return err
		}
		kept := make(map[string]codexToken)
		for name, provider := range next {
			source := firstNonEmpty(renames[name], name)
			if token, ok := old[source]; ok && provider.UsesCodexLogin() && current[source].UsesCodexLogin() {
				kept[name] = token
			}
		}
		if maps.Equal(old, kept) {
			return commit()
		}
		if err := writeCodexTokens(path, kept); err != nil {
			return fmt.Errorf("update GPT subscription credentials: %w", err)
		}
		if err := commit(); err != nil {
			return errors.Join(err, writeCodexTokens(path, old))
		}
		return nil
	})
}

type codexTransport struct {
	account codexAccount
	base    http.RoundTripper
	skydive bool
}

func (c Config) SkydiveClient() (*http.Client, error) {
	account := c.Model.codex
	if c.InputModeOrDefault() != "skydive" || c.Model.Provider != CodexProvider || account.record == "" || account.path == "" {
		return nil, errors.New("select a GPT Subscription record in Config Web to use Skydive")
	}
	return &http.Client{
		Transport:     codexTransport{account: account, base: ProxyConfigFromEnvironment().Transport(), skydive: true},
		CheckRedirect: noCodexRedirect,
	}, nil
}

func (t codexTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	endpoint := codexBaseURL + "/responses"
	if t.skydive {
		endpoint = realtimevoice.SkydiveEndpoint
	}
	if req.URL.String() != endpoint {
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
		if err := req.Context().Err(); err != nil {
			return false, err
		}
		// Once started, finish persisting a single-use rotation even if the
		// model call is interrupted. The auth client has its own timeout.
		fresh, err := exchangeCodexToken(context.WithoutCancel(req.Context()), auth, url.Values{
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
	if err := req.Context().Err(); err != nil {
		return nil, err
	}
	out := req.Clone(req.Context())
	out.Header.Set("Authorization", "Bearer "+token.Access)
	out.Header.Set("ChatGPT-Account-ID", token.accountID())
	if t.skydive {
		if err := token.checkSkydive(); err != nil {
			return nil, err
		}
		// Advertise our event protocol, not an official desktop app version.
		out.Header.Set("User-Agent", fmt.Sprintf("Aico/%s (%s) SkydiveEvents/1", AgentBuildVersion(), runtime.GOOS))
		out.Header.Set("Accept", "application/json")
	} else {
		out.Header.Set("OpenAI-Beta", "responses=experimental")
		out.Header.Set("Originator", "aico")
	}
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
	client.Transport = codexTransport{account: cfg.codex, base: client.Transport}
	return newResponsesModel(codexBaseURL, cfg.Model, "", &client, responsesModelOptions{
		dialect:           responsesDialectCodex,
		rawLogger:         ctx.RawHTTPLogger,
		reasoningEffort:   cfg.ReasoningEffort,
		ignoreTemperature: true,
		include:           []string{"reasoning.encrypted_content"},
	}), nil
}
