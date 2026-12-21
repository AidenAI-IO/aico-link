package realtimevoice

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"sync"

	"aico-agent/internal/providerretry"

	"github.com/gorilla/websocket"
)

const (
	DefaultStepFunRealtimeEndpoint = "wss://api.stepfun.com/v1/realtime"
	DefaultStepFunRealtimeModel    = "stepaudio-3-realtime"
	DefaultStepFunRealtimeVoice    = "jingdiannvsheng"
	stepFunSampleRate              = 24000
)

// StepFunProvider is the StepAudio Realtime adapter. It speaks the
// OpenAI-style event protocol and exposes only the daemon's delegate
// function; it has no native Live delegation channel.
type StepFunProvider struct {
	Endpoint    string
	Dialer      *websocket.Dialer
	EventBuffer int
}

func (p StepFunProvider) Open(ctx context.Context, cfg SessionConfig) (Session, error) {
	if strings.TrimSpace(cfg.APIKey) == "" {
		return nil, errors.New("stepfun realtime: APIKey is required")
	}
	// StepFun documents modalities as fixed to text+audio, so a text-only
	// session cannot be requested without still producing speech.
	if cfg.TextOutputOnly {
		return nil, fmt.Errorf("stepfun realtime: text-only output: %w", ErrUnsupportedCapability)
	}
	model := strings.TrimSpace(cfg.Model)
	if model == "" {
		model = DefaultStepFunRealtimeModel
	}
	endpoint, err := p.endpoint(model)
	if err != nil {
		return nil, err
	}
	d := p.Dialer
	if d == nil {
		d = websocket.DefaultDialer
	}
	conn, resp, err := providerretry.Dial(ctx, d, endpoint, map[string][]string{
		"Authorization": {bearer(cfg.APIKey)},
	})
	if err != nil {
		return nil, dialError("stepfun realtime", resp, err)
	}
	transport := newJSONWebSocketTransport(conn, "stepfun realtime", p.EventBuffer)
	s := &stepFunSession{
		jsonRealtimeSession: newJSONRealtimeSession(transport, newPCM16SessionInfo(cfg.SessionID, stepFunSampleRate, stepFunSampleRate, Capabilities{
			EmitsSpeechEvents:         true,
			SpeechStopExpectsResponse: true,
			ExplicitToolContinuation:  true,
		})),
	}
	transport.start(func(body []byte) []Event {
		event, ok := s.translate(body)
		if !ok {
			return nil
		}
		return []Event{event}
	})
	if err := s.waitReady(ctx, 1); err != nil {
		_ = s.Close()
		return nil, err
	}
	if err := s.writeJSON(ctx, buildStepFunSessionUpdate(cfg)); err != nil {
		_ = s.Close()
		return nil, err
	}
	if err := s.waitReady(ctx, 1); err != nil {
		_ = s.Close()
		return nil, err
	}
	return s, nil
}

func (p StepFunProvider) endpoint(model string) (string, error) {
	raw := strings.TrimSpace(p.Endpoint)
	if raw == "" {
		raw = DefaultStepFunRealtimeEndpoint
	}
	u, err := url.Parse(raw)
	if err != nil {
		return "", fmt.Errorf("stepfun realtime: parse endpoint: %w", err)
	}
	switch strings.ToLower(u.Scheme) {
	case "http":
		u.Scheme = "ws"
	case "https":
		u.Scheme = "wss"
	case "ws", "wss":
	default:
		return "", fmt.Errorf("stepfun realtime: endpoint must use ws:// or https://, got %q", u.Scheme)
	}
	if u.Path == "" || u.Path == "/" {
		u.Path = "/v1/realtime"
	}
	q := u.Query()
	q.Set("model", model)
	u.RawQuery = q.Encode()
	return u.String(), nil
}

type stepFunSessionUpdate struct {
	Type    string                 `json:"type"`
	Session stepFunSessionSettings `json:"session"`
}

type stepFunSessionSettings struct {
	Modalities        []string          `json:"modalities"`
	Instructions      string            `json:"instructions,omitempty"`
	Voice             string            `json:"voice,omitempty"`
	InputAudioFormat  string            `json:"input_audio_format"`
	OutputAudioFormat string            `json:"output_audio_format"`
	TurnDetection     stepFunTurnDetect `json:"turn_detection"`
	Tools             []stepFunTool     `json:"tools,omitempty"`
}

type stepFunTurnDetect struct {
	Type                     string `json:"type"`
	PrefixPaddingMS          int    `json:"prefix_padding_ms"`
	SilenceDurationMS        int    `json:"silence_duration_ms"`
	EnergyAwakenessThreshold int    `json:"energy_awakeness_threshold"`
}

