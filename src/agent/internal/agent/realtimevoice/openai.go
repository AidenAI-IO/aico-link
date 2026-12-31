package realtimevoice

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"unicode/utf8"

	"aico-agent/internal/logging"
	"aico-agent/internal/providerretry"

	"github.com/google/uuid"
	"github.com/gorilla/websocket"
)

const (
	DefaultOpenAILiveEndpoint = "wss://api.openai.com/v1/live/sessions"
	DefaultOpenAILiveModel    = "gpt-live-1.1"
	OpenAILiveVideoModel      = "gpt-live-1.2"
	DefaultOpenAILiveVoice    = "marin"
)

// SupportsVideoInput is independent of tool images and of the user's opt-in.
func SupportsVideoInput(provider, model string) bool {
	return normalizeProviderName(provider) == ProviderOpenAI && strings.TrimSpace(model) == OpenAILiveVideoModel
}

// OpenAIProvider uses the primary GPT-Live WebSocket for audio-only sessions
// and a single WebRTC peer for video sessions.
type OpenAIProvider struct {
	Endpoint    string
	Dialer      *websocket.Dialer
	EventBuffer int
}

func (p OpenAIProvider) endpoint(video bool) (string, error) {
	raw := strings.TrimSpace(p.Endpoint)
	if raw == "" {
		raw = DefaultOpenAILiveEndpoint
	}
	u, err := url.Parse(raw)
	if err != nil || u.Hostname() == "" {
		return "", errors.New("openai live: invalid session endpoint")
	}
	switch u.Scheme {
	case "http", "ws":
		u.Scheme = "ws"
		if video {
			u.Scheme = "http"
		}
	case "https", "wss":
		u.Scheme = "wss"
		if video {
			u.Scheme = "https"
		}
	default:
		return "", errors.New("openai live: unsupported endpoint scheme")
	}
	switch strings.TrimSuffix(u.Path, "/") {
	case "", "/v1", "/v1/realtime":
		u.Path = "/v1/live/sessions"
	}
	// Both transports select the model in the session object, not the URL.
	q := u.Query()
	q.Del("model")
	u.RawQuery = q.Encode()
	return u.String(), nil
}

func (p OpenAIProvider) Open(ctx context.Context, cfg SessionConfig) (Session, error) {
	if strings.TrimSpace(cfg.APIKey) == "" {
		return nil, errors.New("openai live: APIKey is required")
	}
	video := cfg.ScreenVideo && !cfg.TextOutputOnly
	endpoint, err := p.endpoint(video)
	if err != nil {
		return nil, err
	}
	s := &openAISession{timeline: &liveTranscript{}, seen: make(map[string]bool)}
	model := strings.TrimSpace(cfg.Model)
	if model == "" {
		model = DefaultOpenAILiveModel
	}
	voice := strings.TrimSpace(cfg.Voice)
	if voice == "" {
		voice = DefaultOpenAILiveVoice
	}
	audio := map[string]any{"output": map[string]string{"voice": voice}}
	session := map[string]any{
		"model":      model,
		"audio":      audio,
		"delegation": map[string]string{"type": "client"},
	}
	if cfg.Instructions != "" {
		session["instructions"] = cfg.Instructions
	}
	var input []map[string]any
	for _, m := range cfg.InitialMessages {
		if (m.Role == "user" || m.Role == "assistant") && strings.TrimSpace(m.Content) != "" {
			input = append(input, contextItemPayload(ContextItem{Type: "message", Role: m.Role, Content: m.Content}))
			s.timeline.initial = append(s.timeline.initial, m)
		}
	}
	if len(input) > 0 {
		session["input"] = input
	}
	if video {
		if !SupportsVideoInput(ProviderOpenAI, model) {
			return nil, fmt.Errorf("openai live: %s does not support screen video", model)
		}
		offer := liveOffer{
			client: http.DefaultClient, endpoint: endpoint, apiKey: cfg.APIKey, session: session,
			translate: func(_ *livePeer, data []byte) []Event { return s.translate(data) },
		}
		peer, err := offer.open(ctx, p.EventBuffer)
		if err != nil {
			return nil, err
		}
		s.liveTransport = peer
		go peer.forwardTurns("GPT-Live", s.timeline)
		return &struct {
			*openAISession
			VideoSender
			MicrophoneBuffer
		}{s, peer, peer}, nil
	}
	dialer := p.Dialer
	if dialer == nil {
		dialer = websocket.DefaultDialer
	}
	header := make(http.Header)
	header.Set("Authorization", bearer(cfg.APIKey))
	conn, resp, err := providerretry.Dial(ctx, dialer, endpoint, header)
	if err != nil {
		return nil, dialError("openai live", resp, err)
	}
	transport := newJSONWebSocketTransport(conn, "openai live", p.EventBuffer)
	ws := newDuplexSession(transport, "GPT-Live")
	ws.timeline = s.timeline
	s.liveTransport = ws
	audio["format"] = map[string]any{"type": "audio/pcm", "rate": 24000}
	start := map[string]any{"type": "session.start", "event_id": uuid.NewString(), "session": session}
	if err := ws.start(ctx, cfg, 24000, true, start, s.translate); err != nil {
		return nil, err
	}
	return s, nil
}

