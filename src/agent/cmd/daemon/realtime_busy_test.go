package main

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"aico-agent/internal/agent"
	"aico-agent/internal/agent/agentpath"
	"aico-agent/internal/agent/contextmanager"
	"aico-agent/internal/agent/messages"
	"aico-agent/internal/agent/realtimevoice"
	"aico-agent/internal/agent/tts"
	"aico-agent/internal/agenttask"
	streamcontract "aico-agent/internal/stream"
)

// Exercise the real daemon select loop, including its audio traffic and chat
// admission. The base provider deliberately has no ResponseInterrupter.
type busyTestSession struct {
	keepAlives   atomic.Int32
	audioErr     error
	events       chan realtimevoice.Event
	errs         chan error
	created      chan struct{}
	closed       chan struct{}
	toolResults  chan struct{}
	interrupted  chan struct{}
	blockCreate  bool
	capabilities realtimevoice.Capabilities
	textMu       sync.Mutex
	texts        []string
	images       []realtimevoice.Image
	receipt      string
}

func (s *busyTestSession) Info() realtimevoice.SessionInfo {
	return realtimevoice.SessionInfo{InputSampleRate: 16000, OutputSampleRate: 16000,
		Capabilities: s.capabilities}
}
func (s *busyTestSession) Events() <-chan realtimevoice.Event      { return s.events }
func (s *busyTestSession) Errors() <-chan error                    { return s.errs }
func (s *busyTestSession) Done() <-chan struct{}                   { return s.closed }
func (s *busyTestSession) SendAudio(context.Context, []byte) error { return s.audioErr }
func (s *busyTestSession) KeepAlive(context.Context) error {
	s.keepAlives.Add(1)
	return nil
}
func (s *busyTestSession) SendText(_ context.Context, text string) error {
	s.textMu.Lock()
	s.texts = append(s.texts, text)
	s.textMu.Unlock()
	return nil
}

func (s *busyTestSession) SendTextWithImages(ctx context.Context, text string, images []realtimevoice.Image) error {
	s.textMu.Lock()
	s.images = append(s.images, images...)
	s.textMu.Unlock()
	return s.SendText(ctx, text)
}

func (s *busyTestSession) sentImages() []realtimevoice.Image {
	s.textMu.Lock()
	defer s.textMu.Unlock()
	return slices.Clone(s.images)
}

func (s *busyTestSession) countTexts(substr string) int {
	s.textMu.Lock()
	defer s.textMu.Unlock()
	n := 0
	for _, text := range s.texts {
		if strings.Contains(text, substr) {
			n++
		}
	}
	return n
}

func (s *busyTestSession) lastText() string {
	s.textMu.Lock()
	defer s.textMu.Unlock()
	if len(s.texts) == 0 {
		return ""
	}
	return s.texts[len(s.texts)-1]
}
func (s *busyTestSession) lastReceipt() string {
	s.textMu.Lock()
	defer s.textMu.Unlock()
	return s.receipt
}
func (s *busyTestSession) SendToolResult(_ context.Context, _, output string) error {
	s.textMu.Lock()
	s.receipt = output
	s.textMu.Unlock()
	s.toolResults <- struct{}{}
	return nil
}
func (s *busyTestSession) CreateResponse(ctx context.Context) error {
	s.created <- struct{}{}
	if s.blockCreate {
		<-ctx.Done()
		return ctx.Err()
	}
	return nil
}
func (s *busyTestSession) Close() error { close(s.closed); return nil }

type busyInterruptSession struct {
	*busyTestSession
	interruptErr error
	ackTimeout   time.Duration
}

func (s *busyInterruptSession) Interrupt(context.Context, realtimevoice.ResponseInterruption) error {
	s.interrupted <- struct{}{}
	return s.interruptErr
}

func (s *busyInterruptSession) InterruptionAckTimeout() time.Duration { return s.ackTimeout }

type busyTestProvider struct{ session realtimevoice.Session }

func (p busyTestProvider) Open(context.Context, realtimevoice.SessionConfig) (realtimevoice.Session, error) {
	return p.session, nil
}

func busyTestAudio(t *testing.T) string {
	t.Helper()
	// macOS Unix socket paths cannot accommodate the usual long t.TempDir path.
	dir, err := os.MkdirTemp("/tmp", "busy-audio-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	path := filepath.Join(dir, "audio.sock")
	listener, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { listener.Close() })
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			go func() {
				defer conn.Close()
				for {
					var prefix [12]byte
					if _, err := io.ReadFull(conn, prefix[:]); err != nil {
						return
					}
					header := make([]byte, binary.LittleEndian.Uint32(prefix[:4]))
					if _, err := io.ReadFull(conn, header); err != nil {
						return
					}
					if _, err := io.CopyN(io.Discard, conn, int64(binary.LittleEndian.Uint64(prefix[4:]))); err != nil {
						return
					}
					var req struct {
						Op string `json:"op"`
					}
					if json.Unmarshal(header, &req) != nil {
						return
					}
					response := []byte(`{"status":"OK","session_id":"1"}`)
					if req.Op == "health" && busyTestStillPlaying.Load() {
						response = []byte(`{"status":"OK","playback_sessions":1}`)
					}
					var pcm []byte
					if req.Op == "read_record_chunk" {
						time.Sleep(5 * time.Millisecond)
						pcm = make([]byte, 320) // Continuous mic traffic must not reset the watchdog.
					}
					binary.LittleEndian.PutUint32(prefix[:4], uint32(len(response)))
					binary.LittleEndian.PutUint64(prefix[4:], uint64(len(pcm)))
					if _, err := conn.Write(append(append(prefix[:], response...), pcm...)); err != nil {
						return
					}
				}
			}()
		}
	}()
	return path
}

func startBusyTestSession(t *testing.T, timeout time.Duration, bridges ...*realtimeChatBridge) (*busyTestSession, *realtimeChatBridge, <-chan error) {
	return startBusyTestSessionWithBlockedCreate(t, timeout, false, bridges...)
}

func startBusyTestSessionWithBlockedCreate(t *testing.T, timeout time.Duration, blockCreate bool, bridges ...*realtimeChatBridge) (*busyTestSession, *realtimeChatBridge, <-chan error) {
	return startBusyTestSessionConfigured(t, timeout, blockCreate, nil, 0, false, bridges...)
}

// busyTestSemanticSink, when set before a session starts, receives that
// session's semantic events.
var busyTestSemanticSink streamcontract.EventSink

// busyTestTasks, when set before a session starts, is that session's
// background task manager.
var busyTestTasks *agenttask.Manager

// busyTestStillPlaying makes the fake audio_service report queued speech, so a
// playback drain does not finish until it is cleared.
var busyTestStillPlaying atomic.Bool

// busyTestConfigDir is the config directory of the last started session.
var busyTestConfigDir string

func startBusyTestSessionConfigured(t *testing.T, timeout time.Duration, blockCreate bool, interruptErr *error, ackTimeout time.Duration, explicitTools bool, bridges ...*realtimeChatBridge) (*busyTestSession, *realtimeChatBridge, <-chan error) {
	t.Helper()
	return startBusyTestSessionWithCapabilities(t, timeout, blockCreate, interruptErr, ackTimeout, realtimevoice.Capabilities{
		EmitsSpeechEvents: true, ExplicitToolContinuation: explicitTools,
	}, bridges...)
}

func startBusyTestSessionWithCapabilities(t *testing.T, timeout time.Duration, blockCreate bool, interruptErr *error, ackTimeout time.Duration, capabilities realtimevoice.Capabilities, bridges ...*realtimeChatBridge) (*busyTestSession, *realtimeChatBridge, <-chan error) {
	return startBusyTestSessionWithRouter(t, timeout, blockCreate, interruptErr, ackTimeout, capabilities, nil, bridges...)
}

func startBusyTestSessionWithRouter(t *testing.T, timeout time.Duration, blockCreate bool, interruptErr *error, ackTimeout time.Duration, capabilities realtimevoice.Capabilities, router *delegationTestModel, bridges ...*realtimeChatBridge) (*busyTestSession, *realtimeChatBridge, <-chan error) {
	t.Helper()
	return busySessionSetup{
		blockCreate: blockCreate, interruptErr: interruptErr, ackTimeout: ackTimeout,
		capabilities: capabilities, router: router,
	}.start(t, timeout, bridges...)
}

type busySessionSetup struct {
	blockCreate  bool
	interruptErr *error
	ackTimeout   time.Duration
	capabilities realtimevoice.Capabilities
	router       *delegationTestModel
	tools        *agent.ToolSet
	audio        *watchdogAudio
	model        string
}

// Socket reads prevent synctest's clock from advancing. Keep microphone traffic
// and provider audio in the real session loop, but use in-memory endpoints.
type watchdogAudio struct {
	pcm      chan []byte
	started  chan struct{}
	stopped  chan struct{}
	playback tts.AudioServiceBackend
}

func (*watchdogAudio) Route() agent.RealtimeAudioRoute          { return agent.RealtimeAudioRouteDevice }
func (a *watchdogAudio) Recording() agent.AudioRecordingBackend { return a }
func (a *watchdogAudio) Playback() tts.AudioServiceBackend {
	if a.playback != nil {
		return a.playback
	}
	return &silentRealtimePlayback{}
}
func (*watchdogAudio) Close(string) {}
func (a *watchdogAudio) StartRecording(agent.AudioFormat) (*agent.RecordStartResult, error) {
	close(a.started)
	return &agent.RecordStartResult{SessionID: 1}, nil
}
func (a *watchdogAudio) ReadRecordChunk(uint64, uint32) (*agent.AudioChunkResult, error) {
	if a.pcm != nil {
		select {
		case pcm := <-a.pcm:
			return &agent.AudioChunkResult{PCM: pcm}, nil
		case <-a.stopped:
			return &agent.AudioChunkResult{EndOfStream: true}, nil
		}
	}
	select {
	case <-a.stopped:
		return &agent.AudioChunkResult{EndOfStream: true}, nil
	case <-time.After(5 * time.Millisecond):
		return &agent.AudioChunkResult{PCM: make([]byte, 320)}, nil
	}
}
func (a *watchdogAudio) StopRecording(uint64) error {
	close(a.stopped)
	return nil
}

func watchdogSession() busySessionSetup {
	return busySessionSetup{
		audio:        &watchdogAudio{started: make(chan struct{}), stopped: make(chan struct{})},
		capabilities: realtimevoice.Capabilities{EmitsSpeechEvents: true},
	}
}

