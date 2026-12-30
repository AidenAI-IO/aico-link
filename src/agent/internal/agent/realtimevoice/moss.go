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
	"sync/atomic"
	"time"
	"unicode/utf8"

	"aico-agent/internal/logging"
	"aico-agent/internal/providerretry"

	"github.com/google/uuid"
	"github.com/gorilla/websocket"
)

const (
	DefaultMossLiveEndpoint = "wss://api.mosi.cn/v1/realtime"
	DefaultMossLiveModel    = "moss-live-1.0"
	mossInputSampleRate     = 16000
	mossOutputSampleRate    = 48000
	mossMaxCommentaryRunes  = 2000
)

// MossProvider is the MOSS-LIVE realtime voice adapter.
// Wire contract: JSON control frames + raw 16 kHz PCM uplink / 48 kHz PCM downlink.
// Playback acknowledgements are required; this adapter sends immediate (fake) acks.
type MossProvider struct {
	Endpoint    string
	Dialer      *websocket.Dialer
	EventBuffer int
}

func (p MossProvider) Open(ctx context.Context, cfg SessionConfig) (Session, error) {
	if strings.TrimSpace(cfg.APIKey) == "" {
		return nil, errors.New("moss live: APIKey is required")
	}
	model := strings.TrimSpace(cfg.Model)
	if model == "" {
		model = DefaultMossLiveModel
	}
	endpoint, err := p.endpoint(model)
	if err != nil {
		return nil, err
	}
	d := p.Dialer
	if d == nil {
		d = websocket.DefaultDialer
	}
	header := http.Header{}
	header.Set("Authorization", bearer(cfg.APIKey))
	conn, resp, err := providerretry.Dial(ctx, d, endpoint, header)
	if err != nil {
		if resp != nil && resp.Body != nil {
			_ = resp.Body.Close()
		}
		return nil, fmt.Errorf("moss live websocket connect: %w", err)
	}

	inputRate := cfg.InputSampleRate
	if inputRate <= 0 {
		inputRate = mossInputSampleRate
	}
	outputRate := cfg.OutputSampleRate
	if outputRate <= 0 {
		outputRate = mossOutputSampleRate
	}
	buffer := p.EventBuffer
	if buffer <= 0 {
		buffer = 64
	}
	writeGate := make(chan struct{}, 1)
	writeGate <- struct{}{}
	s := &mossSession{
		conn:      conn,
		label:     "moss live",
		events:    make(chan Event, buffer),
		errs:      make(chan error, 1),
		done:      make(chan struct{}),
		writeGate: writeGate,
		ready:     make(chan struct{}),
		updated:   make(chan struct{}),
		info: newPCM16SessionInfo(cfg.SessionID, inputRate, outputRate, Capabilities{
			EmitsSpeechEvents:                true,
			ServerAuthoritativeInterruption:  true,
			ServerAuthoritativeTurnDetection: true,
		}),
	}
	go s.readLoop()

	attach := map[string]any{"action": "attach_session", "delegation": map[string]string{"type": "client"}}
	if err := s.writeJSON(ctx, attach); err != nil {
		_ = s.Close()
		return nil, err
	}
	if err := s.waitReady(ctx); err != nil {
		_ = s.Close()
		return nil, err
	}
	if err := s.writeJSON(ctx, buildMossSessionUpdate(cfg)); err != nil {
		_ = s.Close()
		return nil, err
	}
	if err := s.waitUpdated(ctx); err != nil {
		_ = s.Close()
		return nil, err
	}
	s.setupComplete.Store(true)
	if err := s.writeJSON(ctx, map[string]any{"action": "mic_state", "enabled": true}); err != nil {
		_ = s.Close()
		return nil, err
	}
	logging.Infof("agent", "realtime", "Moss Live session ready: session_id=%s model=%s", s.Info().ID, model)
	return s, nil
}