type liveTransport interface {
	Session
	writeJSON(context.Context, any) error
}

type openAISession struct {
	liveTransport
	timeline *liveTranscript
	seen     map[string]bool // delegation IDs, owned by the ordered event reader
}

// Typed input is session context, not response.item.create (which would
// address an OpenAI-hosted backend). Keep the exact value for our own router.
func (s *openAISession) SendText(ctx context.Context, text string) error {
	s.timeline.mu.Lock()
	defer s.timeline.mu.Unlock()
	content := fmt.Sprintf("The caller typed %q. Reply aloud now.", text)
	if _, err := s.SendCommentary(ctx, content, "in_progress", ""); err != nil {
		return err
	}
	s.timeline.typed++
	s.timeline.append(liveFragment{role: "user", text: text, typed: s.timeline.typed})
	return nil
}

// GPT-Live schedules its own speech. response.create is a backend command.
func (*openAISession) CreateResponse(context.Context) error { return nil }

func (s *openAISession) SendCommentary(ctx context.Context, content, status, id string) ([]string, error) {
	return s.appendLiveUpdate(ctx, liveUpdateEvent(status), content, id)
}

func (s *openAISession) SendProgressCommentary(ctx context.Context, content, id string) error {
	_, err := s.appendLiveUpdate(ctx, "session.commentary.append", content, id)
	return err
}

func (s *openAISession) appendLiveUpdate(ctx context.Context, kind, content, id string) ([]string, error) {
	var delegationID any // required JSON null for session-wide context
	if id != "" {
		delegationID = id
	}
	var ids []string
	for content != "" {
		chunk, rest := liveAppendChunk(content)
		eventID := uuid.NewString()
		frame := map[string]any{
			"type": kind, "event_id": eventID,
			"delegation_id": delegationID, "content": chunk,
		}
		if err := s.writeJSON(ctx, frame); err != nil {
			return nil, err
		}
		ids = append(ids, eventID)
		logging.Infof("agent", "realtime", "GPT-Live %s: event_id=%s delegation_id=%s", frame["type"], frame["event_id"], id)
		content = rest
	}
	return ids, nil
}

// Each append is limited to 500 tokens. UTF-8 byte count is a conservative
// upper bound for byte-level BPE, without downloading tokenizer data on-device.
func liveAppendChunk(text string) (string, string) {
	const limit = 500
	if len(text) <= limit {
		return text, ""
	}
	end := limit
	for !utf8.RuneStart(text[end]) {
		end--
	}
	for _, breaks := range []string{"\n。！？.!?", " \t"} {
		if i := strings.LastIndexAny(text[:end], breaks); i >= limit/2 {
			_, size := utf8.DecodeRuneInString(text[i:])
			end = i + size
			break
		}
	}
	return text[:end], text[end:]
}

func (s *openAISession) translate(body []byte) []Event {
	var f struct {
		Type          string `json:"type"`
		EventID       string `json:"event_id"`
		ClientEventID string `json:"client_event_id"`
		Delta         string `json:"delta"`
		StartMS       int    `json:"start_ms"`
		EndMS         int    `json:"end_ms"`
		OffsetMS      int    `json:"offset_ms"`
		Session       struct {
			ID         string                `json:"id"`
			Delegation struct{ Type string } `json:"delegation"`
		} `json:"session"`
		Delegation struct{ ID, Target string } `json:"delegation"`
		Error      struct{ Message string }    `json:"error"`
		Reason     string                      `json:"reason"`
	}
	if err := json.Unmarshal(body, &f); err != nil {
		return []Event{{Kind: EventError, Error: fmt.Errorf("openai live: decode event: %w", err)}}
	}
	switch f.Type {
	case "session.started":
		if f.Session.ID == "" || f.Session.Delegation.Type != "client" {
			return []Event{{Kind: EventError, Error: errors.New("openai live: missing session ID or client delegation")}}
		}
		return []Event{{Kind: EventReady, SessionID: f.Session.ID}}
	case "session.input_transcript.delta", "session.output_transcript.delta", "session.output_audio.delta":
		return duplexDelta(f.Type, f.Delta, f.StartMS, f.EndMS)
	case "session.delegation.created":
		id := f.Delegation.ID
		if f.Delegation.Target != "client" || id == "" || s.seen[id] {
			return nil
		}
		s.seen[id] = true
		return []Event{{Kind: EventDelegationCreated, ItemID: f.EventID, AudioStartMS: f.OffsetMS,
			Delegation: &Delegation{ID: id, FromTranscript: true}}}
	case "session.thinking.appended", "session.commentary.appended":
		logging.Infof("agent", "realtime", "GPT-Live %s: client_event_id=%s", f.Type, f.ClientEventID)
		return liveCommentaryReceipt(f.Type, f.ClientEventID)
	case "session.closed":
		if f.Reason == "expired" {
			return []Event{{Kind: EventError, Error: ErrSessionRotated}, {Kind: EventClosed}}
		}
		if f.Reason == "content" || f.Reason == "connection_lost" {
			return []Event{{Kind: EventError, Error: fmt.Errorf("openai live: session closed: %s", f.Reason)}, {Kind: EventClosed}}
		}
		return []Event{{Kind: EventClosed}}
	case "error":
		return []Event{{Kind: EventError, Error: providerServerError(body, f.Error.Message)}}
	}
	return nil
}

