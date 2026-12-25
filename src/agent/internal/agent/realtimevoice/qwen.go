package realtimevoice

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"aico-agent/internal/logging"
	"aico-agent/internal/providerretry"

	"github.com/google/uuid"
	"github.com/gorilla/websocket"
)

const (
	// The URL selects the Live service, not the foreground model.
	qwenLiveService      = "qwen-audio-3.1-live"
	DefaultQwenLiveModel = "qwen-audio-4.0-realtime-preview"
	DefaultQwenLiveVoice = "zhixia"
	qwenLivePath         = "/api-ws/v1/live"

	qwenResendTimeout = 5 * time.Second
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

func (p QwenProvider) endpoint() (string, error) {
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
	query.Set("model", qwenLiveService)
	u.RawQuery = query.Encode()
	return u.String(), nil
}

func (p QwenProvider) Open(ctx context.Context, cfg SessionConfig) (Session, error) {
	if strings.TrimSpace(cfg.APIKey) == "" {
		return nil, errors.New("qwen live: APIKey is required")
	}
	endpoint, err := p.endpoint()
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
	}
	if err := s.start(ctx, cfg, 16000, qwenDuplex(cfg), buildQwenLiveUpdate(cfg), s.translate); err != nil {
		return nil, err
	}
	return s, nil
}

type qwenSession struct {
	*duplexSession
	seenEvents map[string]bool

	// The service closes a delegation it has waited on for about two minutes,
	// but only says so by rejecting the next update.
	updatesMu sync.Mutex
	unacked   []qwenUpdate    // pending receipts, in enqueue order
	expired   map[string]bool // delegation IDs the service has closed
}

// qwenUpdate is a Worker update the service has not yet acknowledged.
type qwenUpdate struct {
	eventID, delegationID, content, status string
	receiptID                              string // the ID its sender knows, kept when it is resent
}

func qwenDuplex(cfg SessionConfig) bool {
	model := strings.TrimSpace(cfg.Model)
	return model == "" || model == DefaultQwenLiveModel
}

