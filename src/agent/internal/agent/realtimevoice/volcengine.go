package realtimevoice

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"aico-agent/internal/logging"
	"aico-agent/internal/providerretry"

	"github.com/google/uuid"
	"github.com/gorilla/websocket"
)

const (
	DefaultSeedRealtimeEndpoint = "wss://openspeech.bytedance.com/api/v3/realtime"
	DefaultSeedRealtimeModel    = "1.3.0.0"
	DefaultSeedRealtimeVoice    = "zh_female_xiaohe_jupiter_bigtts"
	SeedDelayTestTool           = "test_delay_20s"
	seedFrameDuration           = 20 * time.Millisecond
	seedFrameBytes              = int(16000 * 2 * seedFrameDuration / time.Second)
)

// VolcengineProvider speaks Doubao Seed Realtime, not the binary speech
// protocol or the Ark text API. See https://docs.volcengine.com/docs/zh/doubao-voice/seedrealtime.md.
type VolcengineProvider struct {
	Endpoint string
}

func (p VolcengineProvider) Open(ctx context.Context, cfg SessionConfig) (Session, error) {
	const label = "volcengine seed realtime"
	if strings.TrimSpace(cfg.APIKey) == "" {
		return nil, errors.New(label + ": API key is required")
	}
	if cfg.TextOutputOnly {
		return nil, fmt.Errorf("%s: text input: %w", label, ErrUnsupportedCapability)
	}
	if model := strings.TrimSpace(cfg.Model); model != "" && model != DefaultSeedRealtimeModel && !strings.EqualFold(model, "Doubao-Seed-Realtime-1.0") {
		return nil, fmt.Errorf("%s: unsupported model %q (use %s)", label, model, DefaultSeedRealtimeModel)
	}
	endpoint := strings.TrimSpace(p.Endpoint)
	if endpoint == "" {
		endpoint = DefaultSeedRealtimeEndpoint
	}
	header := make(http.Header)
	header.Set("X-Api-Key", strings.TrimSpace(cfg.APIKey))
	conn, resp, err := providerretry.Dial(ctx, websocket.DefaultDialer, endpoint, header)
	if err != nil {
		return nil, dialError(label, resp, err)
	}
	transport := newJSONWebSocketTransport(conn, label, 0)
	s := &seedSession{
		jsonAudioSession: &jsonAudioSession{
			jsonWebSocketTransport: transport,
			info: newPCM16SessionInfo(cfg.SessionID, 16000, 24000, Capabilities{
				ServerAuthoritativeInterruption:  true,
				ServerAuthoritativeTurnDetection: true,
				InputTranscriptDisplayOnly:       true,
			}),
		},
		pending: make(map[string]seedPendingCall),
		input:   make(chan seedInput, 8),
		stop:    make(chan struct{}),
		stopped: make(chan struct{}),
	}
	transport.start(s.translate)
	// Unlike OpenAI, the client creates the session before the first ack.
	if err := s.writeJSON(ctx, seedSessionCreate(cfg)); err != nil {
		_ = transport.Close()
		return nil, err
	}
	if err := s.waitReady(ctx, 1); err != nil {
		_ = transport.Close()
		return nil, err
	}
	go s.upload()
	return s, nil
}

func seedSessionCreate(cfg SessionConfig) map[string]any {
	voice := strings.TrimSpace(cfg.Voice)
	if voice == "" {
		voice = DefaultSeedRealtimeVoice
	}
	session := map[string]any{
		"model":        DefaultSeedRealtimeModel,
		"instructions": cfg.Instructions,
		"audio": map[string]any{
			"input":  map[string]any{"format": map[string]any{"type": "pcm", "rate": 16000}},
			"output": map[string]any{"format": map[string]any{"type": "pcm_s16le", "rate": 24000}, "voice": voice},
		},
	}
	if cfg.SessionID != "" {
		session["id"] = cfg.SessionID
	}
	if len(cfg.Tools) > 0 {
		type function struct {
			Type string `json:"type"`
			Tool
		}
		tools := make([]function, len(cfg.Tools))
		for i, tool := range cfg.Tools {
			tools[i] = function{Type: "function", Tool: tool}
		}
		session["tools"] = tools
	}
	return map[string]any{"type": "session.create", "session": session}
}

type seedSession struct {
	*jsonAudioSession
	finish sync.Once

	input   chan seedInput
	stop    chan struct{}
	stopped chan struct{}

	// Only the WebSocket reader advances playback state.
	speaking     bool
	responseID   string
	directSpeech bool

	toolMu  sync.Mutex
	pending map[string]seedPendingCall
}

type seedInput struct {
	pcm    []byte
	commit chan error
}

