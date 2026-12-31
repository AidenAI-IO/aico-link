package realtimevoice

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"

	"aico-agent/internal/agent/tokencounter"
	"aico-agent/internal/logging"
	"aico-agent/internal/providerretry"

	"github.com/google/uuid"
	"github.com/gorilla/websocket"
)

const (
	qwenLive4Service     = "qwen-audio-4-live"
	qwenLive31Service    = "qwen-audio-3.1-live"
	qwenLivePreview      = "qwen-audio-4.0-realtime-preview"
	qwenLiveFlash        = "qwen-audio-3.1-realtime-flash"
	DefaultQwenLiveModel = qwenLive4Service
	DefaultQwenLiveVoice = "zhixia"
	qwenLivePath         = "/api-ws/v1/live"
)

// The URL selects a Live service. session.update selects a foreground
// model within that service. Only 4 Live gives every operation a new ID.
type qwenLiveProfile struct {
	service      string
	foreground   string
	duplex       bool
	operationIDs bool
}

var qwenLiveProfiles = map[string]qwenLiveProfile{
	qwenLive4Service: {service: qwenLive4Service, foreground: "beta", duplex: true, operationIDs: true},
	qwenLivePreview:  {service: qwenLive31Service, foreground: qwenLivePreview, duplex: true},
	qwenLiveFlash:    {service: qwenLive31Service, foreground: qwenLiveFlash},
}

type QwenProvider struct {
	WorkspaceID string
	Region      string
	Endpoint    string
	Dialer      *websocket.Dialer
	EventBuffer int
}

var qwenWorkspace = regexp.MustCompile(`^[a-zA-Z0-9](?:[a-zA-Z0-9-]{0,61}[a-zA-Z0-9])?$`)

// ValidateRouting is shared by automatic voice selection and session setup.
func (p QwenProvider) ValidateRouting() error {
	if strings.TrimSpace(p.Endpoint) != "" {
		return nil
	}
	if p.Region != "" && p.Region != "cn-beijing" {
		return errors.New("qwen live: only Beijing workspaces are supported")
	}
	if !qwenWorkspace.MatchString(strings.TrimSpace(p.WorkspaceID)) {
		return errors.New("qwen live: a valid Beijing workspace_id is required")
	}
	return nil
}

func (p QwenProvider) profile(model string) (qwenLiveProfile, error) {
	model = strings.TrimSpace(model)
	if model == "" {
		model = DefaultQwenLiveModel
	}
	if profile, ok := qwenLiveProfiles[model]; ok {
		return profile, nil
	}
	if strings.TrimSpace(p.Endpoint) != "" {
		// Custom gateways may provide their own 3.1 foreground models.
		return qwenLiveProfile{service: qwenLive31Service, foreground: model}, nil
	}
	return qwenLiveProfile{}, fmt.Errorf("qwen live: unsupported model %q", model)
}

func (p QwenProvider) endpoint(profile qwenLiveProfile) (string, error) {
	if err := p.ValidateRouting(); err != nil {
		return "", err
	}
	raw := strings.TrimSpace(p.Endpoint)
	if raw == "" {
		workspace := strings.TrimSpace(p.WorkspaceID)
		raw = "wss://" + workspace + ".cn-beijing.maas.aliyuncs.com" + qwenLivePath
	}
	u, err := url.Parse(raw)
	if err != nil || u.Hostname() == "" || (u.Scheme != "ws" && u.Scheme != "wss") {
		return "", errors.New("qwen live: invalid WebSocket endpoint")
	}
	switch u.Path {
	case "", "/", "/api-ws/v1/realtime":
		u.Path = qwenLivePath
	}
	query := u.Query()
	query.Set("model", profile.service)
	u.RawQuery = query.Encode()
	return u.String(), nil
}

func (p QwenProvider) Open(ctx context.Context, cfg SessionConfig) (Session, error) {
	if strings.TrimSpace(cfg.APIKey) == "" {
		return nil, errors.New("qwen live: APIKey is required")
	}
	profile, err := p.profile(cfg.Model)
	if err != nil {
		return nil, err
	}
	endpoint, err := p.endpoint(profile)
	if err != nil {
		return nil, err
	}
	dialer := p.Dialer
	if dialer == nil {
		dialer = websocket.DefaultDialer
	}
	header := make(http.Header)
	header.Set("Authorization", bearer(cfg.APIKey))
	conn, resp, err := providerretry.Dial(ctx, dialer, endpoint, header)
	if err != nil {
		logQwenUpgradeError(profile, resp, err)
		return nil, dialError("qwen live", resp, err)
	}
	transport := newJSONWebSocketTransport(conn, "qwen live", p.EventBuffer)
	s := &qwenSession{
		duplexSession: newDuplexSession(transport, "Qwen Live"),
		seenEvents:    make(map[string]bool),
		profile:       profile,
	}
	s.diagnostics.start = time.Now()
	s.diagnostics.upgradeID = qwenRequestID(resp)
	s.diagnostics.instructionTokens = tokencounter.EstimateTextTokens(cfg.Instructions)
	s.onAudioSent = func(n int) {
		s.diagnostics.record(qwenTraffic{audioFrames: 1, inputBytes: n})
	}
	if profile.operationIDs {
		s.seenOperations = make(map[string]bool)
	}
	if err := s.start(ctx, cfg, 16000, profile.duplex, profile.sessionUpdate(cfg), s.translate); err != nil {
		return nil, err
	}
	return s, nil
}