func (setup busySessionSetup) start(t *testing.T, timeout time.Duration, bridges ...*realtimeChatBridge) (*busyTestSession, *realtimeChatBridge, <-chan error) {
	t.Helper()
	s := &busyTestSession{events: make(chan realtimevoice.Event, 32), errs: make(chan error, 1), created: make(chan struct{}, 32), closed: make(chan struct{}), toolResults: make(chan struct{}, 32)}
	s.blockCreate = setup.blockCreate
	s.capabilities = setup.capabilities
	s.interrupted = make(chan struct{}, 8)
	var raw realtimevoice.Session = s
	if setup.interruptErr != nil {
		raw = &busyInterruptSession{busyTestSession: s, interruptErr: *setup.interruptErr, ackTimeout: setup.ackTimeout}
	}
	registry := realtimevoice.NewProviderRegistry()
	registry.Register("gemini", func(realtimevoice.ProviderConfig) realtimevoice.Provider { return busyTestProvider{raw} })
	busyTestConfigDir = t.TempDir()
	cfg := agent.Config{ConfigDir: busyTestConfigDir, Locale: "zh-CN", VoiceModel: agent.VoiceModelConfig{Provider: "gemini", Model: setup.model},
		Audio: agent.AudioConfig{Backend: "audio_service", SampleRate: 16000, Channels: 1, BitWidth: 16}}
	var voice *agent.RealtimeVoiceSession
	if setup.audio == nil {
		cfg.Audio.Socket = busyTestAudio(t)
	} else {
		voice = agent.NewRealtimeVoiceSession(setup.audio)
	}
	bridge := newRealtimeChatBridge()
	if len(bridges) > 0 {
		bridge = bridges[0]
	}
	signals := make(chan os.Signal, 1)
	done := make(chan error, 1)
	sink := busyTestSemanticSink
	var runtime *agent.Runtime
	if setup.router != nil {
		runtime = agent.NewRuntimeWithDeps(cfg, setup.router, nil, setup.tools, agent.NewSkillIndex())
		t.Cleanup(func() { runtime.Close() })
	}
	tasks := busyTestTasks
	go func() {
		done <- runRealtimeSessionWithRegistryAndSink(cfg, signals, runtime, tasks, registry, sink, timeout, voice, bridge)
	}()
	t.Cleanup(func() {
		signals <- os.Interrupt
		select {
		case <-s.closed:
			// The test owns the provider stream. End it after the last send
			// so the managed session's event forwarder can exit.
			close(s.events)
		case <-time.After(2 * time.Second):
			t.Error("session did not close")
		}
	})
	if setup.audio != nil {
		// Let the wakeup cue finish before tests synchronize on provider events.
		select {
		case <-setup.audio.started:
		case err := <-done:
			t.Fatalf("session startup: %v", err)
		case <-time.After(2 * time.Second):
			t.Fatal("recording did not start")
		}
	}
	return s, bridge, done
}

func TestRealtimeBusyCancelClosesUninterruptibleSession(t *testing.T) {
	s, bridge, done := startBusyTestSession(t, 60*time.Second)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	events, err := bridge.Handle(ctx, agent.RealtimeChatRequest{RequestID: "cancel-me", Message: "hello"})
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-s.created:
	case err := <-done:
		t.Fatalf("session startup: %v", err)
	case <-time.After(2 * time.Second):
		t.Fatal("response not requested")
	}
	cancel()
	select {
	case <-s.closed:
	case <-time.After(500 * time.Millisecond):
		t.Fatal("canceled Gemini-like request still owns the session; following requests can remain busy")
	}
	drainBusyEvents(t, events)
	bridge.mu.RLock()
	active := bridge.active
	bridge.mu.RUnlock()
	if active {
		t.Fatal("closed session still admits commands")
	}
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("session exit = %v, want cancellation", err)
	}
	// The next request uses a fresh provider session through the SAME bridge.
	next, _, nextDone := startBusyTestSession(t, time.Second, bridge)
	nextEvents := busyTestRequest(t, next, bridge, nextDone, "after-cancel")
	next.events <- realtimevoice.Event{Kind: realtimevoice.EventResponseDone, Status: "completed"}
	requireBusyEvent(t, nextEvents, agent.RealtimeChatEventDone)
}

func TestRealtimeBusyNoOutputTimesOutDespiteMicTraffic(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, bridge, done := watchdogSession().start(t, 100*time.Millisecond)
		events := busyTestRequest(t, s, bridge, done, "stalled")
		requireBusyTimeout(t, events)
		select {
		case <-s.closed:
		case <-time.After(time.Second):
			t.Fatal("timed-out session not closed")
		}
	})
}

func TestRealtimeBusyCancelDuringCreateClosesSession(t *testing.T) {
	s, bridge, done := startBusyTestSessionWithBlockedCreate(t, time.Second, true)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if _, err := bridge.Handle(ctx, agent.RealtimeChatRequest{RequestID: "cancel-create", Message: "hello"}); err != nil {
		t.Fatal(err)
	}
	select {
	case <-s.created:
	case err := <-done:
		t.Fatalf("startup: %v", err)
	case <-time.After(time.Second):
		t.Fatal("create not reached")
	}
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("exit=%v, want cancellation", err)
		}
	case <-time.After(500 * time.Millisecond):
		t.Fatal("partially sent response retained its session after cancellation")
	}
}

// Shared assertion used by the timeout tests below.
func requireBusyTimeout(t *testing.T, events <-chan agent.RealtimeChatEvent) {
	t.Helper()
	select {
	case event := <-events:
		if event.Type != agent.RealtimeChatEventError || !strings.Contains(event.Error, "no progress") {
			t.Fatalf("event = %+v, want explicit no-progress timeout", event)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("stalled response never timed out")
	}
}

func busyTestRequest(t *testing.T, s *busyTestSession, bridge *realtimeChatBridge, done <-chan error, id string) <-chan agent.RealtimeChatEvent {
	t.Helper()
	events, err := bridge.Handle(context.Background(), agent.RealtimeChatRequest{RequestID: id, Message: "hello"})
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-s.created:
	case err := <-done:
		t.Fatalf("session exited before requesting response: %v", err)
	case <-time.After(2 * time.Second):
		t.Fatal("response not requested")
	}
	return events
}

func requireBusyEvent(t *testing.T, events <-chan agent.RealtimeChatEvent, kind string) {
	t.Helper()
	select {
	case event, ok := <-events:
		if !ok || event.Type != kind {
			t.Fatalf("event=%+v open=%t, want %s", event, ok, kind)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("missing %s", kind)
	}
}

func TestRealtimeBusyStreamingRenewsDeadlineAndCompletionDisarmsIt(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, bridge, done := watchdogSession().start(t, 250*time.Millisecond)
		events := busyTestRequest(t, s, bridge, done, "streaming")
		s.events <- realtimevoice.Event{Kind: realtimevoice.EventResponseStarted, ResponseID: "r1"}
		// Total response time exceeds the timeout, but each real delta renews it.
		for range 5 {
			time.Sleep(80 * time.Millisecond)
			s.events <- realtimevoice.Event{Kind: realtimevoice.EventTranscriptDelta, Role: "assistant", TextSource: "text", Text: "word", ResponseID: "r1"}
			requireBusyEvent(t, events, agent.RealtimeChatEventDelta)
		}
		s.events <- realtimevoice.Event{Kind: realtimevoice.EventResponseDone, ResponseID: "r1", Status: "completed"}
		requireBusyEvent(t, events, agent.RealtimeChatEventDone)
		select {
		case err := <-done:
			t.Fatalf("idle conversation closed after completion: %v", err)
		case <-time.After(350 * time.Millisecond):
		}
		next := busyTestRequest(t, s, bridge, done, "next-turn")
		// Late output from the retired response must not complete the new request.
		s.events <- realtimevoice.Event{Kind: realtimevoice.EventResponseDone, ResponseID: "r1", Status: "completed"}
		s.events <- realtimevoice.Event{Kind: realtimevoice.EventResponseStarted, ResponseID: "r2"}
		requireBusyTimeout(t, next)
	})
}

func TestRealtimeBusyNoiseDoesNotKeepStalledResponseAlive(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const timeout = 150 * time.Millisecond
		s, bridge, done := watchdogSession().start(t, timeout)
		events := busyTestRequest(t, s, bridge, done, "noise")
		s.events <- realtimevoice.Event{Kind: realtimevoice.EventResponseStarted, ResponseID: "current"}
		start := time.Now()
		time.Sleep(timeout / 2)
		s.events <- realtimevoice.Event{Kind: realtimevoice.EventReady}
		s.events <- realtimevoice.Event{Kind: realtimevoice.EventUsage}
		s.events <- realtimevoice.Event{Kind: realtimevoice.EventTranscriptDelta, Role: "user", Text: "mic"}
		s.events <- realtimevoice.Event{Kind: realtimevoice.EventAudio, ResponseID: "stale", PCM: []byte{0, 0}}
		s.events <- realtimevoice.Event{Kind: realtimevoice.EventTranscriptDelta, Role: "assistant", ResponseID: "current", Text: ""}
		requireBusyTimeout(t, events)
		if elapsed := time.Since(start); elapsed != timeout {
			t.Fatalf("timeout after %v, want original deadline %v", elapsed, timeout)
		}
	})
}

func TestRealtimeBusyAudioAndToolProgressRenewDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, bridge, done := watchdogSession().start(t, 300*time.Millisecond)
		events := busyTestRequest(t, s, bridge, done, "audio-tool")
		s.events <- realtimevoice.Event{Kind: realtimevoice.EventResponseStarted, ResponseID: "r"}
		// Each gap fits the idle budget, but skipping either renewal must time out.
		time.Sleep(180 * time.Millisecond)
		s.events <- realtimevoice.Event{Kind: realtimevoice.EventAudio, ResponseID: "r", PCM: make([]byte, 320)}
		time.Sleep(180 * time.Millisecond)
		s.events <- realtimevoice.Event{Kind: realtimevoice.EventToolCall, ResponseID: "r", CallID: "tool", Name: "unknown_tool", Arguments: "{}"}
		select {
		case <-s.toolResults:
		case err := <-done:
			t.Fatalf("session exited before tool result: %v", err)
		case <-time.After(time.Second):
			t.Fatal("tool result not sent")
		}
		time.Sleep(180 * time.Millisecond)
		s.events <- realtimevoice.Event{Kind: realtimevoice.EventResponseDone, ResponseID: "r", Status: "completed"}
		requireBusyEvent(t, events, agent.RealtimeChatEventDone)
	})
}

type delegationPlayback struct {
	silentRealtimePlayback
	bytes atomic.Int64
}

func (p *delegationPlayback) WritePlayChunk(_ uint64, pcm []byte, _ bool) error {
	p.bytes.Add(int64(len(pcm)))
	return nil
}

func TestRealtimeDelegationCue(t *testing.T) {
	for _, mode := range []string{"slow", "fast", "speaking", "cancelled"} {
		t.Run(mode, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				setup := watchdogSession()
				out := &delegationPlayback{}
				setup.audio.playback = out
				release := make(chan struct{})
				unblock := sync.OnceFunc(func() { close(release) })
				defer unblock()
				setup.router = &delegationTestModel{answer: func(string) string {
					<-release
					return `{"actions":[]}`
				}}
				busyTestTasks = agenttask.NewManager(staticTaskRunner{})
				t.Cleanup(func() { busyTestTasks.Close(); busyTestTasks = nil })
				s, _, _ := setup.start(t, 5*time.Second)
				s.events <- realtimevoice.Event{Kind: realtimevoice.EventResponseStarted, ResponseID: "r"}
				s.events <- realtimevoice.Event{Kind: realtimevoice.EventToolCall, ResponseID: "r", CallID: "c", Name: "delegate", Arguments: `{"objective":"tap Search"}`}
				switch mode {
				case "fast":
					unblock()
				case "speaking":
					s.events <- realtimevoice.Event{Kind: realtimevoice.EventAudio, ResponseID: "r", PCM: make([]byte, 320)}
				case "cancelled":
					s.events <- realtimevoice.Event{Kind: realtimevoice.EventResponseCancelled, ResponseID: "r"}
				}
				synctest.Wait()
				before := out.bytes.Load()
				time.Sleep(time.Second)
				synctest.Wait()
				if extra := out.bytes.Load() - before; (extra > 0) != (mode == "slow") {
					t.Fatalf("unexpected audio while waiting for the helper: %d new bytes", extra)
				}
				if mode != "fast" && len(s.toolResults) != 0 {
					t.Fatal("sent a tool result before routing finished")
				}
				unblock()
				synctest.Wait()
				if (len(s.toolResults) == 1) != (mode != "cancelled") {
					t.Fatalf("unexpected number of receipts: %d", len(s.toolResults))
				}
			})
		})
	}
}

