package realtimevoice

import (
	"context"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"strings"
	"sync"
	"time"

	"aico-agent/internal/logging"
	"github.com/google/uuid"
)

const duplexClockInterval = 100 * time.Millisecond

// Qwen Live and GPT-Live share continuous PCM, overlapping captions and
// graceful close, but have different session setup and delegation payloads.
type duplexSession struct {
	label string
	*jsonWebSocketTransport
	info     SessionInfo
	timeline *liveTranscript // only needed for metadata-only delegations

	output          chan Event
	stop            chan struct{}
	closeSession    sync.Once
	clock           sync.WaitGroup
	inputBytesPerMS int64
	onAudioSent     func(int) // Successful PCM bytes, including clock fill.
	inputMu         sync.Mutex
	nextFill        time.Time
}

func (s *duplexSession) Info() SessionInfo    { return s.info }
func (s *duplexSession) Events() <-chan Event { return s.output }

func (s *duplexSession) Close() error {
	s.closeSession.Do(func() {
		close(s.stop)
		s.clock.Wait()
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		if s.writeJSON(ctx, map[string]string{"type": "session.close", "event_id": uuid.NewString()}) == nil {
			select {
			case <-s.done:
			case <-ctx.Done():
			}
		}
	})
	return s.jsonWebSocketTransport.Close()
}

func (s *duplexSession) SendAudio(ctx context.Context, pcm []byte) error {
	if len(pcm) == 0 {
		return nil
	}
	s.inputMu.Lock()
	defer s.inputMu.Unlock()
	if err := s.appendAudio(ctx, pcm); err != nil {
		return err
	}
	// Allow jitter as well as the full duration of a batched capture.
	duration := time.Duration(len(pcm)) * time.Millisecond / time.Duration(s.inputBytesPerMS)
	s.nextFill = time.Now().Add(max(duration, duplexClockInterval) + 50*time.Millisecond)
	return nil
}

func (s *duplexSession) appendAudio(ctx context.Context, pcm []byte) error {
	err := s.writeJSON(ctx, map[string]string{"type": "session.input_audio.append", "audio": base64.StdEncoding.EncodeToString(pcm)})
	if err == nil && s.onAudioSent != nil {
		s.onAudioSent(len(pcm))
	}
	return err
}

// Live duplex advances text and delegated-result inference on its input
// audio timeline. Text sessions have no capture at all, and browser capture
// can stall. Fill only idle intervals, never replay missed frames in a burst.
func (s *duplexSession) keepInputClock() {
	ticker := time.NewTicker(duplexClockInterval)
	defer ticker.Stop()
	silence := make([]byte, s.inputBytesPerMS*duplexClockInterval.Milliseconds())
	for {
		select {
		case <-s.stop:
			return
		case <-s.done:
			return
		case now := <-ticker.C:
			if !s.inputMu.TryLock() {
				continue // a capture write is in flight
			}
			if now.Before(s.nextFill) {
				s.inputMu.Unlock()
				continue
			}
			ctx, cancel := context.WithTimeout(context.Background(), time.Second)
			err := s.appendAudio(ctx, silence)
			cancel()
			s.inputMu.Unlock()
			if err != nil {
				// Make a clock failure visible even with no microphone writer.
				_ = s.conn.Close()
				return
			}
		}
	}
}

// Duplex audio can span many exchanges, including gaps with no speech.
// Only use PCM above the noise floor to open or extend a local response.
// During a response, still play quiet chunks to preserve timing.
func duplexQuietPCM(pcm []byte) bool {
	const floor = 32 // about -60 dBFS for signed PCM16
	var energy int64
	for i := 0; i+1 < len(pcm); i += 2 {
		sample := int64(int16(binary.LittleEndian.Uint16(pcm[i:])))
		energy += sample * sample
	}
	return energy <= int64(len(pcm)/2)*floor*floor
}

func (s *duplexSession) forwardTurns() {
	forwardDuplexTurns(s.label, s.timeline, s.events, s.output, s.stop)
}

