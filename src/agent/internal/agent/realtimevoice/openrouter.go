package realtimevoice

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"aico-agent/internal/logging"
	"aico-agent/internal/openrouterapp"
	"aico-agent/internal/providerretry"

	"github.com/google/uuid"
	"github.com/gorilla/websocket"
)

const (
	DefaultOpenRouterRealtimeEndpoint = "wss://openrouter.ai/api/alpha/realtime"
	DefaultOpenRouterRealtimeModel    = "openai/gpt-realtime-2.1"
	// DefaultOpenRouterRealtimeVoice is a UI placeholder only. Empty session
	// voice settings must be omitted on the wire so heterogeneous upstream
	// models use their own native defaults.
	DefaultOpenRouterRealtimeVoice = "marin"
	openRouterSampleRate           = 24000
	openRouterEventsSubprotocol    = "openrouter-events"
	openRouterCreatePrefix         = "response-create-"
)

// OpenRouterProvider bridges OpenRouter's Realtime/Live WebSocket alpha,
// dispatching GPT-Live models to the native Live duplex protocol and other
// conversational models to OpenRouter's OpenAI Realtime GA WebSocket profile.
type OpenRouterProvider struct {
	Endpoint    string
	Dialer      *websocket.Dialer
	EventBuffer int
}

// IsOpenRouterUnsupportedRealtimeModel rejects dedicated STT/TTS endpoints and
// deferred single-shot channel models that are listed under OpenRouter's audio
// catalog but cannot carry a bidirectional conversational voice session.
func IsOpenRouterUnsupportedRealtimeModel(model string) (string, bool) {
	trimmed := strings.TrimSpace(model)
	base := normalizeOpenRouterModelBase(trimmed)
	if base == "" {
		return "", false
	}
	switch {
	case strings.HasPrefix(base, "elevenlabs/scribe-"),
		base == "elevenlabs/scribe",
		strings.HasPrefix(base, "elevenlabs/eleven-"),
		strings.HasPrefix(base, "inworld/"),
		strings.HasPrefix(base, "assemblyai/"),
		strings.HasPrefix(base, "mistralai/") && strings.Contains(base, "transcribe"):
		return fmt.Sprintf("openrouter realtime: %s is a dedicated speech-to-text or text-to-speech model, not a conversational realtime voice model", trimmed), true
	case strings.HasPrefix(base, "meta/muse-realtime-voice"),
		strings.HasPrefix(base, "google/gemini-live-duplex"),
		strings.HasPrefix(base, "google/gemini-") && strings.Contains(base, "duplex"):
		return fmt.Sprintf("openrouter realtime: %s requires deferred single-shot delegation not supported in Aico realtime mode", trimmed), true
	default:
		return "", false
	}
}

func (p OpenRouterProvider) endpoint(model string) (string, error) {
	raw := strings.TrimSpace(p.Endpoint)
	if raw == "" {
		raw = DefaultOpenRouterRealtimeEndpoint
	}
	u, err := url.Parse(raw)
	if err != nil || u.Hostname() == "" {
		return "", errors.New("openrouter realtime: invalid WebSocket endpoint")
	}
	switch strings.ToLower(u.Scheme) {
	case "http":
		u.Scheme = "ws"
	case "https":
		u.Scheme = "wss"
	case "ws", "wss":
		u.Scheme = strings.ToLower(u.Scheme)
	default:
		return "", fmt.Errorf("openrouter realtime: endpoint must use ws:// or https://, got %q", u.Scheme)
	}
	if u.Path == "" || u.Path == "/" {
		u.Path = "/api/alpha/realtime"
	}
	q := u.Query()
	q.Set("model", model)
	u.RawQuery = q.Encode()
	return u.String(), nil
}

// openRouterDialError explains a refused connection in words the Web UI can
// show, keeping the original error for status classification.
type openRouterDialFailure struct {
	message string
	cause   error
}

func (e *openRouterDialFailure) Error() string { return e.message }
func (e *openRouterDialFailure) Unwrap() error { return e.cause }