func TestRealtimeInterruptionPreservesNegatedTranscriptAcrossOldResponseTerminal(t *testing.T) {
	for _, tc := range []struct {
		name              string
		emitsSpeechEvents bool
		displayOnly       bool
		oldTerminal       realtimevoice.EventKind
		oldStatus         string
		interrupted       bool
		wantRouterCalls   int
	}{
		{name: "cancel after speech_started and new final", emitsSpeechEvents: true, oldTerminal: realtimevoice.EventResponseCancelled, oldStatus: "cancelled", interrupted: true, wantRouterCalls: 1},
		{name: "old done after speech_started and new final", emitsSpeechEvents: true, oldTerminal: realtimevoice.EventResponseDone, oldStatus: "completed", interrupted: true, wantRouterCalls: 1},
		{name: "cancel without speech_started after new final", emitsSpeechEvents: false, oldTerminal: realtimevoice.EventResponseCancelled, oldStatus: "cancelled", interrupted: true, wantRouterCalls: 1},
		{name: "seed display-only old done after new final", emitsSpeechEvents: false, displayOnly: true, oldTerminal: realtimevoice.EventResponseDone, oldStatus: "completed", interrupted: true, wantRouterCalls: 1},
		{name: "completed reply clears prior turn transcript", emitsSpeechEvents: false, oldTerminal: realtimevoice.EventResponseDone, oldStatus: "completed", interrupted: false, wantRouterCalls: 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				setup := watchdogSession()
				setup.capabilities.EmitsSpeechEvents = tc.emitsSpeechEvents
				setup.capabilities.InputTranscriptDisplayOnly = tc.displayOnly
				setup.capabilities.ServerAuthoritativeTurnDetection = tc.displayOnly
				setup.capabilities.ServerAuthoritativeInterruption = tc.displayOnly
				cfg := agent.DefaultConfig()
				cfg.ConfigDir = t.TempDir()
				setup.tools = agent.NewBuiltinToolSetFromConfig(cfg, agent.ProxyConfig{})
				setup.tools.RegisterEnterTextTool(delegationTestModel{}, cfg.DeviceTypeOrDefault)
				var routerInputs []string
				setup.router = &delegationTestModel{answer: func(input string) string {
					routerInputs = append(routerInputs, input)
					return `{"actions":[]}`
				}}
				busyTestTasks = agenttask.NewManager(staticTaskRunner{})
				busyTestTasks.Suspend()
				t.Cleanup(func() { busyTestTasks.Close(); busyTestTasks = nil })
				s, _, _ := setup.start(t, 5*time.Second)

				if tc.interrupted {
					if tc.displayOnly {
						s.events <- realtimevoice.Event{Kind: realtimevoice.EventInputCommitted, ItemID: "u1"}
						s.events <- realtimevoice.Event{Kind: realtimevoice.EventTranscriptFinal, Role: "user", TextSource: "audio", ItemID: "u1", Text: "你好", Final: true}
					}
					s.events <- realtimevoice.Event{Kind: realtimevoice.EventResponseStarted, ResponseID: "r1"}
					synctest.Wait()
					if tc.emitsSpeechEvents {
						s.events <- realtimevoice.Event{Kind: realtimevoice.EventSpeechStarted, ItemID: "u2"}
					}
					if tc.displayOnly {
						s.events <- realtimevoice.Event{Kind: realtimevoice.EventInputCommitted, ItemID: "u2", PreviousItemID: "u1"}
					}
					s.events <- realtimevoice.Event{Kind: realtimevoice.EventTranscriptFinal, Role: "user", TextSource: "audio", ItemID: "u2", Text: "不要打开微信", Final: true}
					synctest.Wait()
					s.events <- realtimevoice.Event{Kind: tc.oldTerminal, ResponseID: "r1", Status: tc.oldStatus}
					synctest.Wait()
				} else {
					s.events <- realtimevoice.Event{Kind: realtimevoice.EventTranscriptFinal, Role: "user", TextSource: "audio", ItemID: "u1", Text: "不要打开微信", Final: true}
					s.events <- realtimevoice.Event{Kind: realtimevoice.EventResponseStarted, ResponseID: "r1"}
					s.events <- realtimevoice.Event{Kind: tc.oldTerminal, ResponseID: "r1", Status: tc.oldStatus}
					synctest.Wait()
				}

				s.events <- realtimevoice.Event{Kind: realtimevoice.EventResponseStarted, ResponseID: "r2"}
				s.events <- realtimevoice.Event{Kind: realtimevoice.EventToolCall, ResponseID: "r2", CallID: "c2", Name: "delegate", Arguments: `{"objective":"打开微信"}`}
				synctest.Wait()

				if len(routerInputs) != tc.wantRouterCalls {
					t.Fatalf("router calls = %d, want %d (active tasks=%+v)", len(routerInputs), tc.wantRouterCalls, busyTestTasks.Active())
				}
				if tc.interrupted {
					if len(busyTestTasks.Active()) != 0 {
						t.Fatalf("negated interruption dispatched local launch: %+v", busyTestTasks.Active())
					}
					if !strings.Contains(routerInputs[0], "不要打开微信") {
						t.Fatalf("router input lost interrupting transcript: %s", routerInputs[0])
					}
				} else if active := busyTestTasks.Active(); len(active) != 1 || active[0].FirstStep == nil || active[0].FirstStep.Command != "device-cli open WeChat" {
					t.Fatalf("next turn after completed reply did not use local launch: %+v", active)
				}
			})
		})
	}
}

func TestRealtimeBusySpeechStoppedReleasesAdmission(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, bridge, done := watchdogSession().start(t, 100*time.Millisecond)
		events := busyTestRequest(t, s, bridge, done, "setup")
		s.events <- realtimevoice.Event{Kind: realtimevoice.EventResponseDone, Status: "completed"}
		requireBusyEvent(t, events, agent.RealtimeChatEventDone)
		s.events <- realtimevoice.Event{Kind: realtimevoice.EventSpeechStarted}
		s.events <- realtimevoice.Event{Kind: realtimevoice.EventSpeechStopped}
		synctest.Wait() // Process the speech stop before admitting the next chat.
		next := busyTestRequest(t, s, bridge, done, "after-speech-stopped")
		s.events <- realtimevoice.Event{Kind: realtimevoice.EventResponseDone, Status: "completed"}
		requireBusyEvent(t, next, agent.RealtimeChatEventDone)
	})
}

func TestRealtimeFunctionEndAfterFarewell(t *testing.T) {
	release := make(chan struct{})
	router := &delegationTestModel{answer: func(string) string {
		<-release
		return `{"actions":[{"action":"end_conversation"}]}`
	}}
	s, bridge, done := startBusyTestSessionWithRouter(t, 5*time.Second, false, nil, 0, realtimevoice.Capabilities{}, router)
	unblock := sync.OnceFunc(func() { close(release) })
	defer unblock()
	chat := busyTestRequest(t, s, bridge, done, "farewell")
	s.events <- realtimevoice.Event{Kind: realtimevoice.EventResponseStarted, ResponseID: "r"}
	s.events <- realtimevoice.Event{Kind: realtimevoice.EventToolCall, ResponseID: "r", CallID: "end", Name: "delegate", Arguments: `{"objective":"end this conversation"}`}
	s.events <- realtimevoice.Event{Kind: realtimevoice.EventResponseDone, ResponseID: "r"}
	requireBusyEvent(t, chat, agent.RealtimeChatEventDone)
	unblock()
	select {
	case err := <-done:
		if err != nil || len(s.toolResults) != 1 {
			t.Fatalf("session ended with err=%v, receipts=%d", err, len(s.toolResults))
		}
	case <-time.After(2 * time.Second):
		t.Fatal("session waited for a second farewell")
	}
}

func TestRealtimeBusyQueuedChatReleasesWhenSpeechStopsAfterResponseTerminal(t *testing.T) {
	router := &delegationTestModel{answer: func(string) string { return `{"actions":[{"action":"end_conversation"}]}` }}
	s, bridge, done := startBusyTestSessionWithRouter(t, time.Second, false, nil, 0, realtimevoice.Capabilities{EmitsSpeechEvents: true}, router)

	// Put an otherwise idle provider response into the farewell state so the
	// next WebUI request is parked while the response is still active.
	s.events <- realtimevoice.Event{Kind: realtimevoice.EventResponseStarted, ResponseID: "farewell"}
	s.events <- realtimevoice.Event{Kind: realtimevoice.EventToolCall, ResponseID: "farewell", CallID: "farewell", Name: "delegate", Arguments: `{"objective":"end our conversation"}`}
	select {
	case <-s.toolResults:
	case err := <-done:
		t.Fatalf("session exited before farewell tool result: %v", err)
	case <-time.After(time.Second):
		t.Fatal("farewell tool result was not sent")
	}
	// The second tool result is a barrier after sleep.request() has run.
	s.events <- realtimevoice.Event{Kind: realtimevoice.EventToolCall, ResponseID: "farewell", CallID: "barrier", Name: "unknown_tool", Arguments: "{}"}
	select {
	case <-s.toolResults:
	case err := <-done:
		t.Fatalf("session exited before farewell barrier: %v", err)
	case <-time.After(time.Second):
		t.Fatal("farewell barrier was not processed")
	}

	events, err := bridge.Handle(context.Background(), agent.RealtimeChatRequest{RequestID: "queued-after-speech", Message: "hello"})
	if err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(time.Second)
	for realtimeChatPending(bridge, nil) {
		if time.Now().After(deadline) {
			t.Fatal("queued chat command was not admitted to the realtime loop")
		}
		time.Sleep(time.Millisecond)
	}

	// Providers can acknowledge the response before they report that the
	// interrupting speech stopped. The queued request must be retried from the
	// latter event instead of remaining busy forever.
	s.events <- realtimevoice.Event{Kind: realtimevoice.EventSpeechStarted}
	s.events <- realtimevoice.Event{Kind: realtimevoice.EventResponseDone, ResponseID: "farewell", Status: "completed"}
	s.events <- realtimevoice.Event{Kind: realtimevoice.EventSpeechStopped}
	select {
	case <-s.created:
	case err := <-done:
		t.Fatalf("session exited before queued response: %v", err)
	case <-time.After(time.Second):
		t.Fatal("queued chat was not started after speech stopped")
	}
	s.events <- realtimevoice.Event{Kind: realtimevoice.EventResponseDone, Status: "completed"}
	requireBusyEvent(t, events, agent.RealtimeChatEventDone)
}