// Live sends independent, overlapping input and output deltas without
// transcript.done or response.done. Group quiet gaps for local use without
// committing audio or interrupting the server.
func forwardDuplexTurns(label string, timeline *liveTranscript, events <-chan Event, outputEvents chan<- Event, stop <-chan struct{}) {
	defer close(outputEvents)
	const quiet = 900 * time.Millisecond
	inputTimer, outputTimer := time.NewTimer(quiet), time.NewTimer(quiet)
	inputTimer.Stop()
	outputTimer.Stop()
	defer inputTimer.Stop()
	defer outputTimer.Stop()
	var input, output strings.Builder
	var recentInput string
	var recentTooLong bool
	var lastInputAt time.Time
	var inputConsumed bool
	var inputTurn, recentTurn uint64
	var delegations []pendingLiveDelegation
	var captionGrace <-chan time.Time
	var responseID, outputSource string
	var inputStart, inputEnd, outputEnd int
	// Keep the last caption's anchor after its timer fires: ASR can lag
	// even a completed reply.
	var replyStart int
	var replyID string
	afterGap := func(start, end int) bool {
		return end > 0 && start-end >= int(quiet.Milliseconds())
	}
	emit := func(e Event) {
		select {
		case outputEvents <- e:
		case <-stop:
		}
	}
	finishInput := func() {
		if input.Len() != 0 {
			inputTimer.Stop()
			// ASR can arrive after the first reply caption. Link earlier
			// speech to that reply so the Web UI inserts it above the draft.
			// Speech starting later is a new input, not part of that turn.
			anchor := ""
			if (inputStart > 0 || inputEnd > 0) && inputStart < replyStart {
				anchor = replyID
			}
			emit(Event{Kind: EventTranscriptFinal, Role: "user", Text: input.String(), TextSource: "audio", Final: true,
				AudioTurn: inputTurn, HistoryOnly: inputConsumed, SyntheticFinal: true,
				ResponseID: anchor, AudioStartMS: inputStart, AudioEndMS: inputEnd})
			input.Reset()
			inputConsumed = false
		}
	}
	flushDelegations := func(unfinishedTurn uint64) {
		if len(delegations) == 0 {
			return
		}
		for _, pending := range delegations {
			pending.event.AudioTurn = timeline.bind(pending)
			unfinished := (input.Len() > 0 && pending.event.AudioTurn == inputTurn) ||
				(unfinishedTurn != 0 && pending.event.AudioTurn == unfinishedTurn)
			if unfinished {
				if input.Len() > 0 && pending.event.AudioTurn == inputTurn {
					inputConsumed = true
				}
				if pending.event.Delegation != nil {
					pending.event.Delegation.CallerPartial = true
				}
			}
			emit(pending.event)
		}
		delegations, captionGrace = nil, nil
	}
	finishOutput := func(unfinishedTurn uint64) {
		if responseID == "" {
			return
		}
		outputTimer.Stop()
		// Emit any delegation buffered for caption grace before ResponseDone
		// settles the foreground turn.
		flushDelegations(unfinishedTurn)
		if output.Len() != 0 {
			emit(Event{Kind: EventTranscriptFinal, Role: "assistant", ResponseID: responseID, Text: output.String(), TextSource: outputSource, Final: true,
				AudioStartMS: replyStart, AudioEndMS: outputEnd})
			logging.Infof("agent", "realtime", "%s output transcript: response_id=%s start_ms=%d end_ms=%d transcript_bytes=%d", label, responseID, replyStart, outputEnd, output.Len())
			output.Reset()
		}
		emit(Event{Kind: EventResponseDone, ResponseID: responseID, Status: "completed"})
		responseID = ""
	}
	for {
		select {
		case <-stop:
			return
		case <-inputTimer.C:
			finishInput()
		case <-outputTimer.C:
			finishOutput(0)
		case <-captionGrace:
			flushDelegations(0)
		case e, ok := <-events:
			if !ok || e.Kind == EventClosed {
				inputConsumed = true // A disconnected stream may end mid-command.
				var unfinishedTurn uint64
				if input.Len() > 0 {
					unfinishedTurn = inputTurn
				}
				finishInput()
				finishOutput(unfinishedTurn)
				return
			}
			if e.Role == "user" {
				if input.Len() != 0 && afterGap(e.AudioStartMS, inputEnd) {
					finishInput()
				}
				if input.Len() == 0 {
					inputTurn++
					inputStart = e.AudioStartMS
				}
				e.AudioTurn = inputTurn
			}
			if timeline != nil {
				switch e.Kind {
				case EventTranscriptDelta:
					if timeline.record(e) {
						inputConsumed = true
					}
				case EventDelegationCreated:
					// A caption may arrive just after its delegation. Give
					// it a bounded window without stalling audio or the UI.
					if captionGrace == nil {
						captionGrace = time.After(300 * time.Millisecond)
					}
					delegations = append(delegations, timeline.pending(e))
					continue
				}
			}
			if timeline == nil && e.Kind == EventDelegationCreated && e.Delegation != nil && !e.Delegation.Supplement {
				// Qwen supplies its own objective. Use only a recent, unconsumed
				// caption for comparison, without waiting for late ASR.
				// Supplements and cancellations do not own new speech.
				if time.Since(lastInputAt) < TranscriptPairWindow {
					e.AudioTurn = recentTurn
				}
				if time.Since(lastInputAt) < 2*time.Second {
					e.Delegation.CallerTooLong = recentTooLong
					e.Delegation.CallerText = recentInput
					e.Delegation.CallerPartial = input.Len() > 0
				}
				recentTurn = 0
				recentInput = ""
				recentTooLong = false
				// Late punctuation must not make the same input fresh again.
				inputConsumed = input.Len() != 0
			}
			if e.Role == "user" {
				inputEnd = e.AudioEndMS
				input.WriteString(e.Text)
				if timeline == nil && !inputConsumed {
					recentTurn = inputTurn
					lastInputAt = time.Now()
					recentTooLong = input.Len() > 480
					if recentTooLong {
						recentInput = ""
					} else {
						recentInput = input.String()
					}
				}
				inputTimer.Reset(quiet)
			} else if e.Kind == EventAudio || e.Kind == EventTranscriptDelta {
				if e.Kind == EventAudio {
					if duplexQuietPCM(e.PCM) {
						if responseID != "" {
							e.ResponseID = responseID
							emit(e)
						}
						continue
					}
				}
				// Use the audio timeline as well as wall time: the socket
				// may deliver several seconds of captions together.
				if e.Kind == EventTranscriptDelta && output.Len() != 0 && afterGap(e.AudioStartMS, outputEnd) {
					finishOutput(0)
				}
				firstCaption := e.Kind == EventTranscriptDelta && output.Len() == 0
				if firstCaption && (e.AudioStartMS == 0 || inputStart <= e.AudioStartMS) {
					finishInput()
				}
				if responseID == "" {
					responseID = uuid.NewString()
					emit(Event{Kind: EventResponseStarted, ResponseID: responseID})
				}
				e.ResponseID = responseID
				if e.Kind == EventTranscriptDelta {
					if firstCaption {
						replyStart, replyID = e.AudioStartMS, responseID
						outputSource = "audio"
						if e.TextSource == "text" {
							outputSource = "text"
						}
					} else if e.textSeparator != "" {
						e.Text = e.textSeparator + e.Text
					}
					outputEnd = e.AudioEndMS
					output.WriteString(e.Text)
				}
				outputTimer.Reset(quiet)
			}
			emit(e)
		}
	}
}