func openRouterDialError(model string, resp *http.Response, err error) error {
	var refused *providerretry.StatusError
	if !errors.As(err, &refused) {
		return dialError("openrouter "+model, resp, err)
	}
	if resp != nil && resp.Body != nil {
		_ = resp.Body.Close()
	}
	reason := strings.Join(strings.Fields(refused.Body), " ")
	var body struct {
		Error struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	if json.Unmarshal([]byte(refused.Body), &body) == nil && strings.TrimSpace(body.Error.Message) != "" {
		reason = strings.TrimSpace(body.Error.Message)
	}
	if refused.Status == http.StatusForbidden && strings.Contains(strings.ToLower(reason), "moderation is required") {
		reason = "your account, or every provider available to it for this model, requires content moderation, which Realtime does not support. Check the workspace guardrails and plugins on OpenRouter, or choose another model."
	}
	return &openRouterDialFailure{message: fmt.Sprintf("OpenRouter refused %s (HTTP %d): %s", model, refused.Status, reason), cause: err}
}

func openRouterHeaders(apiKey string) http.Header {
	header := make(http.Header, 3)
	header.Set("Authorization", bearer(apiKey))
	openrouterapp.SetHeaders(header)
	return header
}

func dialerWithOpenRouterEvents(base *websocket.Dialer) *websocket.Dialer {
	if base == nil {
		base = websocket.DefaultDialer
	}
	dialer := *base
	subprotocols := append([]string(nil), base.Subprotocols...)
	if !slices.Contains(subprotocols, openRouterEventsSubprotocol) {
		subprotocols = append(subprotocols, openRouterEventsSubprotocol)
	}
	dialer.Subprotocols = subprotocols
	return &dialer
}

func (p OpenRouterProvider) Open(ctx context.Context, cfg SessionConfig) (Session, error) {
	if strings.TrimSpace(cfg.APIKey) == "" {
		return nil, errors.New("openrouter realtime: APIKey is required")
	}
	model := strings.TrimSpace(cfg.Model)
	if model == "" {
		model = DefaultOpenRouterRealtimeModel
	}
	if reason, unsupported := IsOpenRouterUnsupportedRealtimeModel(model); unsupported {
		return nil, fmt.Errorf("%s: %w", reason, ErrUnsupportedCapability)
	}
	endpoint, err := p.endpoint(model)
	if err != nil {
		return nil, err
	}
	if IsOpenRouterGPTLiveModel(model) {
		return p.openGPTLive(ctx, cfg, model, endpoint)
	}
	return p.openGA(ctx, cfg, model, endpoint)
}

func (p OpenRouterProvider) openGPTLive(ctx context.Context, cfg SessionConfig, model, endpoint string) (Session, error) {
	if cfg.ScreenVideo && !cfg.TextOutputOnly {
		return nil, fmt.Errorf("openrouter realtime: %s over OpenRouter WebSocket does not support screen video (use the native openai provider for WebRTC screen sharing): %w", model, ErrUnsupportedCapability)
	}
	conn, resp, err := providerretry.Dial(ctx, dialerWithOpenRouterEvents(p.Dialer), endpoint, openRouterHeaders(cfg.APIKey))
	if err != nil {
		return nil, openRouterDialError(model, resp, err)
	}
	base := &openAISession{timeline: &liveTranscript{}, seen: make(map[string]bool)}
	if voice := strings.TrimSpace(cfg.Voice); voice != "" {
		// The alpha documents no voice option for GPT-Live's session.start.
		logging.Warnf("agent", "openrouter", "ignoring configured voice: model=%s voice=%s reason=not selectable for GPT-Live over OpenRouter", model, voice)
	}
	transport := newJSONWebSocketTransport(conn, "openrouter gpt-live", p.EventBuffer)
	ws := newDuplexSession(transport, "OpenRouter GPT-Live")
	ws.timeline = base.timeline
	base.liveTransport = ws

	live := &openRouterLiveSession{
		openAISession: base,
		sessionID:     cfg.SessionID,
	}
	transport.closeCause = openRouterCloseCause(&live.ready)
	start := buildOpenRouterGPTLiveStart(cfg)
	if err := ws.start(ctx, cfg, openRouterSampleRate, true, start, live.translate); err != nil {
		return nil, err
	}
	return live, nil
}

func buildOpenRouterGPTLiveStart(cfg SessionConfig) map[string]any {
	session := map[string]any{
		"delegation": map[string]string{"type": "client"},
	}
	if cfg.Instructions != "" {
		session["instructions"] = cfg.Instructions
	}
	return map[string]any{
		"type":     "session.start",
		"event_id": uuid.NewString(),
		"session":  session,
	}
}

type openRouterLiveSession struct {
	*openAISession
	ready     atomic.Bool
	mu        sync.RWMutex
	sessionID string
}

func (s *openRouterLiveSession) setSessionID(id string) {
	id = strings.TrimSpace(id)
	if id == "" {
		return
	}
	s.mu.Lock()
	s.sessionID = id
	s.mu.Unlock()
}

func (s *openRouterLiveSession) getSessionID() string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.sessionID
}

func (s *openRouterLiveSession) Info() SessionInfo {
	info := s.openAISession.Info()
	if id := s.getSessionID(); id != "" {
		info.ID = id
	}
	return info
}

func (s *openRouterLiveSession) translate(body []byte) []Event {
	var envelope struct {
		Type        string `json:"type"`
		SessionID   string `json:"session_id"`
		CostDollars any    `json:"cost_dollars"`
		DurationMS  any    `json:"duration_ms"`
		Session     struct {
			ID         string                `json:"id"`
			Delegation struct{ Type string } `json:"delegation"`
		} `json:"session"`
	}
	if err := json.Unmarshal(body, &envelope); err != nil {
		return []Event{{Kind: EventError, Error: fmt.Errorf("openrouter gpt-live: decode event: %w", err)}}
	}
	switch envelope.Type {
	case "openrouter.keepalive":
		return nil
	case "openrouter.session.started":
		id := firstNonEmpty(envelope.SessionID, envelope.Session.ID)
		s.setSessionID(id)
		logging.Infof("agent", "openrouter", "GPT-Live session started: session_id=%s", id)
		return nil
	case "openrouter.session.cost":
		logging.Infof("agent", "openrouter", "GPT-Live session cost: cost_dollars=%v duration_ms=%v", envelope.CostDollars, envelope.DurationMS)
		return nil
	case "session.started":
		if envelope.Session.ID != "" {
			s.setSessionID(envelope.Session.ID)
		} else if fallback := s.getSessionID(); fallback != "" && envelope.Session.Delegation.Type == "client" {
			s.ready.Store(true)
			return []Event{{Kind: EventReady, SessionID: fallback}}
		}
		events := s.openAISession.translate(body)
		if len(events) > 0 && events[0].Kind == EventReady {
			s.ready.Store(true)
		}
		return events
	case "error":
		err, ignored := parseOpenRouterErrorFrame(body)
		if ignored {
			return nil
		}
		var orErr *openRouterServerError
		if s.ready.Load() && errors.As(err, &orErr) {
			if orErr.nonFatal() {
				logging.Warnf("agent", "openrouter", "GPT-Live refused a client event: %v", orErr)
				return nil
			}
			err = openRouterSessionEnd(orErr.code, orErr)
		}
		return []Event{{Kind: EventError, Error: err}}
	default:
		return s.openAISession.translate(body)
	}
}

type openRouterGAProfile struct {
	transcription                   map[string]any
	supportsTextOnly                bool
	supportsCancel                  bool
	emitsSpeechEvents               bool
	speechStopExpectsResponse       bool
	serverAuthoritativeInterruption bool
	explicitToolContinuation        bool
}