func (s *seedSession) SendAudio(ctx context.Context, pcm []byte) error {
	if len(pcm) == 0 {
		return nil
	}
	return s.enqueue(ctx, seedInput{pcm: bytes.Clone(pcm)})
}

func (s *seedSession) enqueue(ctx context.Context, input seedInput) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	select {
	case <-s.stopped:
		return errors.New("volcengine: audio upload stopped")
	default:
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-s.stopped:
		return errors.New("volcengine: audio upload stopped")
	case s.input <- input:
		return nil
	}
}

func (s *seedSession) Commit(ctx context.Context) error {
	ack := make(chan error, 1)
	if err := s.enqueue(ctx, seedInput{commit: ack}); err != nil {
		return err
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-s.stopped:
		return errors.New("volcengine: audio upload stopped")
	case err := <-ack:
		return err
	}
}

// Pace capture independently of the daemon's playback and interruption loop.
// Only dequeue another capture chunk when the previous one has less than a
// frame left, so a stalled socket applies backpressure rather than growing PCM.
func (s *seedSession) upload() {
	defer close(s.stopped)
	ticker := time.NewTicker(seedFrameDuration)
	defer ticker.Stop()
	ctx := context.Background()
	var pcm bytes.Buffer
	var commit chan error
	var idle time.Duration
	muted := false
	for {
		var input <-chan seedInput
		if pcm.Len() < seedFrameBytes && commit == nil {
			input = s.input
		}
		select {
		case <-s.stop:
			return
		case <-s.Done():
			return
		case chunk := <-input:
			pcm.Write(chunk.pcm)
			commit = chunk.commit
			continue
		case <-ticker.C:
		}
		var err error
		if input != nil {
			// Regular microphone mute supplies silence. A capture gap (e.g.
			// browser reconnect) needs an explicit mute to keep Seed alive.
			idle += seedFrameDuration
			if idle >= time.Second && !muted {
				err = s.writeJSON(ctx, map[string]string{"type": "input_audio_mute.commit"})
				muted = true
			}
		} else {
			idle = 0
			if muted {
				err = s.writeJSON(ctx, map[string]string{"type": "input_audio_unmute.commit"})
				muted = false
			}
			if err == nil {
				err = s.jsonAudioSession.SendAudio(ctx, pcm.Next(seedFrameBytes))
			}
			if commit != nil {
				if err == nil {
					err = s.jsonAudioSession.Commit(ctx)
				}
				commit <- err
				commit = nil
			}
		}
		if err != nil {
			// Wake the transport reader so a failed upload ends the session
			// even if no more microphone frames arrive.
			_ = s.conn.Close()
			return
		}
	}
}

func (s *seedSession) Interrupt(ctx context.Context, _ ResponseInterruption) error {
	return s.cancelResponse(ctx)
}

func (s *seedSession) SendNotification(ctx context.Context, text string) error {
	text = strings.TrimSpace(text)
	if text == "" {
		return errors.New("volcengine: empty notification")
	}
	eventID := uuid.NewString()
	if err := s.writeJSON(ctx, map[string]string{
		"type": "speech_text_buffer.commit", "event_id": eventID, "text": text,
	}); err != nil {
		return err
	}
	logging.Infof("agent", "realtime", "Seed speech_text_buffer.commit sent: event_id=%s", eventID)
	return nil
}

func (s *seedSession) Close() error {
	s.finish.Do(func() {
		// Wait for session.closed, but never strand shutdown on a lost ack.
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		close(s.stop)
		select {
		case <-s.stopped:
		case <-ctx.Done():
			return
		}
		if s.writeJSON(ctx, map[string]string{"type": "session.close"}) == nil {
			select {
			case <-s.Done():
			case <-ctx.Done():
			}
		}
	})
	return s.jsonWebSocketTransport.Close()
}

// Seed accepts only complete user/assistant pairs, never a standalone user
// prompt or a tool result from a different session.
func (s *seedSession) ReplayContext(ctx context.Context, history []ContextItem) error {
	var items []map[string]any
	var references []string
	// Prefer the actual spoken report for a notice. For references without
	// a reply, complete the pair only on the wire, never in local history.
	flushReferences := func(reply string) {
		if len(references) == 0 {
			return
		}
		if reply == "" {
			reply = "Context restored for reference only."
		}
		items = append(items, seedMessage("user", strings.Join(references, "\n\n")), seedMessage("assistant", reply))
		references = nil
	}
	var user string
	for _, item := range history {
		if item.Type != "message" || strings.TrimSpace(item.Content) == "" {
			continue
		}
		if item.ReplayReference {
			user = "" // A work report is not an answer to a dangling user turn.
			references = append(references, item.Content)
			continue
		}
		switch item.Role {
		case "user":
			flushReferences("")
			user = item.Content
		case "assistant":
			if user != "" {
				items = append(items, seedMessage("user", user), seedMessage("assistant", item.Content))
				user = ""
			} else {
				flushReferences(item.Content)
			}
		}
	}
	flushReferences("")
	if len(items) == 0 {
		return nil
	}
	if len(items) > 40 {
		items = items[len(items)-40:]
	}
	return s.writeJSON(ctx, map[string]any{"type": "conversation.item.create", "items": items})
}

