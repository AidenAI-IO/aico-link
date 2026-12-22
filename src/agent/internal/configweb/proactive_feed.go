package configweb

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

const agentProxyTimeout = 20 * time.Second

// handleProactiveFeedSources reports which phone data the user connected in
// the companion App, so the settings page offers only those sources.
func (s *Server) handleProactiveFeedSources(w http.ResponseWriter, r *http.Request) {
	status, body, err := s.agentRequest(r.Context(), http.MethodGet, "/api/phone-bridge/status")
	if err != nil {
		writeJSONError(w, http.StatusServiceUnavailable, err.Error())
		return
	}
	if status != http.StatusOK {
		writeJSONError(w, http.StatusBadGateway, fmt.Sprintf("agent phone bridge status failed (HTTP %d)", status))
		return
	}
	var payload struct {
		Companion *struct {
			Known         bool     `json:"known"`
			ConnectedApps []string `json:"connected_apps"`
		} `json:"companion"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		writeJSONError(w, http.StatusBadGateway, "agent phone bridge status returned invalid JSON")
		return
	}
	known, apps := false, []string{}
	if payload.Companion != nil {
		known = payload.Companion.Known
		if payload.Companion.ConnectedApps != nil {
			apps = payload.Companion.ConnectedApps
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"known": known, "connected_apps": apps})
}

// handleProactiveFeedClear deletes every proactive feed item.
func (s *Server) handleProactiveFeedClear(w http.ResponseWriter, r *http.Request) {
	if !isSameOriginBrowserRequest(r) {
		http.Error(w, "Forbidden", http.StatusForbidden)
		return
	}
	status, _, err := s.agentRequest(r.Context(), http.MethodDelete, "/api/feed")
	if err != nil {
		writeJSONError(w, http.StatusServiceUnavailable, err.Error())
		return
	}
	if status < 200 || status >= 300 {
		writeJSONError(w, http.StatusBadGateway, fmt.Sprintf("agent proactive feed clear failed (HTTP %d)", status))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// agentRequest sends a bodiless request to the Agent and returns its status
// and body. With an error, a status other than 0 means the Agent answered but
// its body could not be read.
func (s *Server) agentRequest(ctx context.Context, method, agentPath string) (int, []byte, error) {
	base, err := s.agentBaseURL()
	if err != nil {
		return 0, nil, err
	}
	target, err := url.Parse(strings.TrimRight(base.String(), "/") + agentPath)
	if err != nil {
		return 0, nil, fmt.Errorf("agent endpoint %s is invalid", agentPath)
	}
	req, err := http.NewRequestWithContext(ctx, method, target.String(), nil)
	if err != nil {
		return 0, nil, err
	}
	response, err := (&http.Client{Timeout: agentProxyTimeout}).Do(req)
	if err != nil {
		s.invalidateAgentEndpoint(base)
		return 0, nil, fmt.Errorf("agent request %s failed: %w", agentPath, err)
	}
	defer response.Body.Close()
	body, err := io.ReadAll(io.LimitReader(response.Body, maxRequestBodySize+1))
	if err != nil || len(body) > maxRequestBodySize {
		return response.StatusCode, nil, fmt.Errorf("agent response %s is unreadable", agentPath)
	}
	return response.StatusCode, body, nil
}