func resolveOpenRouterGAProfile(model string) openRouterGAProfile {
	base := normalizeOpenRouterModelBase(model)
	switch {
	case strings.HasPrefix(base, "openai/gpt-realtime"), strings.HasPrefix(base, "gpt-realtime"):
		return openRouterGAProfile{
			transcription:             map[string]any{"model": "gpt-transcribe"},
			supportsTextOnly:          true,
			supportsCancel:            true,
			emitsSpeechEvents:         true,
			speechStopExpectsResponse: true,
			explicitToolContinuation:  true,
		}
	case strings.HasPrefix(base, "x-ai/grok-voice"), strings.HasPrefix(base, "grok-voice"):
		return openRouterGAProfile{
			transcription:             map[string]any{},
			supportsTextOnly:          false,
			supportsCancel:            true,
			emitsSpeechEvents:         true,
			speechStopExpectsResponse: false,
			explicitToolContinuation:  true,
		}
	case strings.HasPrefix(base, "elevenlabs/realtime-"):
		return openRouterGAProfile{
			transcription:             map[string]any{},
			supportsTextOnly:          true,
			supportsCancel:            true,
			emitsSpeechEvents:         true,
			speechStopExpectsResponse: true,
			explicitToolContinuation:  true,
		}
	case strings.HasPrefix(base, "qwen/"):
		return openRouterGAProfile{
			transcription:             nil,
			supportsTextOnly:          true,
			supportsCancel:            true,
			emitsSpeechEvents:         true,
			speechStopExpectsResponse: true,
			explicitToolContinuation:  true,
		}
	case isOpenRouterGeminiLiveModel(base):
		return openRouterGAProfile{
			transcription:                   map[string]any{},
			supportsTextOnly:                false,
			supportsCancel:                  false,
			emitsSpeechEvents:               false,
			speechStopExpectsResponse:       false,
			serverAuthoritativeInterruption: true,
			explicitToolContinuation:        false,
		}
	case strings.HasPrefix(base, "microsoft/"), strings.HasPrefix(base, "fish-audio/"):
		return openRouterGAProfile{
			transcription:             nil,
			supportsTextOnly:          true,
			supportsCancel:            true,
			emitsSpeechEvents:         true,
			speechStopExpectsResponse: true,
			explicitToolContinuation:  true,
		}
	default:
		return openRouterGAProfile{
			transcription:             map[string]any{},
			supportsTextOnly:          true,
			supportsCancel:            true,
			emitsSpeechEvents:         true,
			speechStopExpectsResponse: true,
			explicitToolContinuation:  true,
		}
	}
}

func cloneStringAnyMap(src map[string]any) map[string]any {
	if src == nil {
		return nil
	}
	dst := make(map[string]any, len(src))
	for k, v := range src {
		dst[k] = v
	}
	return dst
}

func buildOpenRouterGASessionUpdate(cfg SessionConfig, profile openRouterGAProfile, transcription map[string]any) map[string]any {
	outputModalities := []string{"audio"}
	if cfg.TextOutputOnly && profile.supportsTextOnly {
		outputModalities = []string{"text"}
	}
	audioInput := map[string]any{
		"format":         map[string]any{"type": "audio/pcm", "rate": openRouterSampleRate},
		"turn_detection": map[string]any{"type": "server_vad"},
	}
	if transcription != nil {
		audioInput["transcription"] = transcription
	}
	audioOutput := map[string]any{
		"format": map[string]any{"type": "audio/pcm", "rate": openRouterSampleRate},
	}
	if voice := strings.TrimSpace(cfg.Voice); voice != "" {
		audioOutput["voice"] = voice
	}
	session := map[string]any{
		"type":              "realtime",
		"output_modalities": outputModalities,
		"audio": map[string]any{
			"input":  audioInput,
			"output": audioOutput,
		},
	}
	if cfg.Instructions != "" {
		session["instructions"] = cfg.Instructions
	}
	if len(cfg.Tools) > 0 {
		tools := make([]map[string]any, 0, len(cfg.Tools))
		for _, tool := range cfg.Tools {
			params := tool.Parameters
			if len(bytes.TrimSpace(params)) == 0 {
				params = json.RawMessage(`{"type":"object"}`)
			}
			entry := map[string]any{
				"type":       "function",
				"name":       tool.Name,
				"parameters": params,
			}
			if tool.Description != "" {
				entry["description"] = tool.Description
			}
			tools = append(tools, entry)
		}
		session["tools"] = tools
	}
	return map[string]any{
		"type":    "session.update",
		"session": session,
	}
}

func (p OpenRouterProvider) openGA(ctx context.Context, cfg SessionConfig, model, endpoint string) (Session, error) {
	profile := resolveOpenRouterGAProfile(model)
	if cfg.ScreenVideo && !cfg.TextOutputOnly {
		return nil, fmt.Errorf("openrouter realtime: %s does not support screen video: %w", model, ErrUnsupportedCapability)
	}
	transcription := cloneStringAnyMap(profile.transcription)
	session, err := p.openGAAttempt(ctx, cfg, model, endpoint, profile, transcription)
	if err != nil {
		if transcription != nil && isOpenRouterRedialTranscriptionFallback(err) && ctx.Err() == nil {
			logging.Warnf("agent", "openrouter", "redialing realtime session without transcription after rejected setup: model=%s err=%v", model, err)
			return p.openGAAttempt(ctx, cfg, model, endpoint, profile, nil)
		}
		return nil, err
	}
	return session, nil
}

