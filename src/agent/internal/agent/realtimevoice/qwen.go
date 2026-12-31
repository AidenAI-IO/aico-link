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

	"aico-agent/internal/logging"
	"aico-agent/internal/providerretry"

	"github.com/google/uuid"
	"github.com/gorilla/websocket"
)

const (
	// The URL selects the Live service, not the foreground model.
	qwenLiveService      = "qwen-audio-3.1-live"
	DefaultQwenLiveModel = "qwen-audio-4.0-realtime-preview"
	// Qwen-Audio-4-Live selects a separate service. Use its beta foreground.
	qwenLive4Service     = "qwen-audio-4-live"
	qwenLive4Foreground  = "beta"
	DefaultQwenLiveVoice = "zhixia"
	qwenLivePath         = "/api-ws/v1/live"
)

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

func (p QwenProvider) endpoint(model string) (string, error) {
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
	service := qwenLiveService
	if strings.TrimSpace(model) == qwenLive4Service {
		service = qwenLive4Service
	}
	query.Set("model", service)
	u.RawQuery = query.Encode()
	return u.String(), nil
}

func (p QwenProvider) Open(ctx context.Context, cfg SessionConfig) (Session, error) {
	if strings.TrimSpace(cfg.APIKey) == "" {
		return nil, errors.New("qwen live: APIKey is required")
	}
	endpoint, err := p.endpoint(cfg.Model)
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
		return nil, dialError("qwen live", resp, err)
	}
	transport := newJSONWebSocketTransport(conn, "qwen live", p.EventBuffer)
	s := &qwenSession{
		duplexSession: newDuplexSession(transport, "Qwen Live"),
		seenEvents:    make(map[string]bool),
		live4:         strings.TrimSpace(cfg.Model) == qwenLive4Service,
		duplex:        qwenDuplex(cfg),
	}
	if err := s.start(ctx, cfg, 16000, s.duplex, buildQwenLiveUpdate(cfg), s.translate); err != nil {
		return nil, err
	}
	return s, nil
}

type qwenSession struct {
	*duplexSession
	seenEvents map[string]bool
	live4      bool
	duplex     bool
}

func (s *qwenSession) KeepAlive(ctx context.Context) error {
	if s.duplex {
		return nil // keepInputClock already fills every audio gap.
	}
	return sendIdleSilence(ctx, s)
}

func qwenDuplex(cfg SessionConfig) bool {
	model := strings.TrimSpace(cfg.Model)
	return model == "" || model == DefaultQwenLiveModel || model == qwenLive4Service
}

func buildQwenLiveUpdate(cfg SessionConfig) map[string]any {
	model := strings.TrimSpace(cfg.Model)
	switch model {
	case "":
		model = DefaultQwenLiveModel
	case qwenLive4Service:
		model = qwenLive4Foreground
	}
	voice := strings.TrimSpace(cfg.Voice)
	if voice == "" {
		voice = DefaultQwenLiveVoice
	}
	modalities := []string{"text", "audio"}
	if cfg.TextOutputOnly {
		modalities = []string{"text"}
	}
	session := map[string]any{
		"model": model, "voice": voice, "modalities": modalities,
		"input_audio_format": "pcm", "output_audio_format": "pcm",
		"delegation": map[string]string{"type": "client"},
	}
	if qwenDuplex(cfg) {
		session["turn_detection"] = map[string]string{"type": "duplex"}
	}
	if cfg.Instructions != "" {
		session["instructions"] = cfg.Instructions
	}
	return map[string]any{"type": "session.update", "event_id": uuid.NewString(), "session": session}
}

func (s *qwenSession) SendText(ctx context.Context, text string) error {
	return s.sendItem(ctx, contextItemPayload(ContextItem{Type: "message", Role: "user", Content: text}))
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
		// Qwen-Audio-4-Live gives each update and cancellation its own ID
		// and names the delegations it applies to here.
		TargetID  string   `json:"target_delegation_id"`
		TargetIDs []string `json:"target_delegation_ids"`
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
	case "session.updated":
		if frame.Session.Delegation.Type != "client" {
			return []Event{{Kind: EventError, Error: errors.New("qwen live: server did not enable client delegation")}}
		}
		return []Event{{Kind: EventReady, SessionID: frame.Session.ID}}
	case "session.thinking.appended", "session.commentary.appended":
		// Receipt means accepted, not spoken. It does not request a response.
		logging.Infof("agent", "realtime", "Qwen Live %s: client_event_id=%s start_ms=%.0f end_ms=%.0f", frame.Type, frame.ClientEventID, frame.StartMS, frame.EndMS)
		return liveCommentaryReceipt(frame.Type, frame.ClientEventID)
	case "session.input_transcript.delta", "session.output_transcript.delta", "session.output_audio.delta":
		return duplexDelta(frame.Type, frame.Delta, int(frame.StartMS), int(frame.EndMS))
	case "session.delegation.created", "session.delegation.update", "session.delegation.get", "session.delegation.cancel", "session.delegation.cancelled":
		// 3.1 supplements reuse a delegation ID. 4 Live assigns one ID per
		// operation, including queries and cancellations with many targets.
		key := frame.EventID
		if s.live4 {
			key = frame.DelegationID
		}
		if frame.DelegationID == "" || s.seenEvents[key] {
			return nil
		}
		if key != "" {
			s.seenEvents[key] = true
		}
		d := &Delegation{ID: frame.DelegationID, Reason: frame.Reason}
		switch frame.Type {
		case "session.delegation.get":
			d.TargetIDs = frame.TargetIDs
			return []Event{{Kind: EventDelegationGet, Delegation: d, ItemID: frame.EventID}}
		case "session.delegation.cancel", "session.delegation.cancelled":
			d.TargetIDs = frame.TargetIDs
			if frame.TargetID != "" {
				d.TargetIDs = append(d.TargetIDs, frame.TargetID)
			}
			if s.live4 && len(d.TargetIDs) == 0 {
				return nil
			}
			return []Event{{Kind: EventDelegationCancel, Delegation: d, ItemID: frame.EventID}}
		case "session.delegation.update":
			if frame.TargetID == "" {
				return nil
			}
			d.TargetID = frame.TargetID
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
		d.Supplement = !s.live4 && d.TargetID == "" && len(frame.Supplements) > 0 && frame.EventID != ""
		logging.Infof("agent", "realtime", "Qwen Live delegation created: event_id=%s delegation_id=%s supplement=%t", frame.EventID, d.ID, d.Supplement)
		return []Event{{Kind: EventDelegationCreated, Delegation: d, ItemID: frame.EventID}}
	case "session.closed":
		return []Event{{Kind: EventClosed}}
	case "error":
		return []Event{{Kind: EventError, Error: providerServerError(body, frame.Error.Message)}}
	}
	return nil
}