// GPT-Live supplies metadata, not an objective. Keep a bounded window of
// raw fragments independent of the UI's local response/quiet-gap boundaries.
type liveTranscript struct {
	mu        sync.Mutex
	initial   []DelegationMessage
	fragments []liveFragment
	typed     int
	// Audio through this offset belongs to a previous delegation, including
	// captions that arrived after its grace period.
	boundThroughMS int
}

type liveFragment struct {
	audioTurn  uint64
	role, text string
	start, end int
	typed      int
	used       bool
}

type pendingLiveDelegation struct {
	event Event
	typed int
}

func (t *liveTranscript) pending(event Event) pendingLiveDelegation {
	t.mu.Lock()
	defer t.mu.Unlock()
	return pendingLiveDelegation{event: event, typed: t.typed}
}

func (t *liveTranscript) append(f liveFragment) {
	const maxFragments = 512
	if len(t.fragments) == maxFragments {
		t.fragments = t.fragments[1:]
	}
	t.fragments = append(t.fragments, f)
}

// Report late input already covered by a previous delegation's offset.
func (t *liveTranscript) record(e Event) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.append(liveFragment{role: e.Role, text: e.Text, start: e.AudioStartMS, end: e.AudioEndMS, audioTurn: e.AudioTurn})
	return e.Role == "user" && t.boundThroughMS > 0 && e.AudioStartMS <= t.boundThroughMS
}

func (t *liveTranscript) bind(pending pendingLiveDelegation) uint64 {
	t.mu.Lock()
	defer t.mu.Unlock()
	e := pending.event
	history := append([]DelegationMessage(nil), t.initial...)
	var previous, lastCaller, prevUser *liveFragment
	var caller strings.Builder
	partial := false
	for i := range t.fragments {
		f := &t.fragments[i]
		// Late captions can still belong to this request. Text submitted
		// during the grace period cannot: it has no audio timestamp.
		if f.typed > pending.typed || (e.AudioStartMS > 0 && f.start > e.AudioStartMS) {
			if f.role == "user" && lastCaller != nil && lastCaller.typed == 0 && !f.startsTurn(lastCaller) {
				partial = true
			}
			continue
		}
		if f.startsTurn(previous) {
			history = append(history, DelegationMessage{Role: f.role})
		}
		history[len(history)-1].Content += f.text
		if f.role == "user" {
			if !f.used && (f.typed != 0 || t.boundThroughMS == 0 || f.start > t.boundThroughMS) {
				// The assistant may speak while a caller is mid-sentence.
				if f.startsTurn(lastCaller) {
					caller.Reset()
					partial = f.typed == 0 && prevUser != nil && !f.startsTurn(prevUser)
				}
				caller.WriteString(f.text)
				lastCaller = f
				f.used = true
			}
			prevUser = f
		}
		previous = f
	}
	t.boundThroughMS = max(t.boundThroughMS, e.AudioStartMS)
	e.Delegation.Objective = strings.TrimSpace(caller.String())
	e.Delegation.Context = history[max(0, len(history)-16):]
	if partial {
		e.Delegation.CallerPartial = true
	}
	if lastCaller != nil {
		return lastCaller.audioTurn
	}
	return 0
}

func (f liveFragment) startsTurn(previous *liveFragment) bool {
	return previous == nil || previous.role != f.role || previous.typed != 0 || f.typed != 0 || f.start-previous.end >= 900
}