func (p OpenRouterProvider) openGAAttempt(
	ctx context.Context,
	cfg SessionConfig,
	model, endpoint string,
	profile openRouterGAProfile,
	transcription map[string]any,
) (Session, error) {
	conn, resp, err := providerretry.Dial(ctx, dialerWithOpenRouterEvents(p.Dialer), endpoint, openRouterHeaders(cfg.APIKey))
	if err != nil {
		return nil, openRouterDialError(model, resp, err)
	}
	transport := newJSONWebSocketTransport(conn, "openrouter realtime", p.EventBuffer)
	s := &openRouterGASession{
		jsonRealtimeSession: newJSONRealtimeSession(transport, newPCM16SessionInfo(cfg.SessionID, openRouterSampleRate, openRouterSampleRate, Capabilities{
			EmitsSpeechEvents:               profile.emitsSpeechEvents,
			SpeechStopExpectsResponse:       profile.speechStopExpectsResponse,
			ExplicitToolContinuation:        profile.explicitToolContinuation,
			ServerAuthoritativeInterruption: profile.serverAuthoritativeInterruption,
		})),
		transcripts: make(map[string]string),
		scope:       uuid.NewString()[:8],
	}
	transport.closeCause = openRouterCloseCause(&s.ready)
	transport.start(func(body []byte) []Event {
		event, ok := s.translate(body)
		if !ok {
			return nil
		}
		return []Event{event}
	})
	if err := s.writeJSON(ctx, buildOpenRouterGASessionUpdate(cfg, profile, transcription)); err != nil {
		_ = s.Close()
		return nil, err
	}
	if err := s.waitConfigured(ctx, cfg, model, profile, transcription); err != nil {
		_ = s.Close()
		return nil, err
	}
	if profile.supportsCancel {
		return &openRouterCancelableGASession{s}, nil
	}
	return s, nil
}

// openRouterCreateRetryDelay is the pause before repeating a rate-limited
// response.create.
var openRouterCreateRetryDelay = time.Second

var errOpenRouterStreamClosedBeforeReady = errors.New("openrouter realtime: event stream closed before session.updated")

type openRouterGASession struct {
	*jsonRealtimeSession
	scope        string // makes provider IDs unique across sessions
	ready        atomic.Bool
	transcriptMu sync.Mutex
	transcripts  map[string]string
	responseMu   sync.Mutex
	responseID   string
	creates      int  // response.create events not yet started or refused
	retried      bool // the pending response.create already is a retry
}

type openRouterCancelableGASession struct {
	*openRouterGASession
}

func (s *openRouterCancelableGASession) Interrupt(ctx context.Context, _ ResponseInterruption) error {
	return s.cancelResponse(ctx)
}

// CreateResponse tags the request so that a refusal can be told apart from a
// refused event that nobody is waiting on.
func (s *openRouterGASession) CreateResponse(ctx context.Context) error {
	s.responseMu.Lock()
	s.creates++
	s.retried = false
	s.responseMu.Unlock()
	return s.sendCreate(ctx)
}

func (s *openRouterGASession) sendCreate(ctx context.Context) error {
	return s.writeJSON(ctx, map[string]any{"type": "response.create", "event_id": openRouterCreatePrefix + uuid.NewString()})
}

// retryCreate repeats a rate-limited response.create once, after a pause. The
// caller keeps waiting for the same reply and need not know.
func (s *openRouterGASession) retryCreate() bool {
	s.responseMu.Lock()
	defer s.responseMu.Unlock()
	if s.retried {
		return false
	}
	s.retried = true
	s.creates++
	time.AfterFunc(openRouterCreateRetryDelay, func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		// A failed write also ends the read loop, which reports the cause.
		_ = s.sendCreate(ctx)
	})
	return true
}

// refuseCreate settles a refused response.create and reports whether another
// response was running or already requested, which explains the refusal when
// the upstream gives no code.
func (s *openRouterGASession) refuseCreate() (busy bool) {
	s.responseMu.Lock()
	defer s.responseMu.Unlock()
	s.creates = max(0, s.creates-1)
	return s.responseID != "" || s.creates > 0
}

func (s *openRouterGASession) setSessionID(id string) {
	id = strings.TrimSpace(id)
	if id == "" {
		return
	}
	s.infoMu.Lock()
	s.info.ID = id
	s.infoMu.Unlock()
}

func (s *openRouterGASession) waitConfigured(
	ctx context.Context,
	cfg SessionConfig,
	model string,
	profile openRouterGAProfile,
	transcription map[string]any,
) error {
	timer := time.NewTimer(15 * time.Second)
	defer timer.Stop()
	errsCh := s.jsonWebSocketTransport.errs
	canRetryInBand := transcription != nil
	var pendingTransportErr error
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-timer.C:
			return fmt.Errorf("openrouter realtime: timed out waiting for session.updated: %w", context.DeadlineExceeded)
		case err, ok := <-errsCh:
			errsCh = nil
			if ok && err != nil {
				pendingTransportErr = err
			}
			// Drain buffered s.events before returning so a structured error frame
			// sent immediately prior to peer socket close is preserved.
		case event, ok := <-s.events:
			if !ok {
				if pendingTransportErr != nil {
					return pendingTransportErr
				}
				return errOpenRouterStreamClosedBeforeReady
			}
			if event.Kind == EventError {
				var orErr *openRouterServerError
				if canRetryInBand && errors.As(event.Error, &orErr) && isOpenRouterInBandTranscriptionFallback(orErr) {
					canRetryInBand = false
					s.failure.forget(event.Error)
					logging.Warnf("agent", "openrouter", "retrying session.update without transcription: model=%s code=%s param=%s err=%v", model, orErr.code, orErr.param, orErr)
					if writeErr := s.writeJSON(ctx, buildOpenRouterGASessionUpdate(cfg, profile, nil)); writeErr != nil {
						return fmt.Errorf("%w: %v", errOpenRouterStreamClosedBeforeReady, writeErr)
					}
					continue
				}
				return event.Error
			}
			if event.Kind == EventReady {
				s.setSessionID(event.SessionID)
				return nil
			}
		}
	}
}

func isOpenRouterInBandTranscriptionFallback(orErr *openRouterServerError) bool {
	if orErr == nil {
		return false
	}
	code := strings.ToLower(strings.TrimSpace(orErr.code))
	if code == "client_frame_rejected" {
		return false
	}
	switch code {
	case "unpriced_option", "unsupported_option", "invalid_session", "unknown_parameter":
		return true
	}
	if strings.Contains(strings.ToLower(orErr.param), "transcription") {
		return true
	}
	return code == "invalid_request_error" && strings.Contains(strings.ToLower(orErr.message), "transcription")
}