func seedMessage(role, text string) map[string]any {
	return map[string]any{
		"type": "message", "role": role,
		"content": []map[string]string{{"type": "input_text", "text": text}},
	}
}

type seedToolBatch struct {
	ids     []string
	results map[string]string
}

type seedPendingCall struct {
	batch         *seedToolBatch
	sessionScoped bool
}

func (s *seedSession) interruptTools() {
	s.toolMu.Lock()
	defer s.toolMu.Unlock()
	for id, call := range s.pending {
		if call.sessionScoped {
			continue
		}
		delete(s.pending, id)
		// A surviving probe must not wait forever for an interrupted
		// sibling. Seed requires one result per call in the original batch.
		call.batch.results[id] = `{"error":"interrupted"}`
	}
}

// One incoming items array requires one result array, even though the
// daemon completes the individual calls concurrently and in any order.
func (s *seedSession) SendToolResult(ctx context.Context, id, output string) error {
	s.toolMu.Lock()
	call, ok := s.pending[id]
	if !ok {
		// Cancellation can reach the reader before the daemon sees it.
		s.toolMu.Unlock()
		return nil
	}
	delete(s.pending, id)
	batch := call.batch
	batch.results[id] = output
	if len(batch.results) != len(batch.ids) {
		s.toolMu.Unlock()
		return nil
	}
	s.toolMu.Unlock()
	items := make([]map[string]any, 0, len(batch.ids))
	for _, callID := range batch.ids {
		item := seedMessage("tool", batch.results[callID])
		item["call_id"] = callID
		items = append(items, item)
	}
	eventID := uuid.NewString()
	if err := s.writeJSON(ctx, map[string]any{"type": "conversation.item.create", "event_id": eventID, "items": items}); err != nil {
		return fmt.Errorf("volcengine: send tool results event_id=%s call_ids=%v: %w", eventID, batch.ids, err)
	}
	logging.Infof("agent", "realtime", "Seed tool results sent: event_id=%s call_ids=%v", eventID, batch.ids)
	return nil
}

type seedUsage struct {
	Input  int `json:"input_tokens"`
	Output int `json:"output_tokens"`
	Total  int `json:"total_tokens"`
}

type seedEvent struct {
	Type    string `json:"type"`
	EventID string `json:"event_id"`
	Session struct {
		ID string `json:"id"`
	} `json:"session"`
	ResponseID string `json:"response_id"`
	Response   struct {
		ID     string    `json:"id"`
		Status string    `json:"status"`
		Usage  seedUsage `json:"usage"`
	} `json:"response"`
	Usage      seedUsage `json:"usage"`
	ItemID     string    `json:"item_id"`
	TTSType    string    `json:"tts_type"`
	Delta      string    `json:"delta"`
	Text       string    `json:"text"`
	Transcript string    `json:"transcript"`
	Items      []struct {
		CallID    string `json:"call_id"`
		Name      string `json:"name"`
		Arguments string `json:"arguments"`
	} `json:"items"`
	Error struct {
		EventID string          `json:"event_id"`
		Code    json.RawMessage `json:"code"`
		Message string          `json:"message"`
	} `json:"error"`
}