func newDuplexSession(transport *jsonWebSocketTransport, label string) *duplexSession {
	return &duplexSession{jsonWebSocketTransport: transport, label: label,
		output: make(chan Event, cap(transport.events)), stop: make(chan struct{})}
}

func (s *duplexSession) start(ctx context.Context, cfg SessionConfig, inputRate int, clock bool, setupEvent any, translate func([]byte) []Event) error {
	s.inputBytesPerMS = int64(inputRate * 2 / 1000)
	s.jsonWebSocketTransport.start(translate)
	if err := s.writeJSON(ctx, setupEvent); err != nil {
		_ = s.jsonWebSocketTransport.Close()
		return err
	}
	setup := jsonAudioSession{jsonWebSocketTransport: s.jsonWebSocketTransport, info: newPCM16SessionInfo(cfg.SessionID, inputRate, 24000, Capabilities{
		ServerAuthoritativeTurnDetection: true, ServerAuthoritativeInterruption: true,
		InputTranscriptDisplayOnly: true,
	})}
	if err := setup.waitReady(ctx, 1); err != nil {
		_ = s.jsonWebSocketTransport.Close()
		return err
	}
	s.info = setup.Info()
	if clock {
		s.clock.Go(s.keepInputClock)
	}
	go s.forwardTurns()
	return nil
}

func duplexDelta(kind, delta string, startMS, endMS int) []Event {
	switch kind {
	case "session.input_transcript.delta", "session.output_transcript.delta":
		role := "assistant"
		if kind == "session.input_transcript.delta" {
			role = "user"
		}
		if delta != "" {
			return []Event{{Kind: EventTranscriptDelta, Role: role, Text: delta, TextSource: "audio",
				AudioStartMS: startMS, AudioEndMS: endMS}}
		}
	case "session.output_audio.delta":
		pcm, err := base64.StdEncoding.DecodeString(delta)
		if err != nil || len(pcm)%2 != 0 {
			return []Event{{Kind: EventError, Error: errors.New("live: invalid PCM16 audio delta")}}
		}
		if len(pcm) > 0 {
			return []Event{{Kind: EventAudio, PCM: pcm}}
		}
	}
	return nil
}