func isOpenRouterRedialTranscriptionFallback(err error) bool {
	if err == nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	var orErr *openRouterServerError
	if errors.As(err, &orErr) {
		return strings.EqualFold(strings.TrimSpace(orErr.code), "client_frame_rejected") ||
			strings.Contains(strings.ToLower(orErr.message), "client_frame_rejected")
	}
	var statusErr interface{ HTTPStatusCode() int }
	if errors.As(err, &statusErr) {
		return false
	}
	var closeErr *websocket.CloseError
	if errors.As(err, &closeErr) {
		return true
	}
	return errors.Is(err, errOpenRouterStreamClosedBeforeReady)
}

func (s *openRouterGASession) cumulativeUserTranscriptDelta(frame xAIInputTranscription) (Event, bool) {
	key := frame.itemKey()
	s.transcriptMu.Lock()
	previous := s.transcripts[key]
	s.transcripts[key] = frame.Transcript
	s.transcriptMu.Unlock()
	delta := frame.Transcript
	if previous != "" {
		if strings.HasPrefix(frame.Transcript, previous) {
			delta = frame.Transcript[len(previous):]
		} else {
			delta = ""
		}
	}
	if delta == "" {
		return Event{}, false
	}
	return Event{
		Kind:       EventTranscriptDelta,
		ItemID:     frame.ItemID,
		Sequence:   normalizedSequence(frame.Sequence, frame.SequenceNumber),
		Role:       "user",
		Text:       delta,
		TextSource: "audio",
	}, true
}

// scoped qualifies an upstream ID. Some upstreams restart their counters in
// every session (ElevenLabs items, Gemini responses), while conversation
// history identifies rows by these IDs across sessions. Call IDs stay as they
// are because they are sent back with the tool result.
func (s *openRouterGASession) scoped(id string) string {
	if id == "" {
		return ""
	}
	return id + "-" + s.scope
}

func (s *openRouterGASession) translate(body []byte) (Event, bool) {
	event, ok := s.trackResponse(body)
	if ok {
		event.ItemID = s.scoped(event.ItemID)
		event.PreviousItemID = s.scoped(event.PreviousItemID)
		event.ResponseID = s.scoped(event.ResponseID)
	}
	return event, ok
}

func (s *openRouterGASession) trackResponse(body []byte) (Event, bool) {
	event, ok := s.translateRaw(body)
	if !ok {
		return Event{}, false
	}
	s.responseMu.Lock()
	defer s.responseMu.Unlock()
	switch event.Kind {
	case EventResponseStarted:
		s.creates = max(0, s.creates-1)
		if event.ResponseID != "" {
			s.responseID = event.ResponseID
		} else {
			event.ResponseID = s.responseID
		}
	case EventToolCall, EventAudio, EventInterruption, EventResponseDone, EventResponseCancelled, EventResponseRejected:
		if event.ResponseID == "" {
			event.ResponseID = s.responseID
		}
	case EventTranscriptDelta, EventTranscriptFinal:
		if event.Role != "user" && event.ResponseID == "" {
			event.ResponseID = s.responseID
		}
	case EventError:
		if event.ResponseID == "" && event.Status != "" {
			event.ResponseID = s.responseID
		}
	}
	if event.Kind == EventResponseDone || event.Kind == EventResponseCancelled || (event.Kind == EventError && event.Status != "") {
		s.responseID = ""
	}
	if event.Kind == EventResponseCancelled && event.ResponseID == "" {
		return Event{}, false
	}
	return event, true
}