func (p MossProvider) endpoint(model string) (string, error) {
	raw := strings.TrimSpace(p.Endpoint)
	if raw == "" {
		raw = DefaultMossLiveEndpoint
	}
	u, err := url.Parse(raw)
	if err != nil {
		return "", fmt.Errorf("moss live: parse endpoint: %w", err)
	}
	switch strings.ToLower(u.Scheme) {
	case "http":
		u.Scheme = "ws"
	case "https":
		u.Scheme = "wss"
	case "ws", "wss":
	default:
		return "", fmt.Errorf("moss live: endpoint must use ws:// or https://, got %q", u.Scheme)
	}
	if u.Path == "" || u.Path == "/" {
		u.Path = "/v1/realtime"
	}
	q := u.Query()
	q.Set("model", model)
	u.RawQuery = q.Encode()
	return u.String(), nil
}

func buildMossSessionUpdate(cfg SessionConfig) map[string]any {
	session := map[string]any{}
	// Default persona is intentional for v1; only forward daemon instructions.
	if instructions := strings.TrimSpace(cfg.Instructions); instructions != "" {
		session["instructions"] = instructions
	}
	return map[string]any{"action": "session.update", "session": session}
}

type mossChunkRef struct {
	ChunkID string
	RunID   string
	TurnID  string
}

type mossSession struct {
	conn   *websocket.Conn
	label  string
	events chan Event
	errs   chan error
	done   chan struct{}

	infoMu sync.RWMutex
	info   SessionInfo

	writeGate chan struct{}
	failure   socketFailure
	closeOnce sync.Once
	closeErr  error

	ready         chan struct{}
	readyOnce     sync.Once
	updated       chan struct{}
	updatedOnce   sync.Once
	updateErr     string
	updateFailure error
	setupComplete atomic.Bool

	ctxMu                 sync.Mutex
	audioContexts         []mossChunkRef
	runID                 string
	turnID                string
	lastInputText         string
	lastOutputText        string
	responseStarted       bool
	audioDone             bool
	playbackCompletedSent bool
	// suppressChunkAcks is set after playback.stopped so a concurrent write
	// cannot emit a late playback.chunk.completed for the interrupted turn.
	suppressChunkAcks bool
	// interruptedRunID is the run that issued playback.stopped. Late frames
	// from that run must not clear suppressChunkAcks via beginNewResponse.
	interruptedRunID string
}

func (s *mossSession) Info() SessionInfo {
	s.infoMu.RLock()
	defer s.infoMu.RUnlock()
	return s.info
}

func (s *mossSession) Events() <-chan Event  { return s.events }
func (s *mossSession) Errors() <-chan error  { return s.errs }
func (s *mossSession) Done() <-chan struct{} { return s.done }

func (s *mossSession) KeepAlive(ctx context.Context) error {
	return s.writeJSON(ctx, map[string]string{"action": "ping"})
}

func (s *mossSession) SendAudio(ctx context.Context, pcm []byte) error {
	if len(pcm) == 0 {
		return nil
	}
	return s.writeBinary(ctx, pcm)
}

func (s *mossSession) SendNotification(ctx context.Context, text string) error {
	_, err := s.SendCommentary(ctx, text, "completed", "")
	return err
}

func (s *mossSession) CancelDelegation(ctx context.Context, id string) error {
	return s.writeJSON(ctx, map[string]string{"action": "session.delegation.cancel", "delegation_id": id})
}

// Don't follow commentary with response.create: speech is optional.
func (s *mossSession) SendCommentary(ctx context.Context, content, status, delegationID string) ([]string, error) {
	content = strings.TrimSpace(content)
	if content == "" {
		return nil, errors.New("moss live: empty commentary")
	}
	if utf8.RuneCountInString(content) > mossMaxCommentaryRunes {
		content = string([]rune(content)[:mossMaxCommentaryRunes-1]) + "…"
	}
	eventID := uuid.NewString()
	frame := map[string]string{
		"action":   liveUpdateEvent(status),
		"event_id": eventID,
		"content":  content,
		"status":   status,
	}
	if delegationID != "" {
		frame["delegation_id"] = delegationID
	}
	if err := s.writeJSON(ctx, frame); err != nil {
		return nil, err
	}
	logging.Infof("agent", "realtime", "Moss Live %s: event_id=%s status=%s", frame["action"], eventID, status)
	return []string{eventID}, nil
}