func TestRealtimeBusyGeminiInterruptionTerminalReleasesChat(t *testing.T) {
	s, bridge, done := startBusyTestSession(t, time.Second)
	events := busyTestRequest(t, s, bridge, done, "interrupted")
	s.events <- realtimevoice.Event{Kind: realtimevoice.EventResponseStarted}
	s.events <- realtimevoice.Event{Kind: realtimevoice.EventInterruption, At: "assistant"}
	s.events <- realtimevoice.Event{Kind: realtimevoice.EventResponseCancelled, Status: "cancelled"}
	requireBusyEvent(t, events, agent.RealtimeChatEventDone)
	next := busyTestRequest(t, s, bridge, done, "after-interruption")
	s.events <- realtimevoice.Event{Kind: realtimevoice.EventResponseDone, Status: "completed"}
	requireBusyEvent(t, next, agent.RealtimeChatEventDone)
}

func TestRealtimeTurnStateInterruptedAnonymousTerminalPreservesNewInput(t *testing.T) {
	state := realtimeTurnState{}
	state.responseStarted("")
	state.responseInterrupted()
	if state.canInjectResponse() {
		t.Fatal("interrupted response admitted another request before terminal acknowledgement")
	}
	state.userTranscriptObserved()
	if !state.responseFinished("") {
		t.Fatal("Gemini turn_complete was rejected after interrupted")
	}
	if !state.inputTurnPending {
		t.Fatal("old terminal consumed the interrupting user's new input")
	}
	if !state.responseStarted("") || !state.responseFinished("") || !state.canInjectResponse() {
		t.Fatal("new turn did not finish cleanly")
	}
	if state.responseFinished("") {
		t.Fatal("duplicate terminal was accepted")
	}
}

func TestRealtimeBusySupportedCancelWaitsForAckAndKeepsSession(t *testing.T) {
	var interruptErr error
	s, bridge, done := startBusyTestSessionConfigured(t, time.Second, false, &interruptErr, 0, false)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	events, err := bridge.Handle(ctx, agent.RealtimeChatRequest{RequestID: "cancel", Message: "hello"})
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-s.created:
	case err := <-done:
		t.Fatal(err)
	case <-time.After(time.Second):
		t.Fatal("no request")
	}
	s.events <- realtimevoice.Event{Kind: realtimevoice.EventResponseStarted, ResponseID: "old"}
	cancel()
	select {
	case <-s.interrupted:
	case <-time.After(time.Second):
		t.Fatal("provider interrupt not called")
	}
	drainBusyEvents(t, events)
	probe, err := bridge.Handle(t.Context(), agent.RealtimeChatRequest{RequestID: "before-ack", Message: "hello"})
	if err != nil {
		t.Fatal(err)
	}
	requireBusyEvent(t, probe, agent.RealtimeChatEventError)
	s.events <- realtimevoice.Event{Kind: realtimevoice.EventInterruption, ResponseID: "old"}
	s.events <- realtimevoice.Event{Kind: realtimevoice.EventResponseCancelled, ResponseID: "old", Status: "cancelled"}
	// Observe processing via a subsequent queued event, not a timing sleep.
	s.events <- realtimevoice.Event{Kind: realtimevoice.EventTranscriptDelta, Role: "assistant", ResponseID: "old", Text: "late"}
	deadline := time.After(time.Second)
	for {
		reply, err := bridge.Handle(t.Context(), agent.RealtimeChatRequest{RequestID: "after-ack", Message: "hello"})
		if err != nil {
			t.Fatal(err)
		}
		select {
		case <-s.created:
			s.events <- realtimevoice.Event{Kind: realtimevoice.EventResponseDone, Status: "completed"}
			requireBusyEvent(t, reply, agent.RealtimeChatEventDone)
			select {
			case <-s.closed:
				t.Fatal("supported cancellation closed session")
			default:
			}
			return
		case e := <-reply:
			if e.Type != agent.RealtimeChatEventError || e.Error != "realtime response is busy" {
				t.Fatalf("unexpected event=%+v", e)
			}
		case <-deadline:
			t.Fatal("terminal acknowledgement did not release admission")
		}
	}
}

func TestRealtimeBusyCancelFailureClosesSession(t *testing.T) {
	failure := errors.New("interrupt write failed")
	s, bridge, done := startBusyTestSessionConfigured(t, time.Second, false, &failure, 0, false)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	bridge.Handle(ctx, agent.RealtimeChatRequest{RequestID: "cancel-failure", Message: "hello"})
	select {
	case <-s.created:
	case <-time.After(time.Second):
		t.Fatal("no request")
	}
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, failure) {
			t.Fatalf("exit=%v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("failed cancel kept session")
	}
}

func TestRealtimeBusyCancelMissingAck(t *testing.T) {
	for _, tc := range []struct {
		name       string
		ackTimeout time.Duration
		wantError  string
	}{
		{"provider timeout", 100 * time.Millisecond, "acknowledgement timed out"},
		{"watchdog fallback", 0, "no progress"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				setup := watchdogSession()
				setup.interruptErr = new(error)
				setup.ackTimeout = tc.ackTimeout
				s, bridge, done := setup.start(t, time.Second)
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				if _, err := bridge.Handle(ctx, agent.RealtimeChatRequest{RequestID: "no-ack", Message: "hello"}); err != nil {
					t.Fatal(err)
				}
				select {
				case <-s.created:
				case <-time.After(time.Second):
					t.Fatal("no request")
				}
				cancel()
				select {
				case <-s.interrupted:
				case <-time.After(time.Second):
					t.Fatal("no cancel")
				}
				select {
				case err := <-done:
					if err == nil || !strings.Contains(err.Error(), tc.wantError) {
						t.Fatalf("exit=%v, want %s", err, tc.wantError)
					}
				case <-time.After(2 * time.Second):
					t.Fatal("missing acknowledgement never timed out")
				}
			})
		})
	}
}

func drainBusyEvents(t *testing.T, events <-chan agent.RealtimeChatEvent) {
	t.Helper()
	timer := time.NewTimer(time.Second)
	defer timer.Stop()
	for {
		select {
		case _, ok := <-events:
			if !ok {
				return
			}
		case <-timer.C:
			t.Fatal("chat events did not close")
		}
	}
}

func TestRealtimeBusyInterruptedBeforeStartStillTimesOut(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, bridge, done := watchdogSession().start(t, 100*time.Millisecond)
		events := busyTestRequest(t, s, bridge, done, "pre-start-interrupt")
		s.events <- realtimevoice.Event{Kind: realtimevoice.EventInterruption}
		requireBusyTimeout(t, events)
	})
}

func TestRealtimeRequestedInterruptionRemainsBusyWithoutChat(t *testing.T) {
	state := realtimeTurnState{}
	state.responseRequested()
	state.responseInterrupted()
	if !state.responseTerminalPending || state.canInjectResponse() {
		t.Fatal("pre-start interrupted request lost terminal ownership")
	}
	if !state.responseFinished("") || !state.canInjectResponse() {
		t.Fatal("terminal did not release interrupted request")
	}
}

func TestRealtimeBusyInterruptionClearsExplicitToolContinuation(t *testing.T) {
	started := make(chan struct{})
	canceled := make(chan struct{})
	oldStarter := realtimeToolCallStarter
	realtimeToolCallStarter = func(ctx context.Context, _ *realtimeDelegations, _ realtimevoice.Event, _ chan<- realtimeToolResult, _ *sync.WaitGroup) {
		close(started)
		go func() {
			<-ctx.Done()
			close(canceled)
		}()
	}
	defer func() { realtimeToolCallStarter = oldStarter }()

	s, bridge, done := startBusyTestSessionConfigured(t, time.Second, false, nil, 0, true)
	events := busyTestRequest(t, s, bridge, done, "interrupted-tool")
	s.events <- realtimevoice.Event{Kind: realtimevoice.EventResponseStarted, ResponseID: "r"}
	s.events <- realtimevoice.Event{Kind: realtimevoice.EventToolCall, ResponseID: "r", CallID: "tool", Name: "unknown_tool", Arguments: "{}"}
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("tool did not start")
	}
	// Providers may omit the response ID on interruption; that still cancels
	// every foreground tool owned by the one active response.
	s.events <- realtimevoice.Event{Kind: realtimevoice.EventInterruption}
	select {
	case <-canceled:
	case <-time.After(time.Second):
		t.Fatal("interruption did not cancel the foreground tool")
	}
	s.events <- realtimevoice.Event{Kind: realtimevoice.EventResponseDone, ResponseID: "r", Status: "completed"}
	requireBusyEvent(t, events, agent.RealtimeChatEventDone)
}

func TestRealtimeBusyBargeInPreservesSessionTools(t *testing.T) {
	sink := &lockedSemanticSink{}
	busyTestSemanticSink = sink
	oldStarter := realtimeToolCallStarter
	t.Cleanup(func() {
		realtimeToolCallStarter = oldStarter
		busyTestSemanticSink = nil
	})
	var finish func()
	started := make(chan context.Context, 2)
	realtimeToolCallStarter = func(ctx context.Context, _ *realtimeDelegations, call realtimevoice.Event, results chan<- realtimeToolResult, _ *sync.WaitGroup) {
		if call.CallID == "sleep" {
			finish = func() { results <- realtimeToolResult{call: call, output: "done"} }
		}
		started <- ctx
	}
	s, _, _ := startBusyTestSessionWithCapabilities(t, 5*time.Second, false, nil, 0, realtimevoice.Capabilities{
		EmitsSpeechEvents: true, ToolsSurviveInterruption: true,
	})
	s.events <- realtimevoice.Event{Kind: realtimevoice.EventResponseStarted, ResponseID: "old"}
	s.events <- realtimevoice.Event{Kind: realtimevoice.EventToolCall, ResponseID: "old", CallID: "sleep", Name: "shell", Arguments: `{"command":"sleep 5"}`}
	s.events <- realtimevoice.Event{Kind: realtimevoice.EventSpeechStarted}
	s.events <- realtimevoice.Event{Kind: realtimevoice.EventSpeechStopped}
	s.events <- realtimevoice.Event{Kind: realtimevoice.EventInterruption, ResponseID: "old"}
	s.events <- realtimevoice.Event{Kind: realtimevoice.EventResponseCancelled, ResponseID: "old", Status: "cancelled"}
	s.events <- realtimevoice.Event{Kind: realtimevoice.EventResponseStarted, ResponseID: "new"}
	s.events <- realtimevoice.Event{Kind: realtimevoice.EventToolCall, ResponseID: "new", CallID: "other", Name: "shell", Arguments: "{}"}
	waitForTool := func() context.Context {
		select {
		case ctx := <-started:
			return ctx
		case <-time.After(2 * time.Second):
			t.Fatal("tool did not start")
			return nil
		}
	}
	old, other := waitForTool(), waitForTool()
	if old.Err() != nil {
		t.Fatal("barge-in cancelled the running shell")
	}
	finish()
	select {
	case <-s.toolResults:
	case <-time.After(time.Second):
		t.Fatal("missing late tool output")
	}
	s.events <- realtimevoice.Event{Kind: realtimevoice.EventToolCallCancelled, ResponseID: "new", CallID: "other"}
	select {
	case <-other.Done():
	case <-time.After(time.Second):
		t.Fatal("explicit tool cancellation was ignored")
	}
	select {
	case <-s.created:
		t.Fatal("late tool result started a new reply")
	default:
	}
	for _, event := range sink.snapshot() {
		if event.Kind == streamcontract.EventToolCompleted && event.ResponseID == "old" && event.CallID == "sleep" {
			return
		}
	}
	t.Fatal("missing UI completion for the original shell call")
}