func (s *openRouterGASession) translateRaw(body []byte) (Event, bool) {
	var envelope struct {
		Type string `json:"type"`
	}
	if err := json.Unmarshal(body, &envelope); err != nil {
		return Event{Kind: EventError, Error: fmt.Errorf("openrouter realtime: decode event: %w", err)}, true
	}
	switch envelope.Type {
	case "openrouter.keepalive":
		return Event{}, false
	case "openrouter.session.started":
		var event struct {
			SessionID string `json:"session_id"`
			Session   struct {
				ID string `json:"id"`
			} `json:"session"`
		}
		if err := json.Unmarshal(body, &event); err != nil {
			return Event{Kind: EventError, Error: err}, true
		}
		id := firstNonEmpty(event.SessionID, event.Session.ID)
		s.setSessionID(id)
		logging.Infof("agent", "openrouter", "realtime session started: session_id=%s", id)
		return Event{}, false
	case "openrouter.session.cost":
		var event struct {
			CostDollars any `json:"cost_dollars"`
			DurationMS  any `json:"duration_ms"`
		}
		if err := json.Unmarshal(body, &event); err != nil {
			return Event{Kind: EventError, Error: err}, true
		}
		logging.Infof("agent", "openrouter", "realtime session cost: cost_dollars=%v duration_ms=%v", event.CostDollars, event.DurationMS)
		return Event{}, false
	case "session.created", "conversation.created":
		var event struct {
			Session struct {
				ID string `json:"id"`
			} `json:"session"`
			Conversation struct {
				ID string `json:"id"`
			} `json:"conversation"`
		}
		if err := json.Unmarshal(body, &event); err != nil {
			return Event{Kind: EventError, Error: err}, true
		}
		s.setSessionID(firstNonEmpty(event.Session.ID, event.Conversation.ID))
		return Event{}, false
	case "session.updated":
		var event struct {
			Session struct {
				ID string `json:"id"`
			} `json:"session"`
		}
		if err := json.Unmarshal(body, &event); err != nil {
			return Event{Kind: EventError, Error: err}, true
		}
		s.setSessionID(event.Session.ID)
		s.ready.Store(true)
		return Event{Kind: EventReady, SessionID: event.Session.ID}, true
	case "input_audio_buffer.speech_started":
		var event struct {
			ItemID       string `json:"item_id"`
			AudioStartMS int    `json:"audio_start_ms"`
		}
		if err := json.Unmarshal(body, &event); err != nil {
			return Event{Kind: EventError, Error: err}, true
		}
		return Event{Kind: EventSpeechStarted, ItemID: event.ItemID, AudioStartMS: event.AudioStartMS}, true
	case "input_audio_buffer.speech_stopped":
		var event struct {
			ItemID     string `json:"item_id"`
			AudioEndMS int    `json:"audio_end_ms"`
		}
		if err := json.Unmarshal(body, &event); err != nil {
			return Event{Kind: EventError, Error: err}, true
		}
		return Event{Kind: EventSpeechStopped, ItemID: event.ItemID, AudioEndMS: event.AudioEndMS}, true
	case "input_audio_buffer.committed":
		var event struct {
			ItemID         string `json:"item_id"`
			PreviousItemID string `json:"previous_item_id"`
		}
		if err := json.Unmarshal(body, &event); err != nil {
			return Event{Kind: EventError, Error: err}, true
		}
		return Event{Kind: EventInputCommitted, ItemID: event.ItemID, PreviousItemID: event.PreviousItemID}, true
	case "conversation.item.input_audio_transcription.delta":
		var event struct {
			Delta          string `json:"delta"`
			ItemID         string `json:"item_id"`
			Sequence       uint64 `json:"sequence"`
			SequenceNumber uint64 `json:"sequence_number"`
		}
		if err := json.Unmarshal(body, &event); err != nil {
			return Event{Kind: EventError, Error: err}, true
		}
		return Event{
			Kind:       EventTranscriptDelta,
			ItemID:     event.ItemID,
			Sequence:   normalizedSequence(event.Sequence, event.SequenceNumber),
			Role:       "user",
			Text:       event.Delta,
			TextSource: "audio",
		}, true
	case "conversation.item.input_audio_transcription.updated":
		var update xAIInputTranscription
		if err := json.Unmarshal(body, &update); err != nil {
			return Event{Kind: EventError, Error: err}, true
		}
		return s.cumulativeUserTranscriptDelta(update)
	case "conversation.item.input_audio_transcription.completed":
		var completed xAIInputTranscription
		if err := json.Unmarshal(body, &completed); err != nil {
			return Event{Kind: EventError, Error: err}, true
		}
		if completed.Status != "" && completed.Status != "completed" {
			return s.cumulativeUserTranscriptDelta(completed)
		}
		s.transcriptMu.Lock()
		delete(s.transcripts, completed.itemKey())
		s.transcriptMu.Unlock()
		return Event{
			Kind:       EventTranscriptFinal,
			ItemID:     completed.ItemID,
			Sequence:   normalizedSequence(completed.Sequence, completed.SequenceNumber),
			Role:       "user",
			Text:       completed.Transcript,
			TextSource: "audio",
			Final:      true,
		}, true
	case "conversation.item.input_audio_transcription.failed":
		var event struct {
			ItemID string `json:"item_id"`
			Error  struct {
				Code    json.RawMessage `json:"code"`
				Message string          `json:"message"`
			} `json:"error"`
		}
		if err := json.Unmarshal(body, &event); err != nil {
			return Event{Kind: EventError, Error: err}, true
		}
		code := parseJSONStringOrScalar(event.Error.Code)
		err := errors.New(event.Error.Message)
		if code != "" {
			err = fmt.Errorf("%s: %w", code, err)
		}
		return Event{Kind: EventTranscriptFailed, ItemID: event.ItemID, Role: "user", TextSource: "audio", Error: err}, true
	case "response.created":
		var event struct {
			Response struct {
				ID string `json:"id"`
			} `json:"response"`
		}
		if err := json.Unmarshal(body, &event); err != nil {
			return Event{Kind: EventError, Error: err}, true
		}
		return Event{Kind: EventResponseStarted, ResponseID: event.Response.ID}, true
	case "response.output_text.delta", "response.text.delta":
		var event struct {
			Delta          string `json:"delta"`
			ResponseID     string `json:"response_id"`
			ItemID         string `json:"item_id"`
			Sequence       uint64 `json:"sequence"`
			SequenceNumber uint64 `json:"sequence_number"`
		}
		if err := json.Unmarshal(body, &event); err != nil {
			return Event{Kind: EventError, Error: err}, true
		}
		return Event{
			Kind:       EventTranscriptDelta,
			ResponseID: event.ResponseID,
			ItemID:     event.ItemID,
			Sequence:   normalizedSequence(event.Sequence, event.SequenceNumber),
			Role:       "assistant",
			Text:       event.Delta,
			TextSource: "text",
		}, true
	case "response.output_text.done", "response.text.done":
		var event struct {
			Text           string `json:"text"`
			ResponseID     string `json:"response_id"`
			ItemID         string `json:"item_id"`
			Sequence       uint64 `json:"sequence"`
			SequenceNumber uint64 `json:"sequence_number"`
		}
		if err := json.Unmarshal(body, &event); err != nil {
			return Event{Kind: EventError, Error: err}, true
		}
		if event.Text == "" {
			return Event{}, false
		}
		return Event{
			Kind:       EventTranscriptFinal,
			ResponseID: event.ResponseID,
			ItemID:     event.ItemID,
			Sequence:   normalizedSequence(event.Sequence, event.SequenceNumber),
			Role:       "assistant",
			Text:       event.Text,
			TextSource: "text",
			Final:      true,
		}, true
	case "response.output_audio_transcript.delta", "response.audio_transcript.delta":
		var event struct {
			Delta          string `json:"delta"`
			ResponseID     string `json:"response_id"`
			ItemID         string `json:"item_id"`
			Sequence       uint64 `json:"sequence"`
			SequenceNumber uint64 `json:"sequence_number"`
		}
		if err := json.Unmarshal(body, &event); err != nil {
			return Event{Kind: EventError, Error: err}, true
		}
		return Event{
			Kind:       EventTranscriptDelta,
			ResponseID: event.ResponseID,
			ItemID:     event.ItemID,
			Sequence:   normalizedSequence(event.Sequence, event.SequenceNumber),
			Role:       "assistant",
			Text:       event.Delta,
			TextSource: "audio",
		}, true
	case "response.output_audio_transcript.done", "response.audio_transcript.done":
		var event struct {
			Transcript     string `json:"transcript"`
			ResponseID     string `json:"response_id"`
			ItemID         string `json:"item_id"`
			Sequence       uint64 `json:"sequence"`
			SequenceNumber uint64 `json:"sequence_number"`
		}
		if err := json.Unmarshal(body, &event); err != nil {
			return Event{Kind: EventError, Error: err}, true
		}
		return Event{
			Kind:       EventTranscriptFinal,
			ResponseID: event.ResponseID,
			ItemID:     event.ItemID,
			Sequence:   normalizedSequence(event.Sequence, event.SequenceNumber),
			Role:       "assistant",
			Text:       event.Transcript,
			TextSource: "audio",
			Final:      true,
		}, true
	case "response.output_audio.delta", "response.audio.delta":
		var event struct {
			Delta          string `json:"delta"`
			ResponseID     string `json:"response_id"`
			ItemID         string `json:"item_id"`
			Sequence       uint64 `json:"sequence"`
			SequenceNumber uint64 `json:"sequence_number"`
		}
		if err := json.Unmarshal(body, &event); err != nil {
			return Event{Kind: EventError, Error: err}, true
		}
		if event.Delta == "" {
			return Event{}, false
		}
		pcm, err := base64.StdEncoding.DecodeString(event.Delta)
		if err != nil {
			return Event{Kind: EventError, Error: fmt.Errorf("openrouter realtime: decode audio delta: %w", err)}, true
		}
		return Event{
			Kind:       EventAudio,
			ResponseID: event.ResponseID,
			ItemID:     event.ItemID,
			Sequence:   normalizedSequence(event.Sequence, event.SequenceNumber),
			PCM:        pcm,
		}, true
	case "response.function_call_arguments.done":
		var event struct {
			ResponseID     string `json:"response_id"`
			ItemID         string `json:"item_id"`
			CallID         string `json:"call_id"`
			Name           string `json:"name"`
			Arguments      string `json:"arguments"`
			Sequence       uint64 `json:"sequence"`
			SequenceNumber uint64 `json:"sequence_number"`
		}
		if err := json.Unmarshal(body, &event); err != nil {
			return Event{Kind: EventError, Error: err}, true
		}
		return Event{
			Kind:       EventToolCall,
			ResponseID: event.ResponseID,
			ItemID:     event.ItemID,
			Sequence:   normalizedSequence(event.Sequence, event.SequenceNumber),
			CallID:     event.CallID,
			Name:       event.Name,
			Arguments:  event.Arguments,
		}, true
	case "response.done":
		var event struct {
			Response struct {
				ID     string `json:"id"`
				Status string `json:"status"`
				Usage  *struct {
					InputTokens  int `json:"input_tokens"`
					OutputTokens int `json:"output_tokens"`
					TotalTokens  int `json:"total_tokens"`
				} `json:"usage"`
			} `json:"response"`
		}
		if err := json.Unmarshal(body, &event); err != nil {
			return Event{Kind: EventError, Error: err}, true
		}
		var usage Usage
		if event.Response.Usage != nil {
			usage = Usage{
				InputTokens:  event.Response.Usage.InputTokens,
				OutputTokens: event.Response.Usage.OutputTokens,
				TotalTokens:  event.Response.Usage.TotalTokens,
			}
		}
		return terminalResponseEvent("openrouter", event.Response.ID, event.Response.Status, usage), true
	case "conversation.item.truncated", "response.cancelled", "response.canceled":
		return Event{Kind: EventInterruption, At: "assistant"}, true
	case "error":
		err, ignored := parseOpenRouterErrorFrame(body)
		if ignored {
			return Event{}, false
		}
		var orErr *openRouterServerError
		if errors.As(err, &orErr) {
			if isStepFunIdleCancelError(orErr.code, orErr.message) {
				return Event{Kind: EventResponseCancelled}, true
			}
			// During setup every refusal matters: waitConfigured decides.
			if s.ready.Load() {
				return s.translateServerError(orErr)
			}
		}
		return Event{Kind: EventError, Error: err}, true
	default:
		return Event{}, false
	}
}