func (s *mossSession) Close() error {
	s.closeOnce.Do(func() {
		close(s.done)
		s.closeErr = s.conn.Close()
	})
	return s.closeErr
}

func (s *mossSession) ensureChannels() {
	if s.ready == nil {
		s.ready = make(chan struct{})
	}
	if s.updated == nil {
		s.updated = make(chan struct{})
	}
	if s.writeGate == nil {
		s.writeGate = make(chan struct{}, 1)
		s.writeGate <- struct{}{}
	}
}

func (s *mossSession) waitReady(ctx context.Context) error {
	s.ensureChannels()
	timer := time.NewTimer(15 * time.Second)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return fmt.Errorf("%s: timed out waiting for session_attached: %w", s.label, context.DeadlineExceeded)
	case err := <-s.errs:
		if err != nil {
			return err
		}
		return fmt.Errorf("%s: event stream closed while waiting for session_attached", s.label)
	case <-s.ready:
		return nil
	case <-s.done:
		return fmt.Errorf("%s: session closed while waiting for session_attached", s.label)
	}
}

func (s *mossSession) waitUpdated(ctx context.Context) error {
	s.ensureChannels()
	timer := time.NewTimer(15 * time.Second)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return fmt.Errorf("%s: timed out waiting for session.updated: %w", s.label, context.DeadlineExceeded)
	case err := <-s.errs:
		if err != nil {
			return err
		}
		return fmt.Errorf("%s: event stream closed while waiting for session.updated", s.label)
	case <-s.updated:
		if strings.TrimSpace(s.updateErr) != "" {
			if s.updateFailure != nil {
				return s.updateFailure
			}
			return fmt.Errorf("%s: session.updated error: %s", s.label, s.updateErr)
		}
		return nil
	case <-s.done:
		return fmt.Errorf("%s: session closed while waiting for session.updated", s.label)
	}
}

func (s *mossSession) writeJSON(ctx context.Context, value any) error {
	body, err := json.Marshal(value)
	if err != nil {
		return fmt.Errorf("%s: marshal event: %w", s.label, err)
	}
	return s.writeMessage(ctx, websocket.TextMessage, body)
}

func (s *mossSession) writeBinary(ctx context.Context, pcm []byte) error {
	return s.writeMessage(ctx, websocket.BinaryMessage, pcm)
}

func (s *mossSession) writeMessage(ctx context.Context, messageType int, payload []byte) error {
	if ctx == nil {
		return fmt.Errorf("%s: nil context", s.label)
	}
	s.ensureChannels()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-s.done:
		return s.failure.or(fmt.Errorf("%s: session is closed", s.label))
	case <-s.writeGate:
	}
	defer func() { s.writeGate <- struct{}{} }()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-s.done:
		return s.failure.or(fmt.Errorf("%s: session is closed", s.label))
	default:
	}
	stopCancel := context.AfterFunc(ctx, func() { _ = s.conn.Close() })
	defer stopCancel()
	deadline := time.Now().Add(10 * time.Second)
	if contextDeadline, ok := ctx.Deadline(); ok && contextDeadline.Before(deadline) {
		deadline = contextDeadline
	}
	_ = s.conn.SetWriteDeadline(deadline)
	defer s.conn.SetWriteDeadline(time.Time{})
	if err := s.conn.WriteMessage(messageType, payload); err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		return s.failure.or(fmt.Errorf("%s websocket write: %w", s.label, err))
	}
	return nil
}