func TestRealtimeBusyToolCancellationPreservesParallelCall(t *testing.T) {
	type heldTool struct {
		ctx     context.Context
		call    realtimevoice.Event
		results chan<- realtimeToolResult
	}
	started := make(chan heldTool, 2)
	oldStarter := realtimeToolCallStarter
	realtimeToolCallStarter = func(ctx context.Context, _ *realtimeDelegations, call realtimevoice.Event, results chan<- realtimeToolResult, _ *sync.WaitGroup) {
		started <- heldTool{ctx, call, results}
	}
	defer func() { realtimeToolCallStarter = oldStarter }()
	s, bridge, done := startBusyTestSession(t, time.Second)
	events := busyTestRequest(t, s, bridge, done, "partial-tool-cancel")
	s.events <- realtimevoice.Event{Kind: realtimevoice.EventResponseStarted}
	for _, id := range []string{"a", "b"} {
		s.events <- realtimevoice.Event{Kind: realtimevoice.EventToolCall, CallID: id, Name: "unknown_tool", Arguments: "{}"}
	}
	tools := make(map[string]heldTool)
	for range 2 {
		select {
		case tool := <-started:
			tools[tool.call.CallID] = tool
		case <-time.After(time.Second):
			t.Fatal("parallel tools did not start")
		}
	}
	s.events <- realtimevoice.Event{Kind: realtimevoice.EventToolCallCancelled, CallID: "a"}
	select {
	case <-tools["a"].ctx.Done():
	case <-time.After(time.Second):
		t.Fatal("selected tool was not canceled")
	}
	if err := tools["b"].ctx.Err(); err != nil {
		t.Fatalf("unselected tool was canceled: %v", err)
	}
	// Queue a racing result from the canceled tool before the valid result.
	for _, id := range []string{"a", "b"} {
		tool := tools[id]
		tool.results <- realtimeToolResult{call: tool.call, output: "{}"}
	}
	select {
	case <-s.toolResults:
	case <-time.After(time.Second):
		t.Fatal("remaining tool result was not sent")
	}
	s.events <- realtimevoice.Event{Kind: realtimevoice.EventTranscriptDelta, Role: "assistant", TextSource: "text", Text: "finished"}
	requireBusyEvent(t, events, agent.RealtimeChatEventDelta)
	s.events <- realtimevoice.Event{Kind: realtimevoice.EventResponseDone, Status: "completed"}
	requireBusyEvent(t, events, agent.RealtimeChatEventDone)
	select {
	case <-s.toolResults:
		t.Fatal("canceled tool result was sent")
	default:
	}
}

func TestRealtimeBusyToolCancellationAfterResponseDone(t *testing.T) {
	started := make(chan context.Context, 1)
	oldStarter := realtimeToolCallStarter
	realtimeToolCallStarter = func(ctx context.Context, _ *realtimeDelegations, _ realtimevoice.Event, _ chan<- realtimeToolResult, _ *sync.WaitGroup) {
		started <- ctx
	}
	defer func() { realtimeToolCallStarter = oldStarter }()

	s, bridge, done := startBusyTestSessionConfigured(t, time.Second, false, nil, 0, true)
	events := busyTestRequest(t, s, bridge, done, "terminal-before-tool-cancel")
	s.events <- realtimevoice.Event{Kind: realtimevoice.EventResponseStarted, ResponseID: "r1"}
	s.events <- realtimevoice.Event{Kind: realtimevoice.EventToolCall, ResponseID: "r1", CallID: "tool", Name: "unknown_tool", Arguments: "{}"}
	var toolCtx context.Context
	select {
	case toolCtx = <-started:
	case <-time.After(time.Second):
		t.Fatal("tool did not start")
	}
	s.events <- realtimevoice.Event{Kind: realtimevoice.EventResponseDone, ResponseID: "r1", Status: "completed"}
	s.events <- realtimevoice.Event{Kind: realtimevoice.EventToolCallCancelled, ResponseID: "r1", CallID: "tool"}
	select {
	case <-toolCtx.Done():
	case <-time.After(time.Second):
		t.Fatal("tool was not canceled after its response ended")
	}
	select {
	case <-s.created:
	case <-time.After(time.Second):
		t.Fatal("tool cancellation did not continue the completed response")
	}
	s.events <- realtimevoice.Event{Kind: realtimevoice.EventResponseStarted, ResponseID: "r2"}
	s.events <- realtimevoice.Event{Kind: realtimevoice.EventResponseDone, ResponseID: "r2", Status: "completed"}
	requireBusyEvent(t, events, agent.RealtimeChatEventDone)
}

func TestRealtimeBusyLateToolCancellationDoesNotCancelReusedCallID(t *testing.T) {
	type startedTool struct {
		responseID string
		ctx        context.Context
	}
	started := make(chan startedTool, 2)
	oldStarter := realtimeToolCallStarter
	realtimeToolCallStarter = func(ctx context.Context, _ *realtimeDelegations, call realtimevoice.Event, _ chan<- realtimeToolResult, _ *sync.WaitGroup) {
		started <- startedTool{responseID: call.ResponseID, ctx: ctx}
	}
	defer func() { realtimeToolCallStarter = oldStarter }()

	s, bridge, done := startBusyTestSession(t, time.Second)
	first := busyTestRequest(t, s, bridge, done, "first-reused-call")
	s.events <- realtimevoice.Event{Kind: realtimevoice.EventResponseStarted, ResponseID: "r1"}
	s.events <- realtimevoice.Event{Kind: realtimevoice.EventToolCall, ResponseID: "r1", CallID: "tool", Name: "unknown_tool", Arguments: "{}"}
	select {
	case tool := <-started:
		if tool.responseID != "r1" {
			t.Fatalf("first tool response = %q, want r1", tool.responseID)
		}
	case <-time.After(time.Second):
		t.Fatal("first tool did not start")
	}
	s.events <- realtimevoice.Event{Kind: realtimevoice.EventResponseDone, ResponseID: "r1", Status: "completed"}
	requireBusyEvent(t, first, agent.RealtimeChatEventDone)

	second := busyTestRequest(t, s, bridge, done, "second-reused-call")
	s.events <- realtimevoice.Event{Kind: realtimevoice.EventResponseStarted, ResponseID: "r2"}
	s.events <- realtimevoice.Event{Kind: realtimevoice.EventToolCall, ResponseID: "r2", CallID: "tool", Name: "unknown_tool", Arguments: "{}"}
	var secondTool context.Context
	select {
	case tool := <-started:
		if tool.responseID != "r2" {
			t.Fatalf("second tool response = %q, want r2", tool.responseID)
		}
		secondTool = tool.ctx
	case <-time.After(time.Second):
		t.Fatal("second tool did not start")
	}
	s.events <- realtimevoice.Event{Kind: realtimevoice.EventToolCallCancelled, ResponseID: "r1", CallID: "tool"}
	s.events <- realtimevoice.Event{Kind: realtimevoice.EventTranscriptDelta, Role: "assistant", TextSource: "text", ResponseID: "r2", Text: "active"}
	requireBusyEvent(t, second, agent.RealtimeChatEventDelta)
	if err := secondTool.Err(); err != nil {
		t.Fatalf("late r1 cancellation stopped r2 tool: %v", err)
	}
	s.events <- realtimevoice.Event{Kind: realtimevoice.EventResponseDone, ResponseID: "r2", Status: "completed"}
	requireBusyEvent(t, second, agent.RealtimeChatEventDone)
}

// A Web UI chat reply is shown from the request's own stream. Its semantic
// events must carry the request ID so observers recognise the reply as that
// request's instead of rendering it a second time under the response ID.
func TestRealtimeChatResponseEventsCarryRequestID(t *testing.T) {
	sink := &lockedSemanticSink{}
	busyTestSemanticSink = sink
	t.Cleanup(func() { busyTestSemanticSink = nil })
	s, bridge, done := startBusyTestSession(t, time.Second)

	events, err := bridge.Handle(context.Background(), agent.RealtimeChatRequest{RequestID: "web-chat-1", Message: "hello"})
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-s.created:
	case err := <-done:
		t.Fatalf("session exited before the chat response: %v", err)
	case <-time.After(time.Second):
		t.Fatal("chat response was not requested")
	}
	s.events <- realtimevoice.Event{Kind: realtimevoice.EventResponseStarted, ResponseID: "resp-1"}
	s.events <- realtimevoice.Event{Kind: realtimevoice.EventTranscriptDelta, ResponseID: "resp-1", Role: "assistant", Text: "pong"}
	requireBusyEvent(t, events, agent.RealtimeChatEventDelta)
	s.events <- realtimevoice.Event{Kind: realtimevoice.EventResponseDone, ResponseID: "resp-1", Status: "completed"}
	requireBusyEvent(t, events, agent.RealtimeChatEventDone)

	var replies int
	for _, event := range sink.snapshot() {
		if event.ResponseID != "resp-1" {
			continue
		}
		replies++
		if event.TurnID != "web-chat-1" {
			t.Fatalf("%s turn_id = %q, want the chat request ID", event.Kind, event.TurnID)
		}
	}
	if replies == 0 {
		t.Fatal("no semantic events were published for the chat response")
	}
}

type lockedSemanticSink struct {
	mu     sync.Mutex
	events []streamcontract.Event
}

func (s *lockedSemanticSink) Emit(_ context.Context, event streamcontract.Event) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.events = append(s.events, event)
	return nil
}

func (s *lockedSemanticSink) snapshot() []streamcontract.Event {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]streamcontract.Event(nil), s.events...)
}