func buildQwenLiveUpdate(cfg SessionConfig) map[string]any {
	model := strings.TrimSpace(cfg.Model)
	if model == "" {
		model = DefaultQwenLiveModel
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
	s.updatesMu.Lock()
	expired := id != "" && s.expired[id]
	s.updatesMu.Unlock()
	if expired {
		if status == "in_progress" {
			return nil, nil // progress has no meaning outside its delegation
		}
		id = ""
	}
	if err := s.sendUpdate(ctx, qwenUpdate{eventID: eventID, receiptID: eventID, delegationID: id, content: content, status: status}); err != nil {
		return nil, err
	}
	return []string{eventID}, nil
}

func (s *qwenSession) sendUpdate(ctx context.Context, update qwenUpdate) error {
	frame := map[string]any{"type": liveUpdateEvent(update.status), "event_id": update.eventID, "content": update.content}
	if update.delegationID != "" {
		frame["delegation_id"] = update.delegationID
	}
	// The service rejects an error without a delegation. The content already
	// says that the work failed.
	if update.status == "failed" && update.delegationID != "" {
		frame["error"] = map[string]string{"message": update.content}
	}
	// The answer can arrive before the write returns.
	s.updatesMu.Lock()
	s.unacked = append(s.unacked, update)
	s.updatesMu.Unlock()
	if err := s.writeJSON(ctx, frame); err != nil {
		s.takeUnacked(update.eventID)
		return err
	}
	logging.Infof("agent", "realtime", "Qwen Live %s: event_id=%s delegation_id=%s status=%s", frame["type"], update.eventID, update.delegationID, update.status)
	return nil
}

func (s *qwenSession) takeUnacked(eventID string) (qwenUpdate, bool) {
	s.updatesMu.Lock()
	defer s.updatesMu.Unlock()
	i := slices.IndexFunc(s.unacked, func(update qwenUpdate) bool { return update.eventID == eventID })
	if i < 0 {
		return qwenUpdate{}, false
	}
	update := s.unacked[i]
	s.unacked = slices.Delete(s.unacked, i, i+1)
	return update, true
}

// recoverClosedDelegation handles the rejection of an update whose delegation
// the service has closed. The session itself is healthy, so a result is sent
// again without the delegation and progress is dropped. It reports whether the
// rejection was handled.
func (s *qwenSession) recoverClosedDelegation(message, clientEventID, delegationID string) (bool, error) {
	if !strings.Contains(strings.ToLower(message), "delegation is closed") {
		return false, nil
	}
	s.updatesMu.Lock()
	// Some rejections have no IDs. Only fall back to queue order within
	// one delegation; guessing across Workers could resend the wrong result.
	i := -1
	for j, pending := range s.unacked {
		if pending.delegationID == "" || (clientEventID != "" && pending.eventID != clientEventID) ||
			(delegationID != "" && pending.delegationID != delegationID) {
			continue
		}
		if i == -1 {
			i = j
		} else if pending.delegationID != s.unacked[i].delegationID {
			s.updatesMu.Unlock()
			return false, nil
		}
	}
	if i < 0 {
		s.updatesMu.Unlock()
		return false, nil
	}
	update := s.unacked[i]
	s.unacked = slices.Delete(s.unacked, i, i+1)
	if s.expired == nil {
		s.expired = make(map[string]bool)
	}
	s.expired[update.delegationID] = true
	s.updatesMu.Unlock()
	logging.Warnf("agent", "realtime", "Qwen Live closed a delegation before its update: event_id=%s delegation_id=%s status=%s", update.eventID, update.delegationID, update.status)
	if update.status == "in_progress" {
		return true, nil
	}
	update.eventID, update.delegationID = uuid.NewString(), ""
	ctx, cancel := context.WithTimeout(context.Background(), qwenResendTimeout)
	defer cancel()
	return true, s.sendUpdate(ctx, update)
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
		receiptID := frame.ClientEventID
		if update, ok := s.takeUnacked(frame.ClientEventID); ok {
			receiptID = update.receiptID
		}
		return liveCommentaryReceipt(frame.Type, receiptID)
	case "session.input_transcript.delta", "session.output_transcript.delta", "session.output_audio.delta":
		return duplexDelta(frame.Type, frame.Delta, int(frame.StartMS), int(frame.EndMS))
	case "session.delegation.created", "session.delegation.cancel", "session.delegation.cancelled":
		if frame.DelegationID == "" || s.seenEvents[frame.EventID] {
			return nil
		}
		if frame.EventID != "" {
			s.seenEvents[frame.EventID] = true
		}
		if frame.Type == "session.delegation.created" {
			// A supplement can reuse the ID of a delegation closed earlier.
			s.updatesMu.Lock()
			delete(s.expired, frame.DelegationID)
			s.updatesMu.Unlock()
		}
		d := &Delegation{ID: frame.DelegationID, Reason: frame.Reason}
		if frame.Type != "session.delegation.created" {
			return []Event{{Kind: EventDelegationCancel, Delegation: d}}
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
		d.Supplement = len(frame.Supplements) > 0 && frame.EventID != ""
		logging.Infof("agent", "realtime", "Qwen Live delegation created: event_id=%s delegation_id=%s supplement=%t", frame.EventID, d.ID, d.Supplement)
		return []Event{{Kind: EventDelegationCreated, Delegation: d, ItemID: frame.EventID}}
	case "session.closed":
		return []Event{{Kind: EventClosed}}
	case "error":
		if handled, err := s.recoverClosedDelegation(frame.Error.Message, frame.ClientEventID, frame.DelegationID); err != nil {
			return []Event{{Kind: EventError, Error: fmt.Errorf("qwen live: resend result: %w", err)}}
		} else if handled {
			return nil
		}
		return []Event{{Kind: EventError, Error: providerServerError(body, frame.Error.Message)}}
	}
	return nil
}