type qwenSession struct {
	*duplexSession
	profile        qwenLiveProfile
	diagnostics    qwenDiagnostics
	seenEvents     map[string]bool
	seenOperations map[string]bool
}

func (s *qwenSession) KeepAlive(ctx context.Context) error {
	if s.profile.duplex {
		return nil // keepInputClock already fills every audio gap.
	}
	return sendIdleSilence(ctx, s)
}

func (p qwenLiveProfile) sessionUpdate(cfg SessionConfig) map[string]any {
	voice := strings.TrimSpace(cfg.Voice)
	if voice == "" {
		voice = DefaultQwenLiveVoice
	}
	modalities := []string{"text", "audio"}
	if cfg.TextOutputOnly {
		modalities = []string{"text"}
	}
	session := map[string]any{
		"model": p.foreground, "voice": voice, "modalities": modalities,
		"input_audio_format": "pcm", "output_audio_format": "pcm",
		"delegation": map[string]string{"type": "client"},
	}
	if p.duplex {
		session["turn_detection"] = map[string]string{"type": "duplex"}
	}
	if cfg.Instructions != "" {
		session["instructions"] = cfg.Instructions
	}
	return map[string]any{"type": "session.update", "event_id": uuid.NewString(), "session": session}
}

func (s *qwenSession) SendText(ctx context.Context, text string) error {
	err := s.sendItem(ctx, contextItemPayload(ContextItem{Type: "message", Role: "user", Content: text}))
	if err == nil {
		s.diagnostics.record(qwenTraffic{items: 1, textTokens: tokencounter.EstimateTextTokens(text)})
	}
	return err
}

// Live responds to session.item.create automatically. response.create is
// reserved for the unrelated provider-managed Responses mode.
func (s *qwenSession) CreateResponse(context.Context) error { return nil }

func (s *qwenSession) sendItem(ctx context.Context, item map[string]any) error {
	return s.writeJSON(ctx, map[string]any{"type": "session.item.create", "event_id": uuid.NewString(), "item": item})
}

func (s *qwenSession) SendCommentary(ctx context.Context, content, status, id string) ([]string, error) {
	eventID := uuid.NewString()
	frame := map[string]any{"type": liveUpdateEvent(status), "event_id": eventID, "content": content}
	if id != "" {
		frame["delegation_id"] = id
	}
	if status == "failed" {
		frame["error"] = map[string]string{"message": content}
	}
	if err := s.writeJSON(ctx, frame); err != nil {
		return nil, err
	}
	traffic := qwenTraffic{textTokens: tokencounter.EstimateTextTokens(content)}
	if status == "in_progress" {
		traffic.progress = 1
	} else {
		traffic.commentary = 1
	}
	s.diagnostics.record(traffic)
	logging.Infof("agent", "realtime", "Qwen Live %s: event_id=%s delegation_id=%s status=%s", frame["type"], eventID, id, status)
	return []string{eventID}, nil
}

type qwenContext struct {
	Summary  string              `json:"summary"`
	Messages []DelegationMessage `json:"messages"`
}

type qwenRequest struct {
	Summary string      `json:"summary"`
	Context qwenContext `json:"context"`
}

// Preserve field presence. Only an explicit [] can request every task,
// and a cancellation must use exactly one of the two target fields.
type qwenTargets struct {
	Single json.RawMessage `json:"target_delegation_id"`
	Many   json.RawMessage `json:"target_delegation_ids"`
}

func (t qwenTargets) apply(kind string, d *Delegation) bool {
	if kind == "session.delegation.created" {
		return t.Single == nil && t.Many == nil
	}
	if t.Single != nil {
		var id string
		if t.Many != nil || kind == "session.delegation.get" || json.Unmarshal(t.Single, &id) != nil || !validQwenID(id) {
			return false
		}
		if kind == "session.delegation.update" {
			d.TargetID = id
		} else {
			d.TargetIDs = []string{id}
		}
		return true
	}
	if kind == "session.delegation.update" || json.Unmarshal(t.Many, &d.TargetIDs) != nil || d.TargetIDs == nil {
		return false
	}
	if kind != "session.delegation.get" && len(d.TargetIDs) < 2 {
		return false
	}
	seen := make(map[string]bool, len(d.TargetIDs))
	for _, id := range d.TargetIDs {
		if !validQwenID(id) || seen[id] {
			return false
		}
		seen[id] = true
	}
	return true
}

func validQwenID(id string) bool {
	return id != "" && strings.TrimSpace(id) == id
}