type stepFunTool struct {
	Type     string              `json:"type"`
	Function stepFunToolFunction `json:"function"`
}

type stepFunToolFunction struct {
	Name        string          `json:"name"`
	Description string          `json:"description,omitempty"`
	Parameters  json.RawMessage `json:"parameters,omitempty"`
}

func buildStepFunSessionUpdate(cfg SessionConfig) stepFunSessionUpdate {
	voice := strings.TrimSpace(cfg.Voice)
	if voice == "" {
		voice = DefaultStepFunRealtimeVoice
	}
	settings := stepFunSessionSettings{
		Modalities:        []string{"text", "audio"},
		Instructions:      cfg.Instructions,
		Voice:             voice,
		InputAudioFormat:  "pcm16",
		OutputAudioFormat: "pcm16",
		TurnDetection: stepFunTurnDetect{
			Type:                     "server_vad",
			PrefixPaddingMS:          500,
			SilenceDurationMS:        100,
			EnergyAwakenessThreshold: 2500,
		},
	}
	for _, tool := range cfg.Tools {
		params := tool.Parameters
		if len(params) == 0 {
			params = json.RawMessage(`{"type":"object"}`)
		}
		settings.Tools = append(settings.Tools, stepFunTool{
			Type: "function",
			Function: stepFunToolFunction{
				Name: tool.Name, Description: tool.Description, Parameters: params,
			},
		})
	}
	return stepFunSessionUpdate{Type: "session.update", Session: settings}
}

type stepFunSession struct {
	*jsonRealtimeSession
	responseMu sync.Mutex
	responseID string
}

func (s *stepFunSession) Interrupt(ctx context.Context, _ ResponseInterruption) error {
	return s.cancelResponse(ctx)
}

// ReplayContext sends assistant history as input_text. StepFun accepts text
// history items but cannot populate assistant audio, and output_text is not
// part of the conversation-item content types used for replay.
func (s *stepFunSession) ReplayContext(ctx context.Context, items []ContextItem) error {
	for _, item := range items {
		payload := contextItemPayload(item)
		if item.Type == "message" && item.Role == "assistant" {
			payload["content"] = []map[string]string{{"type": "input_text", "text": item.Content}}
		}
		if err := s.writeJSON(ctx, map[string]any{
			"type": "conversation.item.create",
			"item": payload,
		}); err != nil {
			return err
		}
	}
	return nil
}