// translateServerError separates a refused client event, which leaves the
// session open, from an error that ends it. A response.create refused for good
// is an error too: the reply it asked for will never come, and later requests
// would be refused the same way, so the caller must hear about it.
func (s *openRouterGASession) translateServerError(err *openRouterServerError) (Event, bool) {
	refusedCreate := strings.HasPrefix(err.eventID, openRouterCreatePrefix)
	busy := refusedCreate && s.refuseCreate()
	// OpenAI-shaped upstreams report recoverable client mistakes this way.
	// If one does end the session, the socket close still reports it.
	recoverable := err.nonFatal() || strings.EqualFold(err.errType, "invalid_request_error") && !strings.EqualFold(err.code, "client_frame_rejected")
	if err.activeResponseConflict() || recoverable && busy {
		return Event{Kind: EventResponseRejected, Error: err}, true
	}
	if refusedCreate && strings.EqualFold(err.code, "rate_limit_exceeded") && s.retryCreate() {
		logging.Warnf("agent", "openrouter", "retrying a rate-limited response request: %v", err)
		return Event{}, false
	}
	if recoverable && !refusedCreate {
		logging.Warnf("agent", "openrouter", "realtime client event refused: %v", err)
		return Event{}, false
	}
	return Event{Kind: EventError, Error: openRouterSessionEnd(err.code, err)}, true
}

type openRouterServerError struct {
	*providerFrameError
	eventID string
	errType string
	code    string
	param   string
	message string
}

func (e *openRouterServerError) ProviderErrorCode() string { return e.code }

// nonFatal reports the codes OpenRouter documents as refusing one client event
// while keeping the session open.
func (e *openRouterServerError) nonFatal() bool {
	switch strings.ToLower(e.code) {
	case "unsupported_option", "unpriced_option", "unsupported_event", "unsupported_item",
		"invalid_item", "invalid_session", "session_already_configured":
		return true
	}
	return false
}