func (s *mossSession) readLoop() {
	s.failure.watchClose(s.conn, transportCloseCause)
	defer close(s.events)
	defer close(s.errs)
	defer s.closeOnce.Do(func() { close(s.done); _ = s.conn.Close() })
	for {
		messageType, body, err := s.conn.ReadMessage()
		if err != nil {
			if !normalClose(err) && !errors.Is(err, context.Canceled) {
				select {
				case s.errs <- s.failure.record(classifyTransportError(err)):
				default:
				}
			}
			return
		}
		var events []Event
		switch messageType {
		case websocket.BinaryMessage:
			events = s.onBinaryAudio(body)
		case websocket.TextMessage:
			events = s.onJSON(body)
		default:
			continue
		}
		for _, event := range events {
			if event.Kind == EventError {
				s.failure.record(event.Error)
			}
			if event.Kind == EventError && !s.setupComplete.Load() {
				select {
				case s.errs <- event.Error:
				case <-s.done:
					return
				}
				continue
			}
			select {
			case s.events <- event:
			case <-s.done:
				return
			}
		}
	}
}

func (s *mossSession) onBinaryAudio(body []byte) []Event {
	// Voice-only sessions use untagged downlink PCM S16LE at 48 kHz.
	if len(body) == 0 {
		return nil
	}
	ref := s.takeAudioContext()
	s.ctxMu.Lock()
	drop := ref.RunID != "" && ref.RunID == s.interruptedRunID
	s.ctxMu.Unlock()
	if drop {
		// Late PCM for a barged-in run: do not restart playback or ack as played.
		return nil
	}
	events := make([]Event, 0, 2)
	if !s.responseStarted {
		if !s.beginNewResponse(ref.RunID) {
			return nil
		}
		events = append(events, Event{Kind: EventResponseStarted, ResponseID: ref.RunID})
	}
	events = append(events, Event{
		Kind:       EventAudio,
		ResponseID: ref.RunID,
		ItemID:     ref.ChunkID,
		PCM:        body,
	})
	// Immediate (fake) ack on the reader goroutine so every chunk is acknowledged
	// before the next server frame is processed.
	s.sendChunkAck(ref)
	s.maybeSendPlaybackCompleted()
	return events
}

func (s *mossSession) takeAudioContext() mossChunkRef {
	s.ctxMu.Lock()
	defer s.ctxMu.Unlock()
	if len(s.audioContexts) == 0 {
		return mossChunkRef{RunID: s.runID, TurnID: s.turnID, ChunkID: fmt.Sprintf("orphan-%d", time.Now().UnixNano())}
	}
	ref := s.audioContexts[0]
	s.audioContexts = s.audioContexts[1:]
	return ref
}

func (s *mossSession) sendChunkAck(ref mossChunkRef) {
	s.ctxMu.Lock()
	suppress := s.suppressChunkAcks || (ref.RunID != "" && ref.RunID == s.interruptedRunID)
	s.ctxMu.Unlock()
	if suppress {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	err := s.writeJSON(ctx, map[string]any{
		"action":   "playback.chunk.completed",
		"chunk_id": ref.ChunkID,
		"run_id":   ref.RunID,
		"turn_id":  ref.TurnID,
	})
	cancel()
	if err != nil {
		logging.Warnf("agent", "realtime", "Moss Live playback chunk ack failed: chunk_id=%s err=%v", ref.ChunkID, err)
	}
}

func (s *mossSession) sendPlaybackStopped(runID, turnID string, playedAudioMs int) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	err := s.writeJSON(ctx, map[string]any{
		"action":          "playback.stopped",
		"run_id":          firstNonEmpty(runID, s.runID),
		"turn_id":         firstNonEmpty(turnID, s.turnID),
		"played_audio_ms": playedAudioMs,
	})
	cancel()
	if err != nil {
		logging.Warnf("agent", "realtime", "Moss Live playback.stopped failed: err=%v", err)
	}
}

