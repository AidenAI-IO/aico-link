package configweb

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strings"
)

// handleMemoryReset exposes the product-level reset action from Config Web.
// The memory implementation lives in the Agent process, so Config Web proxies
// the request to the Agent's existing clear-all endpoint and returns its result
// without exposing the Agent service topology to the browser.
func (s *Server) handleMemoryReset(w http.ResponseWriter, r *http.Request) {
	if !s.proxyAgentPost(w, r, "/api/clear-all", "memory reset") {
		return
	}
	if s.options.LocalAgent && !s.options.ContainerAgent {
		// The independently launched host daemon has no service restart hook.
		// Its clear-all endpoint clears persistent state and rotates the session.
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "agent_restart_scheduled": false})
		return
	}
	if err := s.scheduleAgentRestart(); err != nil {
		writeJSONError(w, http.StatusInternalServerError, "memory was reset, but Agent restart failed: "+err.Error())
		return
	}

	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "agent_restart_scheduled": true})
}

// handleConversationReset clears the current conversation history only, via
// the Agent's /api/clear. Memory is kept and the Agent keeps running.
func (s *Server) handleConversationReset(w http.ResponseWriter, r *http.Request) {
	if !s.proxyAgentPost(w, r, "/api/clear", "conversation reset") {
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// proxyAgentPost sends a bodiless POST to an Agent JSON endpoint. It writes the error
// response itself and reports whether the Agent accepted the request.
func (s *Server) proxyAgentPost(w http.ResponseWriter, r *http.Request, agentPath, action string) bool {
	if r.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return false
	}
	if !isSameOriginBrowserRequest(r) {
		http.Error(w, "Forbidden", http.StatusForbidden)
		return false
	}

	status, body, err := s.agentRequest(r.Context(), http.MethodPost, agentPath)
	if err != nil && status == 0 {
		writeJSONError(w, http.StatusServiceUnavailable, fmt.Sprintf("agent %s request failed: %v", action, err))
		return false
	}
	if err != nil || !json.Valid(body) {
		writeJSONError(w, http.StatusBadGateway, "agent "+action+" returned invalid JSON")
		return false
	}
	if status < 200 || status >= 300 {
		var payload map[string]any
		_ = json.Unmarshal(body, &payload)
		message, _ := payload["error"].(string)
		if message == "" {
			message = fmt.Sprintf("agent %s failed (HTTP %d)", action, status)
		}
		writeJSONError(w, status, message)
		return false
	}
	return true
}

func isSameOriginBrowserRequest(r *http.Request) bool {
	if strings.EqualFold(strings.TrimSpace(r.Header.Get("Sec-Fetch-Site")), "cross-site") {
		return false
	}
	origin := strings.TrimSpace(r.Header.Get("Origin"))
	if origin == "" {
		return true
	}
	parsed, err := url.Parse(origin)
	if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" {
		return false
	}
	return strings.EqualFold(parsed.Host, r.Host)
}