func (s *qwenSession) translate(body []byte) []Event {
	var frame struct {
		Type          string  `json:"type"`
		EventID       string  `json:"event_id"`
		ClientEventID string  `json:"client_event_id"`
		StartMS       float64 `json:"start_ms"`
		EndMS         float64 `json:"end_ms"`
		Session       struct {
			ID         string `json:"id"`
			Delegation struct {
				Type string `json:"type"`
			} `json:"delegation"`
		} `json:"session"`
		Delta        string `json:"delta"`
		DelegationID string `json:"delegation_id"`
		qwenTargets
		qwenRequest
		Supplements []qwenRequest            `json:"supplements"`
		Arguments   string                   `json:"arguments"`
		Reason      string                   `json:"reason"`
		Error       struct{ Message string } `json:"error"`
	}
	if err := json.Unmarshal(body, &frame); err != nil {
		return []Event{{Kind: EventError, Error: fmt.Errorf("qwen live: decode event: %w", err)}}
	}
	switch frame.Type {
	case "session.created":
		s.diagnostics.sessionID = frame.Session.ID
	case "session.updated":
		if frame.Session.ID != "" {
			s.diagnostics.sessionID = frame.Session.ID
		}
		if frame.Session.Delegation.Type != "client" {
			return []Event{{Kind: EventError, Error: errors.New("qwen live: server did not enable client delegation")}}
		}
		return []Event{{Kind: EventReady, SessionID: frame.Session.ID}}
	case "session.usage.updated":
		s.observeUsage(body, false)
	case "session.thinking.appended", "session.commentary.appended":
		// Receipt means accepted, not spoken. It does not request a response.
		logging.Infof("agent", "realtime", "Qwen Live %s: client_event_id=%s start_ms=%.0f end_ms=%.0f", frame.Type, frame.ClientEventID, frame.StartMS, frame.EndMS)
		return liveCommentaryReceipt(frame.Type, frame.ClientEventID)
	case "session.input_transcript.delta", "session.output_transcript.delta", "session.output_audio.delta":
		events := duplexDelta(frame.Type, frame.Delta, int(frame.StartMS), int(frame.EndMS))
		for _, event := range events {
			if event.Kind == EventAudio {
				s.diagnostics.record(qwenTraffic{outputBytes: len(event.PCM)})
			}
		}
		return events
	case "session.delegation.created", "session.delegation.update", "session.delegation.get", "session.delegation.cancel", "session.delegation.cancelled":
		if !validQwenID(frame.DelegationID) || s.seenEvents[frame.EventID] {
			return nil
		}
		d := &Delegation{ID: frame.DelegationID, Reason: frame.Reason}
		if s.profile.operationIDs {
			if !validQwenID(frame.EventID) || s.seenOperations[d.ID] || !frame.qwenTargets.apply(frame.Type, d) {
				return nil
			}
			s.seenOperations[d.ID] = true
		} else if frame.Type == "session.delegation.update" || frame.Type == "session.delegation.get" {
			return nil
		}
		// 3.1 supplements and cancellations reuse the original delegation ID.
		if frame.EventID != "" {
			s.seenEvents[frame.EventID] = true
		}
		switch frame.Type {
		case "session.delegation.get":
			return []Event{{Kind: EventDelegationGet, Delegation: d, ItemID: frame.EventID}}
		case "session.delegation.cancel", "session.delegation.cancelled":
			return []Event{{Kind: EventDelegationCancel, Delegation: d, ItemID: frame.EventID}}
		}
		if frame.Summary == "" && frame.Arguments != "" {
			var legacy qwenRequest
			if json.Unmarshal([]byte(frame.Arguments), &legacy) == nil {
				frame.Summary = legacy.Summary
			}
		}
		var goals []string
		for _, request := range append([]qwenRequest{frame.qwenRequest}, frame.Supplements...) {
			if summary := strings.TrimSpace(request.Summary); summary != "" && (len(goals) == 0 || goals[len(goals)-1] != summary) {
				goals = append(goals, summary)
			}
			if request.Context.Summary != "" {
				d.Context = append(d.Context, DelegationMessage{Role: "summary", Content: request.Context.Summary})
			}
			d.Context = append(d.Context, request.Context.Messages...)
		}
		d.Objective = strings.Join(goals, "\n")
		d.Supplement = !s.profile.operationIDs && len(frame.Supplements) > 0 && frame.EventID != ""
		logging.Infof("agent", "realtime", "Qwen Live delegation created: event_id=%s delegation_id=%s supplement=%t", frame.EventID, d.ID, d.Supplement)
		return []Event{{Kind: EventDelegationCreated, Delegation: d, ItemID: frame.EventID}}
	case "session.closed":
		s.observeUsage(body, true)
		s.logDiagnostics("qwen_live_closed", logging.Info, logging.Field{Key: "reason", Value: qwenTag(frame.Reason)})
		return []Event{{Kind: EventClosed}}
	case "error":
		s.logDiagnostics("qwen_live_error", logging.Error, qwenErrorFields(body)...)
		return []Event{{Kind: EventError, Error: providerServerError(body, frame.Error.Message)}}
	}
	return nil
}