// A response the session asked for can lose a race with one the provider
// started for speech it just detected; the provider refuses the request. That
// is not a session failure: the session keeps running, asks again once the
// provider's response is over, and the chat is answered by that retried
// response, not by the provider's own.
func TestRealtimeRejectedResponseIsRetriedAfterProviderResponse(t *testing.T) {
	s, bridge, done := startBusyTestSession(t, time.Second)
	events := busyTestRequest(t, s, bridge, done, "chat-1")
	// The provider answers its own turn instead and refuses ours.
	s.events <- realtimevoice.Event{Kind: realtimevoice.EventResponseStarted, ResponseID: "provider-resp"}
	s.events <- realtimevoice.Event{Kind: realtimevoice.EventResponseRejected, Error: errors.New("Cannot create response while another response is in progress.")}
	s.events <- realtimevoice.Event{Kind: realtimevoice.EventTranscriptDelta, Role: "assistant", TextSource: "text", Text: "not for the chat", ResponseID: "provider-resp"}
	s.events <- realtimevoice.Event{Kind: realtimevoice.EventResponseDone, ResponseID: "provider-resp", Status: "completed"}
	select {
	case <-s.created:
	case err := <-done:
		t.Fatalf("session exited instead of retrying: %v", err)
	case event := <-events:
		t.Fatalf("the provider's own response reached the chat: %+v", event)
	case <-time.After(time.Second):
		t.Fatal("the refused response was not requested again")
	}
	s.events <- realtimevoice.Event{Kind: realtimevoice.EventResponseStarted, ResponseID: "retried"}
	s.events <- realtimevoice.Event{Kind: realtimevoice.EventTranscriptDelta, Role: "assistant", TextSource: "text", Text: "hello back", ResponseID: "retried"}
	requireBusyEvent(t, events, agent.RealtimeChatEventDelta)
	s.events <- realtimevoice.Event{Kind: realtimevoice.EventResponseDone, ResponseID: "retried", Status: "completed"}
	select {
	case event := <-events:
		if event.Type != agent.RealtimeChatEventDone || event.Response != "hello back" {
			t.Fatalf("chat completion = %+v", event)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("the chat did not complete with its retried response")
	}
}

func TestRealtimeRejectedChatRetriesAfterSupersededAutomaticReply(t *testing.T) {
	for _, terminalFirst := range []bool{false, true} {
		t.Run(fmt.Sprintf("terminal first=%t", terminalFirst), func(t *testing.T) {
			var interruptErr error
			s, bridge, done := startBusyTestSessionWithCapabilities(t, 5*time.Second, false, &interruptErr, time.Second,
				realtimevoice.Capabilities{EmitsSpeechEvents: true, SpeechStopExpectsResponse: true})
			events := busyTestRequest(t, s, bridge, done, "chat-1")
			// The daemon learns that speech was already in progress only after it
			// has sent response.create. The automatic reply looks superseded.
			s.events <- realtimevoice.Event{Kind: realtimevoice.EventSpeechStarted}
			s.events <- realtimevoice.Event{Kind: realtimevoice.EventSpeechStopped}
			s.events <- realtimevoice.Event{Kind: realtimevoice.EventResponseStarted, ResponseID: "automatic"}
			refusal := realtimevoice.Event{Kind: realtimevoice.EventResponseRejected, ResponseID: "automatic"}
			terminal := realtimevoice.Event{Kind: realtimevoice.EventResponseCancelled, ResponseID: "automatic"}
			if terminalFirst {
				s.events <- terminal
				s.events <- refusal
			} else {
				s.events <- refusal
				s.events <- terminal
			}
			select {
			case <-s.created:
			case err := <-done:
				t.Fatalf("session exited instead of retrying: %v", err)
			case <-time.After(2 * time.Second):
				t.Fatal("the refused chat remained blocked by the superseded reply")
			}
			s.events <- realtimevoice.Event{Kind: realtimevoice.EventResponseStarted, ResponseID: "retry"}
			s.events <- realtimevoice.Event{Kind: realtimevoice.EventResponseDone, ResponseID: "retry", Status: "completed"}
			requireBusyEvent(t, events, agent.RealtimeChatEventDone)
		})
	}
}

func TestRealtimeCancelRejectedChatWhileSupersededReplyEnds(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		setup := watchdogSession()
		setup.interruptErr = new(error)
		setup.ackTimeout = 100 * time.Millisecond
		setup.capabilities.SpeechStopExpectsResponse = true
		s, bridge, done := setup.start(t, 5*time.Second)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		events, err := bridge.Handle(ctx, agent.RealtimeChatRequest{RequestID: "cancel-me", Message: "hello"})
		if err != nil {
			t.Fatal(err)
		}
		select {
		case <-s.created:
		case <-time.After(time.Second):
			t.Fatal("chat response not requested")
		}
		s.events <- realtimevoice.Event{Kind: realtimevoice.EventSpeechStarted}
		s.events <- realtimevoice.Event{Kind: realtimevoice.EventSpeechStopped}
		s.events <- realtimevoice.Event{Kind: realtimevoice.EventResponseStarted, ResponseID: "automatic"}
		s.events <- realtimevoice.Event{Kind: realtimevoice.EventResponseRejected, ResponseID: "automatic"}
		synctest.Wait()
		// Speech start interrupts the pending chat and the superseded start
		// triggers a second cancel. Both happened before cancellation of the chat.
		if got := len(s.interrupted); got != 2 {
			t.Fatalf("provider interrupts before cancellation = %d, want 2", got)
		}
		cancel()
		select {
		case event, ok := <-events:
			if ok {
				t.Fatalf("canceled chat received an event: %+v", event)
			}
		case <-time.After(time.Second):
			t.Fatal("canceled chat was not closed")
		}
		s.events <- realtimevoice.Event{Kind: realtimevoice.EventResponseCancelled, ResponseID: "automatic"}
		synctest.Wait()
		if len(s.interrupted) != 2 {
			t.Fatal("canceling a refused chat sent another provider interrupt")
		}
		next := busyTestRequest(t, s, bridge, done, "next-chat")
		s.events <- realtimevoice.Event{Kind: realtimevoice.EventResponseDone, Status: "completed"}
		requireBusyEvent(t, next, agent.RealtimeChatEventDone)
	})
}

// Cancelling the chat whose request was refused drops the retry: nothing is
// requested on its behalf after the user stopped it.
func TestRealtimeRejectedResponseRetryEndsWithItsChat(t *testing.T) {
	var interruptErr error
	s, bridge, done := startBusyTestSessionConfigured(t, time.Second, false, &interruptErr, time.Second, false)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if _, err := bridge.Handle(ctx, agent.RealtimeChatRequest{RequestID: "chat-1", Message: "hello"}); err != nil {
		t.Fatal(err)
	}
	select {
	case <-s.created:
	case <-time.After(time.Second):
		t.Fatal("response was not requested")
	}
	s.events <- realtimevoice.Event{Kind: realtimevoice.EventResponseStarted, ResponseID: "provider-resp"}
	s.events <- realtimevoice.Event{Kind: realtimevoice.EventResponseRejected, Error: errors.New("Cannot create response while another response is in progress.")}
	cancel()
	select {
	case <-s.interrupted:
	case <-time.After(time.Second):
		t.Fatal("the chat was not cancelled")
	}
	s.events <- realtimevoice.Event{Kind: realtimevoice.EventResponseDone, ResponseID: "provider-resp", Status: "cancelled"}
	select {
	case <-s.created:
		t.Fatal("a cancelled chat's refused response was requested again")
	case err := <-done:
		t.Fatalf("session exited: %v", err)
	case <-time.After(200 * time.Millisecond):
	}
}

// A tool continuation the session asks for after a chat was served belongs to
// no chat. If the provider refuses it, the session still asks again; the
// finished chat is not mistaken for a cancelled one that is owed nothing.
func TestRealtimeRejectedContinuationAfterServedChatIsRetried(t *testing.T) {
	s, bridge, done := startBusyTestSessionConfigured(t, time.Second, false, nil, 0, true)
	events := busyTestRequest(t, s, bridge, done, "served")
	s.events <- realtimevoice.Event{Kind: realtimevoice.EventResponseDone, Status: "completed"}
	requireBusyEvent(t, events, agent.RealtimeChatEventDone)

	// A voice turn calls a tool; its result asks for a continuation.
	s.events <- realtimevoice.Event{Kind: realtimevoice.EventResponseStarted, ResponseID: "voice"}
	s.events <- realtimevoice.Event{Kind: realtimevoice.EventToolCall, ResponseID: "voice", CallID: "tool", Name: "unknown_tool", Arguments: "{}"}
	select {
	case <-s.toolResults:
	case <-time.After(time.Second):
		t.Fatal("tool result not sent")
	}
	s.events <- realtimevoice.Event{Kind: realtimevoice.EventResponseDone, ResponseID: "voice", Status: "completed"}
	select {
	case <-s.created:
	case err := <-done:
		t.Fatalf("session exited: %v", err)
	case <-time.After(time.Second):
		t.Fatal("tool continuation not requested")
	}
	// The provider started its own response first and refuses ours.
	s.events <- realtimevoice.Event{Kind: realtimevoice.EventResponseStarted, ResponseID: "provider-resp"}
	s.events <- realtimevoice.Event{Kind: realtimevoice.EventResponseRejected, Error: errors.New("Cannot create response while another response is in progress.")}
	s.events <- realtimevoice.Event{Kind: realtimevoice.EventResponseDone, ResponseID: "provider-resp", Status: "completed"}
	select {
	case <-s.created:
	case err := <-done:
		t.Fatalf("session exited instead of retrying: %v", err)
	case <-time.After(time.Second):
		t.Fatal("the refused continuation was not requested again")
	}
}

// A response the session requested and the user then spoke over is cancelled
// at the provider, and a user turn the provider left unanswered gets an
// explicit response instead of ending the session.
func TestRealtimeSupersededRequestedResponseIsCancelled(t *testing.T) {
	var noErr error
	s, bridge, done := startBusyTestSessionConfigured(t, 60*time.Second, false, &noErr, time.Second, false)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if _, err := bridge.Handle(ctx, agent.RealtimeChatRequest{RequestID: "typed", Message: "hello"}); err != nil {
		t.Fatal(err)
	}
	select {
	case <-s.created:
	case err := <-done:
		t.Fatalf("session ended: %v", err)
	case <-time.After(2 * time.Second):
		t.Fatal("response not requested")
	}
	s.events <- realtimevoice.Event{Kind: realtimevoice.EventSpeechStarted, ItemID: "speech"}
	s.events <- realtimevoice.Event{Kind: realtimevoice.EventResponseStarted, ResponseID: "superseded"}
	select {
	case <-s.interrupted:
	case err := <-done:
		t.Fatalf("session ended: %v", err)
	case <-time.After(2 * time.Second):
		t.Fatal("superseded response was left running at the provider")
	}
	s.events <- realtimevoice.Event{Kind: realtimevoice.EventSpeechStopped, ItemID: "speech"}
	s.events <- realtimevoice.Event{Kind: realtimevoice.EventTurnResponseMissed}
	select {
	case <-s.created:
	case err := <-done:
		t.Fatalf("unanswered turn ended the session: %v", err)
	case <-time.After(2 * time.Second):
		t.Fatal("unanswered user turn did not get a response")
	}
}

// Providers send a reply's final transcript while its audio still plays.
// Clients reload history on it, so it is published only once the response
// ends and the reply is saved, followed by the terminal event.
func TestRealtimeReplyFinalWaitsForTheSavedReply(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		sink := &lockedSemanticSink{}
		busyTestSemanticSink = sink
		t.Cleanup(func() { busyTestSemanticSink = nil })
		s, _, _ := watchdogSession().start(t, time.Second)

		s.events <- realtimevoice.Event{Kind: realtimevoice.EventSpeechStarted, ItemID: "speech"}
		s.events <- realtimevoice.Event{Kind: realtimevoice.EventSpeechStopped, ItemID: "speech"}
		s.events <- realtimevoice.Event{Kind: realtimevoice.EventResponseStarted, ResponseID: "reply"}
		s.events <- realtimevoice.Event{Kind: realtimevoice.EventTranscriptDelta, ResponseID: "reply", Role: "assistant", Text: "it is sunny"}
		s.events <- realtimevoice.Event{Kind: realtimevoice.EventTranscriptFinal, ResponseID: "reply", Role: "assistant", Text: "it is sunny"}
		synctest.Wait()
		for _, event := range sink.snapshot() {
			if event.Kind == streamcontract.EventTextFinal && event.ResponseID == "reply" {
				t.Fatal("final transcript published while the reply was still playing")
			}
		}

		s.events <- realtimevoice.Event{Kind: realtimevoice.EventResponseDone, ResponseID: "reply", Status: "completed"}
		synctest.Wait()
		finalAt, terminalAt := -1, -1
		for i, event := range sink.snapshot() {
			if event.ResponseID != "reply" {
				continue
			}
			switch event.Kind {
			case streamcontract.EventTextFinal:
				finalAt = i
			case streamcontract.EventResponseTerminal:
				terminalAt = i
			}
		}
		if finalAt < 0 || terminalAt < 0 || finalAt > terminalAt {
			t.Fatalf("final=%d terminal=%d, want final transcript before terminal event", finalAt, terminalAt)
		}
	})
}

