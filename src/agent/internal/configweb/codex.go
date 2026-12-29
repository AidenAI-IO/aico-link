package configweb

import (
	"errors"
	"net/http"
	"strings"
	"time"

	"aico-agent/internal/agent"
	"aico-agent/internal/logging"
)

func writeCodexLoginError(w http.ResponseWriter, step string, err error) {
	if errors.Is(err, agent.ErrCodexUnsupportedRegion) {
		logging.Warnf("config_web", "codex", "OpenAI sign-in %s rejected: %s", step, agent.CodexUnsupportedRegion)
		writeJSON(w, http.StatusBadGateway, map[string]any{
			"ok": false, "error": err.Error(), "code": agent.CodexUnsupportedRegion,
		})
		return
	}
	logging.Warnf("config_web", "codex", "OpenAI sign-in %s failed: %v", step, err)
	writeJSONError(w, http.StatusBadGateway, err.Error())
}

type codexSession struct {
	id, record string
	expires    time.Time
	nextPoll   time.Time
	login      *agent.CodexLogin
}

func (s *Server) handleCodexLogin(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if !isSameOriginBrowserRequest(r) {
		writeJSONError(w, http.StatusForbidden, "cross-origin requests are not allowed")
		return
	}
	var request struct {
		Action  string `json:"action"`
		Record  string `json:"record"`
		Session string `json:"session"`
	}
	if !readJSONBody(w, r, &request) {
		return
	}
	path := s.options.AgentConfigPath
	if request.Action == "status" {
		connected, eligible := agent.CodexLoginStatus(path, request.Record)
		writeJSON(w, http.StatusOK, map[string]bool{"connected": connected, "skydive_eligible": eligible})
		return
	}
	s.codexMu.Lock()
	defer s.codexMu.Unlock()
	client := s.mainModelsClient
	if client == nil {
		client = &http.Client{Transport: agent.ProxyConfigFromEnvironment().Transport()}
		defer client.CloseIdleConnections()
	}
	transport := client.Transport
	if request.Action == "start" {
		if strings.TrimSpace(request.Record) == "" {
			writeJSONError(w, http.StatusBadRequest, "provider record required")
			return
		}
		id, err := randomToken()
		if err != nil {
			writeJSONError(w, http.StatusInternalServerError, "cannot start login")
			return
		}
		login, err := agent.StartCodexLogin(r.Context(), transport)
		if err != nil {
			writeCodexLoginError(w, "start", err)
			return
		}
		now := time.Now()
		s.codexLogin = &codexSession{
			id: id, record: request.Record, login: login, expires: now.Add(15 * time.Minute),
			nextPoll: now.Add(time.Duration(login.Interval) * time.Second),
		}
		writeJSON(w, http.StatusOK, map[string]any{"session": id, "user_code": login.UserCode, "interval": login.Interval})
		return
	}
	session := s.codexLogin
	if session == nil || request.Session != session.id || time.Now().After(session.expires) {
		writeJSONError(w, http.StatusGone, "login expired; start again")
		return
	}
	switch request.Action {
	case "poll":
		ready := false
		if !time.Now().Before(session.nextPoll) {
			var err error
			ready, err = session.login.Poll(r.Context(), transport)
			if err != nil {
				writeCodexLoginError(w, "poll", err)
				return
			}
			session.nextPoll = time.Now().Add(time.Duration(session.login.Interval) * time.Second)
		}
		writeJSON(w, http.StatusOK, map[string]bool{"ready": ready})
	case "finish":
		s.codexLogin = nil
		if err := session.login.Finish(r.Context(), transport, path, session.record); err != nil {
			writeCodexLoginError(w, "finish", err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]bool{"connected": true})
	default:
		writeJSONError(w, http.StatusBadRequest, "invalid login action")
	}
}