func (s *stepFunSession) translate(body []byte) (Event, bool) {
	event, ok := translateStepFunEvent(body)
	if !ok {
		return event, false
	}
	s.responseMu.Lock()
	defer s.responseMu.Unlock()
	switch event.Kind {
	case EventResponseStarted:
		if event.ResponseID != "" {
			s.responseID = event.ResponseID
		} else {
			event.ResponseID = s.responseID
		}
	case EventToolCall, EventAudio, EventInterruption, EventResponseDone, EventResponseCancelled:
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
	// An idle cancel after the previous turn already cleared the tracked ID
	// must not surface as an anonymous terminal event. The daemon treats that
	// as the end of a pending user turn.
	if event.Kind == EventResponseCancelled && event.ResponseID == "" {
		return Event{}, false
	}
	return event, true
}

func translateStepFunEvent(body []byte) (Event, bool) {
	var envelope struct {
		Type string `json:"type"`
	}
	if err := json.Unmarshal(body, &envelope); err != nil {
		return Event{Kind: EventError, Error: fmt.Errorf("stepfun realtime: decode event: %w", err)}, true
	}
	switch envelope.Type {
	case "session.created", "session.updated":
		var event struct {
			Session struct {
				ID string `json:"id"`
			} `json:"session"`
		}
		if err := json.Unmarshal(body, &event); err != nil {
			return Event{Kind: EventError, Error: err}, true
		}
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
		return Event{Kind: EventTranscriptDelta, ItemID: event.ItemID, Sequence: normalizedSequence(event.Sequence, event.SequenceNumber), Role: "user", Text: event.Delta, TextSource: "audio"}, true
	case "conversation.item.input_audio_transcription.completed":
		var event struct {
			Transcript     string `json:"transcript"`
			ItemID         string `json:"item_id"`
			Sequence       uint64 `json:"sequence"`
			SequenceNumber uint64 `json:"sequence_number"`
		}
		if err := json.Unmarshal(body, &event); err != nil {
			return Event{Kind: EventError, Error: err}, true
		}
		return Event{Kind: EventTranscriptFinal, ItemID: event.ItemID, Sequence: normalizedSequence(event.Sequence, event.SequenceNumber), Role: "user", Text: event.Transcript, TextSource: "audio", Final: true}, true
	case "conversation.item.input_audio_transcription.failed":
		var event struct {
			ItemID string `json:"item_id"`
			Error  struct {
				Code    string `json:"code"`
				Message string `json:"message"`
			} `json:"error"`
		}
		if err := json.Unmarshal(body, &event); err != nil {
			return Event{Kind: EventError, Error: err}, true
		}
		err := errors.New(event.Error.Message)
		if event.Error.Code != "" {
			err = fmt.Errorf("%s: %w", event.Error.Code, err)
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
	case "response.text.delta", "response.output_text.delta":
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
		return Event{Kind: EventTranscriptDelta, ResponseID: event.ResponseID, ItemID: event.ItemID, Sequence: normalizedSequence(event.Sequence, event.SequenceNumber), Role: "assistant", Text: event.Delta, TextSource: "text"}, true
	case "response.audio_transcript.delta", "response.output_audio_transcript.delta":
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
		return Event{Kind: EventTranscriptDelta, ResponseID: event.ResponseID, ItemID: event.ItemID, Sequence: normalizedSequence(event.Sequence, event.SequenceNumber), Role: "assistant", Text: event.Delta, TextSource: "audio"}, true
	case "response.audio_transcript.done", "response.output_audio_transcript.done":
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
		return Event{Kind: EventTranscriptFinal, ResponseID: event.ResponseID, ItemID: event.ItemID, Sequence: normalizedSequence(event.Sequence, event.SequenceNumber), Role: "assistant", Text: event.Transcript, TextSource: "audio", Final: true}, true
	case "response.audio.delta", "response.output_audio.delta":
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
		pcm, err := base64.StdEncoding.DecodeString(event.Delta)
		if err != nil {
			return Event{Kind: EventError, Error: fmt.Errorf("stepfun realtime: decode audio delta: %w", err)}, true
		}
		return Event{Kind: EventAudio, ResponseID: event.ResponseID, ItemID: event.ItemID, Sequence: normalizedSequence(event.Sequence, event.SequenceNumber), PCM: pcm}, true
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
		return Event{Kind: EventToolCall, ResponseID: event.ResponseID, ItemID: event.ItemID, Sequence: normalizedSequence(event.Sequence, event.SequenceNumber), CallID: event.CallID, Name: event.Name, Arguments: event.Arguments}, true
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
			usage = Usage{InputTokens: event.Response.Usage.InputTokens, OutputTokens: event.Response.Usage.OutputTokens, TotalTokens: event.Response.Usage.TotalTokens}
		}
		return terminalResponseEvent("stepfun", event.Response.ID, event.Response.Status, usage), true
	case "conversation.item.truncated", "response.cancelled", "response.canceled":
		return Event{Kind: EventInterruption, At: "assistant"}, true
	case "error":
		var event struct {
			Error struct {
				Type    string `json:"type"`
				Code    string `json:"code"`
				Message string `json:"message"`
				EventID string `json:"event_id"`
			} `json:"error"`
		}
		if err := json.Unmarshal(body, &event); err != nil {
			return Event{Kind: EventError, Error: err}, true
		}
		message := strings.TrimSpace(event.Error.Message)
		if message == "" {
			message = "StepFun realtime server error"
		}
		var details []string
		if event.Error.Type != "" {
			details = append(details, "type="+event.Error.Type)
		}
		if event.Error.Code != "" {
			details = append(details, "code="+event.Error.Code)
		}
		if event.Error.EventID != "" {
			details = append(details, "event_id="+event.Error.EventID)
		}
		if len(details) > 0 {
			message += " (" + strings.Join(details, ", ") + ")"
		}
		// A late response.cancel after the server already ended the turn is
		// reported as an error, but the session itself stays open.
		if isStepFunIdleCancelError(event.Error.Code, message) {
			return Event{Kind: EventResponseCancelled}, true
		}
		return Event{Kind: EventError, Error: providerServerError(body, message)}, true
	default:
		return Event{}, false
	}
}

func isStepFunIdleCancelError(code, message string) bool {
	normalized := strings.ToLower(strings.TrimSpace(code + " " + message))
	if strings.Contains(normalized, "response_cancel_not_active") {
		return true
	}
	if strings.Contains(normalized, "no ongoing response") || strings.Contains(normalized, "no active response") {
		return true
	}
	return strings.Contains(normalized, "no response") && strings.Contains(normalized, "cancel")
}

var _ Provider = StepFunProvider{}
var _ TextSession = (*stepFunSession)(nil)
var _ ContextReplayer = (*stepFunSession)(nil)
var _ ResponseInterrupter = (*stepFunSession)(nil)