func TestRealtimeLateTranscriptStaysWithCompletedReply(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		busyTestSemanticSink = &lockedSemanticSink{}
		t.Cleanup(func() { busyTestSemanticSink = nil })
		s, _, _ := watchdogSession().start(t, time.Minute)
		check := func(want ...string) {
			t.Helper()
			synctest.Wait()
			history, err := contextmanager.ReadCurrentSessionMessages(agentpath.UserContextManagerSessionFolder(busyTestConfigDir))
			if err != nil {
				t.Fatal(err)
			}
			var got []string
			for _, message := range history {
				if message.Role == messages.MessageRoleAssistant {
					got = append(got, message.Content)
				}
			}
			if !slices.Equal(got, want) {
				t.Fatalf("saved replies = %q, want %q", got, want)
			}
		}
		late := func(text string) {
			s.events <- realtimevoice.Event{Kind: realtimevoice.EventTranscriptDelta, Role: "assistant", Text: text, LateTranscript: true}
		}
		// Even the first text can arrive after completion. It must become
		// durable while the provider stays open and idle.
		s.events <- realtimevoice.Event{Kind: realtimevoice.EventResponseStarted}
		s.events <- realtimevoice.Event{Kind: realtimevoice.EventResponseDone, Status: "completed"}
		late("first")
		synctest.Wait()
		time.Sleep(time.Second)
		check("first")

		late(" answer")
		s.events <- realtimevoice.Event{Kind: realtimevoice.EventResponseStarted}
		s.events <- realtimevoice.Event{Kind: realtimevoice.EventTranscriptDelta, Role: "assistant", Text: "second"}
		s.events <- realtimevoice.Event{Kind: realtimevoice.EventResponseCancelled, Status: "cancelled"}
		late("discarded")
		synctest.Wait()
		time.Sleep(time.Second)
		check("first answer", "second（已中断）")
	})
}

func TestRealtimeDisplayOnlyASRDoesNotCancelResponse(t *testing.T) {
	var interruptErr error
	s, _, done := startBusyTestSessionWithCapabilities(t, time.Minute, false, &interruptErr, time.Second, realtimevoice.Capabilities{
		InputTranscriptDisplayOnly: true,
	})
	s.events <- realtimevoice.Event{Kind: realtimevoice.EventResponseStarted, ResponseID: "r"}
	// Neither an empty transcription nor a late farewell caption may stop
	// playback or suppress tools for the server's active response.
	for _, text := range []string{"", "goodbye"} {
		s.events <- realtimevoice.Event{Kind: realtimevoice.EventTranscriptFinal, Role: "user", Text: text}
	}
	s.events <- realtimevoice.Event{Kind: realtimevoice.EventToolCall, ResponseID: "r", CallID: "clock", Name: "delegate", Arguments: `{"objective":"check the time"}`}
	select {
	case <-s.interrupted:
		t.Fatal("ASR interrupted the response")
	case err := <-done:
		t.Fatalf("ASR ended the session: %v", err)
	case <-s.toolResults:
	case <-time.After(2 * time.Second):
		t.Fatal("response did not continue after the captions")
	}
}

// Replies are saved even when they do not end normally: what was said before
// a tool call, and a reply the user cut off, which is marked as interrupted.
func TestRealtimeSavesToolAndInterruptedReplies(t *testing.T) {
	s, _, _ := startBusyTestSession(t, 60*time.Second)
	s.events <- realtimevoice.Event{Kind: realtimevoice.EventSpeechStarted, ItemID: "speech-1"}
	s.events <- realtimevoice.Event{Kind: realtimevoice.EventSpeechStopped, ItemID: "speech-1"}
	s.events <- realtimevoice.Event{Kind: realtimevoice.EventResponseStarted, ResponseID: "tool-reply"}
	s.events <- realtimevoice.Event{Kind: realtimevoice.EventTranscriptDelta, ResponseID: "tool-reply", Role: "assistant", Text: "let me check"}
	s.events <- realtimevoice.Event{Kind: realtimevoice.EventToolCall, ResponseID: "tool-reply", CallID: "call-1", Name: "delegate", Arguments: `{"objective":"check the time"}`}
	s.events <- realtimevoice.Event{Kind: realtimevoice.EventResponseDone, ResponseID: "tool-reply", Status: "completed"}
	select {
	case <-s.toolResults:
	case <-time.After(2 * time.Second):
		t.Fatal("tool result was not sent")
	}

	s.events <- realtimevoice.Event{Kind: realtimevoice.EventResponseStarted, ResponseID: "long-reply"}
	s.events <- realtimevoice.Event{Kind: realtimevoice.EventTranscriptDelta, ResponseID: "long-reply", Role: "assistant", Text: "here is a long answer"}
	s.events <- realtimevoice.Event{Kind: realtimevoice.EventSpeechStarted, ItemID: "speech-2"}
	s.events <- realtimevoice.Event{Kind: realtimevoice.EventResponseCancelled, ResponseID: "long-reply", Status: "cancelled"}

	deadline := time.Now().Add(2 * time.Second)
	for {
		var saved []string
		if manager, err := contextmanager.LoadContextManagerFromCurrentSession(agentpath.UserContextManagerSessionFolder(busyTestConfigDir)); err == nil {
			for _, message := range manager.MessageListDump().Messages {
				if message.Role == messages.MessageRoleAssistant {
					saved = append(saved, message.Content)
				}
			}
		}
		if len(saved) == 2 {
			if saved[0] != "let me check" || saved[1] != "here is a long answer（已中断）" {
				t.Fatalf("saved replies = %q", saved)
			}
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("saved replies = %q, want the tool reply and the interrupted one", saved)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// A task result counts as told only once it has played out. When the user
// speaks over it, the reply answers them only, and their words decide whether
// the rest is told afterwards as an update of its own or dropped. Providers
// with server-side turn detection cancel the response before they report the
// speech, which must count as the same interruption.
func TestRealtimeInterruptedTaskResultIsFinishedUnlessUnwanted(t *testing.T) {
	for _, order := range []struct {
		name string
		// cut ends response r1, which tells the result, before the speech.
		cut realtimevoice.Event
	}{
		{name: "speech while playing", cut: realtimevoice.Event{Kind: realtimevoice.EventResponseDone, ResponseID: "r1", Status: "completed"}},
		{name: "provider cancels first", cut: realtimevoice.Event{Kind: realtimevoice.EventResponseCancelled, ResponseID: "r1", Status: "cancelled"}},
	} {
		for _, unwanted := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/unwanted=%v", order.name, unwanted), func(t *testing.T) {
				var judged atomic.Value
				previous := decideRealtimeInterruptedResult
				decideRealtimeInterruptedResult = func(_ context.Context, _ *agent.Runtime, words, report string) agent.InterruptedReportVerdict {
					judged.Store(words + "|" + report)
					if unwanted {
						return agent.InterruptedReportUnwanted
					}
					return agent.InterruptedReportWanted
				}
				defer func() { decideRealtimeInterruptedResult = previous }()
				manager := agenttask.NewManager(staticTaskRunner{result: "the report is ready"})
				defer manager.Close()
				busyTestTasks = manager
				defer func() { busyTestTasks = nil }()
				s, _, done := startBusyTestSession(t, 60*time.Second)
				if _, err := manager.Create("prepare the report"); err != nil {
					t.Fatal(err)
				}
				select {
				case <-s.created:
				case err := <-done:
					t.Fatalf("session ended: %v", err)
				case <-time.After(3 * time.Second):
					t.Fatal("task result was not delivered")
				}
				settled := func() bool {
					pending, _ := manager.TerminalState()
					return len(pending) == 0 && len(manager.Outstanding()) == 0
				}

				// The provider finishing a response is not the user hearing it.
				busyTestStillPlaying.Store(true)
				defer busyTestStillPlaying.Store(false)
				s.events <- realtimevoice.Event{Kind: realtimevoice.EventResponseStarted, ResponseID: "r1"}
				s.events <- realtimevoice.Event{Kind: realtimevoice.EventAudio, ResponseID: "r1", ItemID: "r1-item", PCM: make([]byte, 6400)}
				s.events <- order.cut
				time.Sleep(200 * time.Millisecond)
				if order.cut.Kind == realtimevoice.EventResponseDone && settled() {
					t.Fatal("result counted as heard while it was still playing")
				}
				s.events <- realtimevoice.Event{Kind: realtimevoice.EventSpeechStarted, ItemID: "speech-1"}
				deadline := time.Now().Add(3 * time.Second)
				for !strings.Contains(s.lastText(), "Private note for the assistant") {
					if time.Now().After(deadline) {
						t.Fatalf("no note about the interruption was added: %q", s.lastText())
					}
					time.Sleep(20 * time.Millisecond)
				}
				// Playback ends only once the speech has been handled, so the
				// drain cannot count the result as heard first.
				busyTestStillPlaying.Store(false)
				if s.countTexts("Private note for the assistant") != 1 {
					t.Fatalf("one interruption noted more than once")
				}
				s.events <- realtimevoice.Event{Kind: realtimevoice.EventSpeechStopped, ItemID: "speech-1"}
				s.events <- realtimevoice.Event{Kind: realtimevoice.EventTranscriptFinal, Role: "user", ItemID: "speech-1", Text: "what time is it"}
				s.events <- realtimevoice.Event{Kind: realtimevoice.EventResponseStarted, ResponseID: "reply"}
				s.events <- realtimevoice.Event{Kind: realtimevoice.EventResponseDone, ResponseID: "reply", Status: "completed"}

				if unwanted {
					for !settled() {
						if time.Now().After(deadline) {
							t.Fatalf("unwanted result left outstanding: %+v", manager.Outstanding())
						}
						time.Sleep(20 * time.Millisecond)
					}
					select {
					case <-s.created:
						t.Fatal("a result the user did not want was told again")
					case <-time.After(900 * time.Millisecond):
					}
				} else {
					select {
					case <-s.created:
					case <-time.After(3 * time.Second):
						t.Fatal("the rest of the interrupted result was not told")
					}
					if !strings.Contains(s.lastText(), "not_heard=true") || !strings.Contains(s.lastText(), "the report is ready") {
						t.Fatalf("finishing update does not ask for the missed part: %q", s.lastText())
					}
				}
				if got, _ := judged.Load().(string); !strings.HasPrefix(got, "what time is it|") || !strings.Contains(got, "the report is ready") {
					t.Fatalf("decision asked with %q", got)
				}
			})
		}
	}
}