func (s *seedSession) translate(body []byte) []Event {
	var e seedEvent
	if err := json.Unmarshal(body, &e); err != nil {
		return []Event{{Kind: EventError, Error: fmt.Errorf("volcengine: decode event: %w", err)}}
	}
	id := e.ResponseID
	if id == "" {
		id = e.Response.ID
	}
	switch e.Type {
	case "session.created":
		return []Event{{Kind: EventReady, SessionID: e.Session.ID}}
	case "session.closed":
		return []Event{{Kind: EventClosed}}
	case "conversation.item.added":
		var ids []string
		for _, item := range e.Items {
			if item.CallID != "" {
				ids = append(ids, item.CallID)
			}
		}
		logging.Infof("agent", "realtime", "Seed conversation.item.added: event_id=%s call_ids=%v", e.EventID, ids)
		return nil
	case "error", "conversation.item.input_audio_transcription.failed":
		message := strings.TrimSpace(strings.Trim(string(e.Error.Code), `"`) + " " + e.Error.Message)
		if e.Type == "error" {
			logging.Warnf("agent", "realtime", "Seed error: event_id=%s request_event_id=%s code=%s", e.EventID, e.Error.EventID, e.Error.Code)
			return []Event{{Kind: EventError, Error: providerServerError(body, "volcengine: "+message)}}
		}
		return []Event{{Kind: EventTranscriptFailed, Role: "user", ItemID: e.ItemID, TextSource: "audio", Error: errors.New(message)}}
	case "input_audio_buffer.committed":
		return []Event{{Kind: EventInputCommitted, ItemID: e.ItemID}}
	case "conversation.item.input_audio_transcription.delta":
		return []Event{{Kind: EventTranscriptDelta, Role: "user", ItemID: e.ItemID, TextSource: "audio", Text: e.Delta}}
	case "conversation.item.input_audio_transcription.completed":
		if e.Text == "" {
			e.Text = e.Transcript
		}
		return []Event{{Kind: EventTranscriptFinal, Role: "user", ItemID: e.ItemID, TextSource: "audio", Text: e.Text, Final: true}}
	case "response.created":
		s.speaking, s.responseID, s.directSpeech = true, id, false
		return []Event{{Kind: EventResponseStarted, ResponseID: id}}
	}

	// Synthesis can finish before the speaker drains. A barge-in then
	// still needs to flush playback, but must not end the same turn twice.
	if !s.speaking && s.directSpeech && e.Type == "response.canceled" {
		s.directSpeech = false
		return []Event{{Kind: EventInterruption, ResponseID: id, At: "assistant"}}
	}
	// ASR, TTS sentence boundaries and late deltas never open playback.
	if !s.speaking || (id != "" && s.responseID != "" && id != s.responseID) {
		return nil
	}
	if id == "" {
		id = s.responseID
	}
	switch e.Type {
	case "response.output_audio.started":
		s.directSpeech = e.TTSType == "chat_tts_text"
	case "response.output_audio.done":
		// The first speech_text_buffer.commit can omit response.done until
		// session close. Only direct synthesis ends here; normal replies can
		// have several sentences. The daemon still waits for playback drain.
		if s.directSpeech {
			s.speaking = false
			return []Event{{Kind: EventResponseDone, ResponseID: id, Status: "completed"}}
		}
	case "response.output_audio.delta":
		pcm, err := base64.StdEncoding.DecodeString(e.Delta)
		if err != nil {
			return []Event{{Kind: EventError, Error: fmt.Errorf("volcengine: decode audio: %w", err)}}
		}
		return []Event{{Kind: EventAudio, ResponseID: id, ItemID: e.ItemID, PCM: pcm}}
	case "response.output_text.delta":
		return []Event{{Kind: EventTranscriptDelta, ResponseID: id, ItemID: e.ItemID, Role: "assistant", TextSource: "text", Text: e.Delta}}
	case "response.output_text.done":
		return []Event{{Kind: EventTranscriptFinal, ResponseID: id, ItemID: e.ItemID, Role: "assistant", TextSource: "text", Text: e.Text, Final: true}}
	case "response.function_call_arguments.done":
		return s.toolCalls(id, e)
	case "response.canceled", "response.done":
		s.speaking, s.directSpeech = false, false
		u := e.Usage
		if u == (seedUsage{}) {
			u = e.Response.Usage
		}
		status := e.Response.Status
		if e.Type == "response.canceled" {
			status = "canceled"
		}
		terminal := terminalResponseEvent(ProviderVolcengine, id, status, Usage{InputTokens: u.Input, OutputTokens: u.Output, TotalTokens: u.Total})
		if terminal.Kind == EventResponseCancelled {
			s.interruptTools()
			// Interruption flushes queued audio; the terminal event retires the turn.
			return []Event{{Kind: EventInterruption, ResponseID: id, At: "assistant"}, terminal}
		}
		return []Event{terminal}
	}
	return nil
}

func (s *seedSession) toolCalls(id string, e seedEvent) []Event {
	s.toolMu.Lock()
	defer s.toolMu.Unlock()
	batch := &seedToolBatch{results: make(map[string]string)}
	events := make([]Event, 0, len(e.Items))
	for _, call := range e.Items {
		if _, pending := s.pending[call.CallID]; call.CallID == "" || call.Name == "" || pending {
			return []Event{{Kind: EventError, Error: errors.New("volcengine: missing or duplicate function call identity")}}
		}
		batch.ids = append(batch.ids, call.CallID)
		// Only this diagnostic probes whether Seed accepts an old call_id
		// after barge-in. Ordinary tools remain bound to their response.
		sessionScoped := call.Name == SeedDelayTestTool
		s.pending[call.CallID] = seedPendingCall{batch: batch, sessionScoped: sessionScoped}
		events = append(events, Event{Kind: EventToolCall, ResponseID: id, CallID: call.CallID, Name: call.Name, Arguments: call.Arguments, SessionScopedTool: sessionScoped})
	}
	return events
}
