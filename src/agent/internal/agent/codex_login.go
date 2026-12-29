package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
)

// CodexLogin is held only by Config Web. Neither the device grant nor the
// authorization code and PKCE verifier are sent to the browser.
type CodexLogin struct {
	UserCode string
	Interval int
	deviceID string
	code     string
	verifier string
}

func codexDeviceRequest(ctx context.Context, transport http.RoundTripper, endpoint string, body map[string]string) (*http.Response, error) {
	data, err := json.Marshal(body)
	if err != nil {
		return nil, err
	}
	return postCodexAuth(ctx, transport, "/api/accounts/deviceauth/"+endpoint, "application/json", bytes.NewReader(data))
}

func StartCodexLogin(ctx context.Context, transport http.RoundTripper) (*CodexLogin, error) {
	resp, err := codexDeviceRequest(ctx, transport, "usercode", map[string]string{"client_id": codexClientID})
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		if codexAuthErrorCode(resp.Body) == CodexUnsupportedRegion {
			return nil, ErrCodexUnsupportedRegion
		}
		return nil, fmt.Errorf("OpenAI device login failed (%d)", resp.StatusCode)
	}
	var result struct {
		DeviceID string      `json:"device_auth_id"`
		UserCode string      `json:"user_code"`
		Interval json.Number `json:"interval"`
	}
	if json.NewDecoder(io.LimitReader(resp.Body, 64<<10)).Decode(&result) != nil {
		return nil, errors.New("invalid OpenAI device login response")
	}
	seconds, err := strconv.Atoi(result.Interval.String())
	if err != nil || seconds < 0 || seconds > 900 || result.DeviceID == "" || result.UserCode == "" {
		return nil, errors.New("invalid OpenAI device code")
	}
	return &CodexLogin{UserCode: result.UserCode, Interval: max(seconds, 1), deviceID: result.DeviceID}, nil
}

func (l *CodexLogin) Poll(ctx context.Context, transport http.RoundTripper) (bool, error) {
	if l.code != "" {
		return true, nil
	}
	resp, err := codexDeviceRequest(ctx, transport, "token", map[string]string{
		"device_auth_id": l.deviceID, "user_code": l.UserCode,
	})
	if err != nil {
		return false, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		switch codexAuthErrorCode(resp.Body) {
		case CodexUnsupportedRegion:
			return false, ErrCodexUnsupportedRegion
		case "deviceauth_authorization_pending":
			return false, nil
		case "slow_down":
			l.Interval += 5
			return false, nil
		}
		// OpenAI also uses an empty 403/404 while waiting for approval.
		if resp.StatusCode == http.StatusForbidden || resp.StatusCode == http.StatusNotFound {
			return false, nil
		}
		return false, fmt.Errorf("OpenAI device authorization failed (%d)", resp.StatusCode)
	}
	decoder := json.NewDecoder(io.LimitReader(resp.Body, 64<<10))
	var result struct {
		Code     string `json:"authorization_code"`
		Verifier string `json:"code_verifier"`
	}
	if decoder.Decode(&result) != nil || result.Code == "" || result.Verifier == "" {
		return false, errors.New("incomplete OpenAI authorization")
	}
	l.code, l.verifier = result.Code, result.Verifier
	return true, nil
}

// Finish only after the normal settings save has created the named record.
func (l *CodexLogin) Finish(ctx context.Context, transport http.RoundTripper, configPath, record string) error {
	if l.code == "" {
		return errors.New("OpenAI sign-in has not been approved")
	}
	token, err := exchangeCodexToken(ctx, transport, url.Values{
		"grant_type": {"authorization_code"}, "code": {l.code}, "code_verifier": {l.verifier},
		"redirect_uri": {codexAuthURL + "/deviceauth/callback"},
	})
	if err != nil {
		return err
	}
	return updateCodexTokens(codexPath(configPath), func(tokens map[string]codexToken) (bool, error) {
		cfg, err := LoadResolvedConfigForUpdate(configPath)
		if err != nil || !cfg.ModelProviders[record].UsesCodexLogin() {
			return false, errors.New("GPT Subscription record not found")
		}
		tokens[record] = token
		return true, nil
	})
}