// activeResponseConflict reports a response.create that lost a race with a
// response the provider had already started. Not every upstream sends a code.
func (e *openRouterServerError) activeResponseConflict() bool {
	message := strings.ToLower(e.message)
	return strings.EqualFold(e.code, "conversation_already_has_active_response") ||
		strings.Contains(message, "already has an active response") ||
		strings.Contains(message, "another response is in progress")
}

func parseOpenRouterErrorFrame(body []byte) (error, bool) {
	var event struct {
		Error struct {
			Type    string          `json:"type"`
			Code    json.RawMessage `json:"code"`
			Status  json.RawMessage `json:"status"`
			Message string          `json:"message"`
			Param   string          `json:"param"`
			EventID string          `json:"event_id"`
		} `json:"error"`
	}
	if err := json.Unmarshal(body, &event); err != nil {
		return err, false
	}
	code := parseJSONStringOrScalar(event.Error.Code)
	if strings.EqualFold(code, "session_option_ignored") {
		logging.Warnf("agent", "openrouter", "realtime session option ignored: param=%s message=%s", event.Error.Param, event.Error.Message)
		return nil, true
	}
	rawMessage := strings.TrimSpace(event.Error.Message)
	message := rawMessage
	if message == "" {
		message = "OpenRouter realtime server error"
	}
	var details []string
	if event.Error.Type != "" {
		details = append(details, "type="+event.Error.Type)
	}
	if code != "" {
		details = append(details, "code="+code)
	}
	if event.Error.Param != "" {
		details = append(details, "param="+event.Error.Param)
	}
	if event.Error.EventID != "" {
		details = append(details, "event_id="+event.Error.EventID)
	}
	if len(details) > 0 {
		message += " (" + strings.Join(details, ", ") + ")"
	}
	if isSessionIdleCloseMessage(message) {
		return classifyServerErrorMessage(message), false
	}
	status := providerretry.JSONStatus(body)
	rawStatus := parseJSONStringOrScalar(event.Error.Status)
	switch strings.ToLower(code) {
	case "rate_limited", "rate_limit_exceeded", "rate_limit", "too_many_requests", "429":
		status = http.StatusTooManyRequests
	case "insufficient_credits", "insufficient_quota", "payment_required", "billing_hard_limit_reached", "402":
		status = http.StatusPaymentRequired
	}
	switch {
	case strings.EqualFold(rawStatus, "402"), strings.EqualFold(event.Error.Type, "insufficient_credits"):
		status = http.StatusPaymentRequired
	case strings.EqualFold(rawStatus, "429"), strings.EqualFold(event.Error.Type, "rate_limited"):
		status = http.StatusTooManyRequests
	}
	baseErr, ok := providerServerError(body, message).(*providerFrameError)
	if !ok {
		return providerServerError(body, message), false
	}
	baseErr.status = status
	return &openRouterServerError{
		providerFrameError: baseErr,
		eventID:            event.Error.EventID,
		errType:            event.Error.Type,
		code:               code,
		param:              event.Error.Param,
		message:            message,
	}, false
}

// openRouterSessionEnd marks the endings of a healthy session: OpenRouter's
// session timer, lost spend hold or deploy, all of which it documents as
// "reconnect", and its idle timer. Other errors are returned unchanged.
func openRouterSessionEnd(reason string, err error) error {
	reason = strings.ToLower(reason)
	switch {
	case strings.Contains(reason, "max_session_duration"),
		strings.Contains(reason, "reservation_expired"),
		strings.Contains(reason, "server_restart"):
		return fmt.Errorf("%w: %w", ErrSessionRotated, err)
	case strings.Contains(reason, "idle_timeout"):
		return fmt.Errorf("%w: %w", ErrSessionIdleTimeout, err)
	}
	return err
}

// openRouterCloseCause reads the close reason before the close code, because a
// session timer closes with the normal code 1000. Until the session is ready
// nothing can be renewed, and reporting a renewal would reconnect in a loop.
func openRouterCloseCause(ready *atomic.Bool) func(error) error {
	return func(err error) error {
		var closeErr *websocket.CloseError
		if ready.Load() && errors.As(err, &closeErr) {
			if ended := openRouterSessionEnd(closeErr.Text, err); ended != err {
				return ended
			}
		}
		return classifyOpenRouterTransportError(transportCloseCause(err))
	}
}

func classifyOpenRouterTransportError(err error) error {
	if err == nil {
		return nil
	}
	err = classifyTransportError(err)
	if errors.Is(err, ErrSessionIdleTimeout) {
		return err
	}
	var closeErr *websocket.CloseError
	if !errors.As(err, &closeErr) {
		return err
	}
	text := strings.ToLower(strings.TrimSpace(closeErr.Text))
	switch {
	case strings.Contains(text, "insufficient_credits"),
		strings.Contains(text, "insufficient_quota"),
		strings.Contains(text, "payment_required"):
		return &providerFrameError{error: err, status: http.StatusPaymentRequired}
	case strings.Contains(text, "rate_limited"),
		strings.Contains(text, "rate_limit"),
		closeErr.Code == websocket.CloseTryAgainLater:
		return &providerFrameError{error: err, status: http.StatusTooManyRequests}
	default:
		return err
	}
}

func parseJSONStringOrScalar(raw json.RawMessage) string {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || string(raw) == "null" {
		return ""
	}
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return strings.TrimSpace(s)
	}
	return strings.TrimSpace(string(raw))
}

var _ Provider = OpenRouterProvider{}
var _ TextSession = (*openRouterGASession)(nil)
var _ ContextReplayer = (*openRouterGASession)(nil)
var _ ToolResultSender = (*openRouterGASession)(nil)
var _ TurnCommitter = (*openRouterGASession)(nil)
var _ ResponseInterrupter = (*openRouterCancelableGASession)(nil)
var _ TextSession = (*openRouterLiveSession)(nil)
var _ CommentarySender = (*openRouterLiveSession)(nil)