// Speech before a result has played any audio cuts off nothing the user
// heard: the result is told once they are answered, without a note or a
// decision on their words.
func TestRealtimeSpeechBeforeTaskResultPlaysRetellsIt(t *testing.T) {
	previous := decideRealtimeInterruptedResult
	decideRealtimeInterruptedResult = func(context.Context, *agent.Runtime, string, string) agent.InterruptedReportVerdict {
		t.Error("asked whether the user wants a result they never heard")
		return agent.InterruptedReportUnwanted
	}
	defer func() { decideRealtimeInterruptedResult = previous }()
	manager := agenttask.NewManager(staticTaskRunner{result: "the report is ready"})
	defer manager.Close()
	busyTestTasks = manager
	defer func() { busyTestTasks = nil }()
	s, _, done := startBusyTestSession(t, 60*time.Second)
	if _, err := manager.Create("prepare the report"); err != nil {
		t.Fatal(err)
	}
	select {
	case <-s.created:
	case err := <-done:
		t.Fatalf("session ended: %v", err)
	case <-time.After(3 * time.Second):
		t.Fatal("task result was not delivered")
	}
	s.events <- realtimevoice.Event{Kind: realtimevoice.EventSpeechStarted, ItemID: "speech-1"}
	s.events <- realtimevoice.Event{Kind: realtimevoice.EventSpeechStopped, ItemID: "speech-1"}
	s.events <- realtimevoice.Event{Kind: realtimevoice.EventTranscriptFinal, Role: "user", ItemID: "speech-1", Text: "what time is it"}
	s.events <- realtimevoice.Event{Kind: realtimevoice.EventResponseStarted, ResponseID: "reply"}
	s.events <- realtimevoice.Event{Kind: realtimevoice.EventResponseDone, ResponseID: "reply", Status: "completed"}
	select {
	case <-s.created:
	case <-time.After(3 * time.Second):
		t.Fatal("the result was not told after the user was answered")
	}
	if s.countTexts("Private note for the assistant") != 0 {
		t.Fatal("a result that never played was noted as interrupted")
	}
	// Nothing was heard, so it is told in full, not as a brief retelling.
	if !strings.Contains(s.lastText(), "the report is ready") || strings.Contains(s.lastText(), "not_heard=true") {
		t.Fatalf("result not told again as new: %q", s.lastText())
	}
}

// Each interruption steps a result down, from telling to asking to dropping,
// and unclear words step it down once more: it never comes back for the whole
// session.
func TestRealtimeRepeatedInterruptionStepsResultDown(t *testing.T) {
	const asks, retells = "only ask briefly whether they want to hear it", "tell it again briefly"
	unsure, wanted := agent.InterruptedReportUnsure, agent.InterruptedReportWanted
	for _, tc := range []struct {
		name string
		// verdicts answers the interruptions in turn.
		verdicts []agent.InterruptedReportVerdict
		// tellings is what each telling after the first asks the model to do.
		tellings []string
	}{
		{name: "unsure", verdicts: []agent.InterruptedReportVerdict{unsure, unsure}, tellings: []string{asks}},
		{name: "wanted", verdicts: []agent.InterruptedReportVerdict{wanted, wanted, wanted}, tellings: []string{retells, asks}},
		{name: "unsure then wanted", verdicts: []agent.InterruptedReportVerdict{unsure, wanted}, tellings: []string{asks}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var asked atomic.Int32
			previous := decideRealtimeInterruptedResult
			decideRealtimeInterruptedResult = func(context.Context, *agent.Runtime, string, string) agent.InterruptedReportVerdict {
				return tc.verdicts[asked.Add(1)-1]
			}
			defer func() { decideRealtimeInterruptedResult = previous }()
			manager := agenttask.NewManager(staticTaskRunner{result: "the report is ready"})
			defer manager.Close()
			busyTestTasks = manager
			defer func() { busyTestTasks = nil }()
			s, _, done := startBusyTestSession(t, 60*time.Second)
			if _, err := manager.Create("prepare the report"); err != nil {
				t.Fatal(err)
			}
			busyTestStillPlaying.Store(true)
			defer busyTestStillPlaying.Store(false)
			for round := 0; round <= len(tc.tellings); round++ {
				select {
				case <-s.created:
				case err := <-done:
					t.Fatalf("session ended: %v", err)
				case <-time.After(3 * time.Second):
					t.Fatalf("round %d: task result was not told", round)
				}
				last := s.lastText()
				if round == 0 && strings.Contains(last, "not_heard=true") {
					t.Fatalf("first telling marked as not heard: %q", last)
				}
				if round > 0 && !strings.Contains(last, tc.tellings[round-1]) {
					t.Fatalf("round %d: want %q in %q", round, tc.tellings[round-1], last)
				}
				r := fmt.Sprintf("r%d", round)
				speech := fmt.Sprintf("speech-%d", round)
				s.events <- realtimevoice.Event{Kind: realtimevoice.EventResponseStarted, ResponseID: r}
				s.events <- realtimevoice.Event{Kind: realtimevoice.EventAudio, ResponseID: r, ItemID: r + "-item", PCM: make([]byte, 6400)}
				s.events <- realtimevoice.Event{Kind: realtimevoice.EventResponseDone, ResponseID: r, Status: "completed"}
				s.events <- realtimevoice.Event{Kind: realtimevoice.EventSpeechStarted, ItemID: speech}
				s.events <- realtimevoice.Event{Kind: realtimevoice.EventSpeechStopped, ItemID: speech}
				s.events <- realtimevoice.Event{Kind: realtimevoice.EventTranscriptFinal, Role: "user", ItemID: speech, Text: "ok"}
				s.events <- realtimevoice.Event{Kind: realtimevoice.EventResponseStarted, ResponseID: "reply-" + r}
				s.events <- realtimevoice.Event{Kind: realtimevoice.EventResponseDone, ResponseID: "reply-" + r, Status: "completed"}
			}
			deadline := time.Now().Add(3 * time.Second)
			for {
				pending, _ := manager.TerminalState()
				if len(pending) == 0 && len(manager.Outstanding()) == 0 {
					break
				}
				if time.Now().After(deadline) {
					t.Fatalf("result left outstanding after the last interruption")
				}
				time.Sleep(20 * time.Millisecond)
			}
			select {
			case <-s.created:
				t.Fatal("result told again after it stepped down to dropping")
			case <-time.After(900 * time.Millisecond):
			}
		})
	}
}

// Speech the provider rejects as turn_invalid while a result is still being
// generated is not an interruption: the response plays on. Speech of it was
// dropped for that speech, though, whether it was sent before or arrived
// during it, so the result is told again, without a note or a decision on
// words the user never said.
func TestRealtimeInvalidTurnOverTaskResultIsNotAnInterruption(t *testing.T) {
	for _, dropped := range []string{"sent before the speech", "arriving during the speech"} {
		t.Run(dropped, func(t *testing.T) {
			previous := decideRealtimeInterruptedResult
			decideRealtimeInterruptedResult = func(context.Context, *agent.Runtime, string, string) agent.InterruptedReportVerdict {
				t.Error("judged words over a result the user was not speaking over")
				return agent.InterruptedReportUnsure
			}
			defer func() { decideRealtimeInterruptedResult = previous }()
			manager := agenttask.NewManager(staticTaskRunner{result: "the report is ready"})
			defer manager.Close()
			busyTestTasks = manager
			defer func() { busyTestTasks = nil }()
			var noErr error
			s, _, done := startBusyTestSessionConfigured(t, 60*time.Second, false, &noErr, 0, false)
			if _, err := manager.Create("prepare the report"); err != nil {
				t.Fatal(err)
			}
			select {
			case <-s.created:
			case err := <-done:
				t.Fatalf("session ended: %v", err)
			case <-time.After(3 * time.Second):
				t.Fatal("task result was not delivered")
			}
			audio := realtimevoice.Event{Kind: realtimevoice.EventAudio, ResponseID: "r1", ItemID: "r1-item", PCM: make([]byte, 6400)}
			s.events <- realtimevoice.Event{Kind: realtimevoice.EventResponseStarted, ResponseID: "r1"}
			if dropped == "sent before the speech" {
				s.events <- audio
			}
			s.events <- realtimevoice.Event{Kind: realtimevoice.EventSpeechStarted, ItemID: "speech-1"}
			if dropped == "arriving during the speech" {
				s.events <- audio
			}
			s.events <- realtimevoice.Event{Kind: realtimevoice.EventSpeechStopped, ItemID: "speech-1", Status: "turn_invalid"}
			s.events <- audio
			s.events <- realtimevoice.Event{Kind: realtimevoice.EventResponseDone, ResponseID: "r1", Status: "completed"}
			select {
			case <-s.created:
			case <-time.After(3 * time.Second):
				t.Fatal("result whose speech was dropped was not told again")
			}
			if last := s.lastText(); !strings.Contains(last, "tell it again briefly") || !strings.Contains(last, "the report is ready") {
				t.Fatalf("result not told again: %q", last)
			}
			if s.countTexts("Private note for the assistant") != 0 {
				t.Fatal("an invalid turn was noted as speech over the result")
			}
		})
	}
}

// Gemini reports a barge-in as an interruption and sends the user's words
// before the cancelled response ends. The words are judged, not lost to a wait
// that only starts at the terminal event.
func TestRealtimeWordsBeforeCancelledTaskResultAreJudged(t *testing.T) {
	var judged atomic.Value
	previous := decideRealtimeInterruptedResult
	decideRealtimeInterruptedResult = func(_ context.Context, _ *agent.Runtime, words, _ string) agent.InterruptedReportVerdict {
		judged.Store(words)
		return agent.InterruptedReportWanted
	}
	defer func() { decideRealtimeInterruptedResult = previous }()
	manager := agenttask.NewManager(staticTaskRunner{result: "the report is ready"})
	defer manager.Close()
	busyTestTasks = manager
	defer func() { busyTestTasks = nil }()
	s, _, done := startBusyTestSession(t, 60*time.Second)
	if _, err := manager.Create("prepare the report"); err != nil {
		t.Fatal(err)
	}
	select {
	case <-s.created:
	case err := <-done:
		t.Fatalf("session ended: %v", err)
	case <-time.After(3 * time.Second):
		t.Fatal("task result was not delivered")
	}
	s.events <- realtimevoice.Event{Kind: realtimevoice.EventResponseStarted, ResponseID: "r1"}
	s.events <- realtimevoice.Event{Kind: realtimevoice.EventAudio, ResponseID: "r1", ItemID: "r1-item", PCM: make([]byte, 6400)}
	s.events <- realtimevoice.Event{Kind: realtimevoice.EventInterruption, At: "assistant"}
	s.events <- realtimevoice.Event{Kind: realtimevoice.EventTranscriptFinal, Role: "user", Text: "what time is it"}
	s.events <- realtimevoice.Event{Kind: realtimevoice.EventResponseCancelled, ResponseID: "r1", Status: "cancelled"}
	s.events <- realtimevoice.Event{Kind: realtimevoice.EventResponseStarted, ResponseID: "reply"}
	s.events <- realtimevoice.Event{Kind: realtimevoice.EventResponseDone, ResponseID: "reply", Status: "completed"}
	select {
	case <-s.created:
	case <-time.After(3 * time.Second):
		t.Fatal("the interrupted result was not told again")
	}
	if got, _ := judged.Load().(string); got != "what time is it" {
		t.Fatalf("decision asked with %q", got)
	}
	if last := s.lastText(); !strings.Contains(last, "tell it again briefly") {
		t.Fatalf("result not told again in full: %q", last)
	}
}