func (s *mossSession) maybeSendPlaybackCompleted() {
	s.ctxMu.Lock()
	done := s.audioDone && len(s.audioContexts) == 0 && !s.playbackCompletedSent && !s.suppressChunkAcks
	runID := s.runID
	turnID := s.turnID
	if done {
		s.playbackCompletedSent = true
	}
	s.ctxMu.Unlock()
	if !done || runID == "" || turnID == "" {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := s.writeJSON(ctx, map[string]any{
		"action":  "playback.completed",
		"run_id":  runID,
		"turn_id": turnID,
	}); err != nil {
		logging.Warnf("agent", "realtime", "Moss Live playback.completed failed: err=%v", err)
	}
}

func (s *mossSession) onJSON(body []byte) []Event {
	var msg map[string]any
	if err := json.Unmarshal(body, &msg); err != nil {
		return []Event{{Kind: EventError, Error: fmt.Errorf("moss live: decode event: %w", err)}}
	}
	action, _ := msg["action"].(string)
	data, _ := msg["data"].(map[string]any)
	if data == nil {
		data = map[string]any{}
	}
	switch action {
	case "session_attached":
		if digString(data, "delegation") != "client" {
			return []Event{{Kind: EventError, Error: errors.New("moss live: client delegation not enabled by server")}}
		}
		sessionID, _ := data["session_id"].(string)
		if sessionID != "" {
			s.infoMu.Lock()
			s.info.ID = sessionID
			s.infoMu.Unlock()
		}
		s.ensureChannels()
		s.readyOnce.Do(func() { close(s.ready) })
		// Handshake is consumed by waitReady; do not emit EventReady into the daemon stream.
		return nil
	case "session.updated":
		if errVal, ok := data["error"]; ok {
			s.updateErr = fmt.Sprint(errVal)
			s.updateFailure = providerServerError(body, s.updateErr)
			if s.updateErr == "<nil>" {
				s.updateErr = ""
			}
		}
		s.ensureChannels()
		s.updatedOnce.Do(func() { close(s.updated) })
		if strings.TrimSpace(s.updateErr) != "" {
			failure := s.updateFailure
			if failure == nil {
				failure = fmt.Errorf("moss live: session.updated: %s", s.updateErr)
			}
			return []Event{{Kind: EventError, Error: failure}}
		}
		return nil
	case "session.delegation.created", "session.delegation.cancel", "session.delegation.cancelled":
		// The documented cancellation notification wraps its fields in data;
		// a forwarded session.delegation.cancel request uses top-level fields.
		if action == "session.delegation.cancel" && len(data) == 0 {
			data = msg
		}
		d := &Delegation{
			ID:        strings.TrimSpace(firstNonEmpty(digString(data, "delegation", "id"), digString(data, "delegation_id"))),
			Objective: strings.TrimSpace(digString(data, "objective")),
			Reason:    strings.TrimSpace(digString(data, "reason")),
		}
		// Log receipt before validation so a missing request can be
		// distinguished from one the adapter rejected. Never log speech.
		target := digString(data, "delegation", "target")
		logging.Infof("agent", "realtime", "Moss Live %s: session_id=%s delegation_id=%s target=%s objective_bytes=%d",
			action, s.Info().ID, d.ID, target, len(d.Objective))
		if d.ID == "" {
			return nil
		}
		kind := EventDelegationCancel
		if action == "session.delegation.created" {
			if target != "" && target != "client" {
				return nil
			}
			kind = EventDelegationCreated
		}
		excerpt, _ := data["context"].([]any)
		for _, entry := range excerpt {
			message, _ := entry.(map[string]any)
			if content := strings.TrimSpace(digString(message, "content")); content != "" {
				d.Context = append(d.Context, DelegationMessage{Role: digString(message, "role"), Content: content})
			}
		}
		return []Event{{Kind: kind, Delegation: d, ItemID: digString(data, "owner_turn_id")}}
	case "session.thinking.appended", "session.commentary.appended":
		// This confirms acceptance, not that any audio has played.
		logging.Infof("agent", "realtime", "Moss Live %s: client_event_id=%s", action, digString(data, "client_event_id"))
		return liveCommentaryReceipt(action, digString(data, "client_event_id"))
	case "input.speech.started":
		s.lastInputText = ""
		return []Event{{Kind: EventSpeechStarted}}
	case "input.speech.stopped":
		return []Event{{Kind: EventSpeechStopped}}
	case "response.created", "response.audio.started":
		// A response may end before producing any audio. Bind
		// its run at creation so the daemon can retry an unheard update.
		runID, _ := data["run_id"].(string)
		turnID, _ := data["turn_id"].(string)
		s.rememberRun(runID, turnID)
		events := make([]Event, 0, 1)
		if !s.responseStarted && s.beginNewResponse(runID) {
			events = append(events, Event{Kind: EventResponseStarted, ResponseID: runID})
		}
		return events
	case "input.transcript.updated":
		text, _ := data["text"].(string)
		delta := mossTextDelta(s.lastInputText, text)
		s.lastInputText = text
		if delta == "" {
			return nil
		}
		return []Event{{Kind: EventTranscriptDelta, Role: "user", Text: delta, TextSource: "audio"}}
	case "input.transcript.done":
		text, _ := data["text"].(string)
		s.lastInputText = text
		return []Event{{Kind: EventTranscriptFinal, Role: "user", Text: text, TextSource: "audio", Final: true}}
	case "output.transcript.updated":
		text, _ := data["text"].(string)
		runID, _ := data["run_id"].(string)
		turnID, _ := data["turn_id"].(string)
		s.rememberRun(runID, turnID)
		delta := mossTextDelta(s.lastOutputText, text)
		s.lastOutputText = text
		events := make([]Event, 0, 2)
		if !s.responseStarted && s.beginNewResponse(runID) {
			events = append(events, Event{Kind: EventResponseStarted, ResponseID: runID})
		}
		if delta != "" {
			events = append(events, Event{Kind: EventTranscriptDelta, ResponseID: runID, Role: "assistant", Text: delta, TextSource: "audio"})
		}
		return events
	case "output.transcript.done":
		text, _ := data["text"].(string)
		runID, _ := data["run_id"].(string)
		turnID, _ := data["turn_id"].(string)
		s.rememberRun(runID, turnID)
		s.lastOutputText = text
		events := make([]Event, 0, 2)
		if !s.responseStarted && s.beginNewResponse(runID) {
			events = append(events, Event{Kind: EventResponseStarted, ResponseID: runID})
		}
		events = append(events, Event{Kind: EventTranscriptFinal, ResponseID: runID, Role: "assistant", Text: text, TextSource: "audio", Final: true})
		return events
	case "response.audio.context":
		chunkID, _ := data["chunk_id"].(string)
		runID, _ := data["run_id"].(string)
		turnID, _ := data["turn_id"].(string)
		s.rememberRun(runID, turnID)
		events := make([]Event, 0, 1)
		if !s.responseStarted && s.beginNewResponse(runID) {
			events = append(events, Event{Kind: EventResponseStarted, ResponseID: runID})
		}
		s.ctxMu.Lock()
		// Keep dropping the barged-in run even after a newer response has
		// cleared suppressChunkAcks, otherwise late frames re-ack it.
		drop := runID != "" && runID == s.interruptedRunID
		if !drop {
			s.audioContexts = append(s.audioContexts, mossChunkRef{ChunkID: chunkID, RunID: runID, TurnID: turnID})
		}
		s.ctxMu.Unlock()
		return events
	case "response.audio.done":
		runID, _ := data["run_id"].(string)
		turnID, _ := data["turn_id"].(string)
		s.rememberRun(runID, turnID)
		s.ctxMu.Lock()
		s.audioDone = true
		s.ctxMu.Unlock()
		s.maybeSendPlaybackCompleted()
		return nil
	case "response.audio.stop", "response.interrupted":
		// Both stop playback on the client. MOSS requires playback.stopped so
		// the server does not keep treating the turn as still playing.
		runID, _ := data["run_id"].(string)
		turnID, _ := data["turn_id"].(string)
		if runID != "" && runID == s.interruptedRunID && s.responseStarted {
			// The paired stop/interruption arrived after a new run began.
			return nil
		}
		s.rememberRun(runID, turnID)
		s.ctxMu.Lock()
		s.suppressChunkAcks = true
		s.interruptedRunID = firstNonEmpty(runID, s.runID)
		s.ctxMu.Unlock()
		s.sendPlaybackStopped(runID, turnID, 0)
		s.resetResponseTurn()
		events := []Event{{Kind: EventInterruption, ResponseID: runID, At: "assistant"}}
		if action == "response.interrupted" {
			// This is terminal in Moss; no response.ended is required before
			// the next turn or a retry of an interrupted announcement.
			events = append(events, terminalResponseEvent("moss", runID, "cancelled", Usage{}))
		}
		return events
	case "response.ended":
		status, _ := data["status"].(string)
		runID, _ := data["run_id"].(string)
		turnID, _ := data["turn_id"].(string)
		if runID != "" && runID == s.interruptedRunID && s.responseStarted {
			// Don't clear a newer run's playback state.
			return nil
		}
		s.rememberRun(runID, turnID)
		s.ctxMu.Lock()
		s.audioDone = true
		s.ctxMu.Unlock()
		s.maybeSendPlaybackCompleted()
		s.resetResponseTurn()
		return []Event{terminalResponseEvent("moss", runID, normalizeMossResponseStatus(status), Usage{})}
	case "error":
		code := digString(data, "error", "code")
		message := digString(data, "error", "message")
		if message == "" {
			message = "moss live error"
		}
		if code != "" {
			message = code + ": " + message
		}
		return []Event{{Kind: EventError, Error: providerServerError(body, message)}}
	default:
		logging.Debugf("agent", "realtime", "Moss Live ignored action=%s", action)
		return nil
	}
}

func (s *mossSession) rememberRun(runID, turnID string) {
	s.ctxMu.Lock()
	defer s.ctxMu.Unlock()
	if runID != "" {
		s.runID = runID
	}
	if turnID != "" {
		s.turnID = turnID
	}
}

func (s *mossSession) resetResponseTurn() {
	s.ctxMu.Lock()
	s.responseStarted = false
	s.lastOutputText = ""
	s.audioContexts = nil
	s.audioDone = false
	s.playbackCompletedSent = false
	// Keep suppressChunkAcks until the next response starts so trailing binary
	// frames after barge-in cannot emit late playback.chunk.completed.
	s.ctxMu.Unlock()
}

// beginNewResponse arms a new assistant turn. It returns false when the frame
// still belongs to an interrupted run, so late audio/transcript events cannot
// clear suppressChunkAcks and re-ack after playback.stopped.
func (s *mossSession) beginNewResponse(runID string) bool {
	s.ctxMu.Lock()
	defer s.ctxMu.Unlock()
	interrupted := s.interruptedRunID
	if runID != "" && runID == interrupted {
		return false
	}
	if s.suppressChunkAcks && runID == "" {
		return false
	}
	s.suppressChunkAcks = false
	// Keep interruptedRunID so late frames from the barged-in run stay dropped
	// after the next turn starts.
	s.playbackCompletedSent = false
	s.audioDone = false
	s.responseStarted = true
	if runID != "" {
		s.runID = runID
	}
	return true
}

func mossTextDelta(prev, next string) string {
	if next == "" {
		return ""
	}
	if strings.HasPrefix(next, prev) {
		return strings.TrimPrefix(next, prev)
	}
	// Non-prefix replacement: emit whole text as a fresh delta chunk.
	if !utf8.ValidString(next) {
		return next
	}
	return next
}

func digString(m map[string]any, keys ...string) string {
	cur := any(m)
	for _, key := range keys {
		obj, ok := cur.(map[string]any)
		if !ok {
			return ""
		}
		cur = obj[key]
	}
	s, _ := cur.(string)
	return s
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}

// normalizeMossResponseStatus maps Moss turn statuses onto the shared
// terminal-event vocabulary. Moss uses aborted/failed for finished turns that
// should not tear down the WebSocket session.
func normalizeMossResponseStatus(status string) string {
	switch strings.ToLower(strings.TrimSpace(status)) {
	case "aborted", "failed":
		return "cancelled"
	default:
		return status
	}
}
