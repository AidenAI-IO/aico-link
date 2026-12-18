package main

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"aico-agent/internal/agent"
	"aico-agent/internal/agent/agentpath"
	"aico-agent/internal/agent/contextmanager"
	"aico-agent/internal/agent/messages"
	"aico-agent/internal/agent/realtimevoice"
	"aico-agent/internal/agent/tts"
	"aico-agent/internal/agenttask"
	"aico-agent/internal/logging"
	streamcontract "aico-agent/internal/stream"
	"aico-agent/internal/util"

	"github.com/google/uuid"
	langtools "github.com/tmc/langchaingo/tools"
)

const (
	realtimeAudioReadTimeoutMs = 200
	realtimeConnectTimeout     = 15 * time.Second
	realtimeNotificationPoll   = 500 * time.Millisecond
	realtimeNotificationDrain  = 30 * time.Second
	realtimeCommentaryWait     = 15 * time.Second
	realtimeSleepDrain         = 30 * time.Second
	realtimePlaybackKeepAlive  = 10 * time.Second
	realtimeToolCallTimeout    = 30 * time.Second
	realtimeTaskResultDebounce = 500 * time.Millisecond
	realtimeContextReplayTurns = 10
	// realtimeInterruptedWordsWait bounds how long an interrupted result
	// waits for the user's words to be transcribed before it is finished.
	realtimeInterruptedWordsWait = 15 * time.Second
	// realtimeInterruptedDecisionTimeout bounds the decision on those words.
	// It leaves room for the main model's own 8-second bound.
	realtimeInterruptedDecisionTimeout = 10 * time.Second
	// realtimeTaskUpdateTellings bounds how often an update is told when its
	// response keeps failing or not finishing playback; after that it counts
	// as delivered, so a fault never makes it repeat for the whole session.
	realtimeTaskUpdateTellings = 3
	// realtimeContextReplayGap ends verbatim replay: a conversation resumed
	// after it gets the earlier turns only as one transcript marked old.
	// Replayed turns steer the model more than its instructions do, so an old
	// topic, an old answer, or an old work update would otherwise carry on.
	realtimeContextReplayGap          = 30 * time.Minute
	realtimeClientTurnEndpointSilence = 800 * time.Millisecond
	realtimeClientTurnSpeechThreshold = 500
	maxRetiredRealtimeResponseIDs     = 64
)

var errRealtimeShutdown = errors.New("realtime shutdown requested")

type realtimeProviderFailure struct {
	err error
}

func (e *realtimeProviderFailure) Error() string { return e.err.Error() }
func (e *realtimeProviderFailure) Unwrap() error { return e.err }

func markRealtimeProviderFailure(err error) error {
	if err == nil {
		return nil
	}
	return &realtimeProviderFailure{err: err}
}

func shouldAnnounceRealtimeSessionFailure(err error) bool {
	var providerFailure *realtimeProviderFailure
	return errors.As(err, &providerFailure)
}

type realtimeChatCommand struct {
	ctx     context.Context
	request agent.RealtimeChatRequest
	events  chan agent.RealtimeChatEvent
}

type realtimeToolResult struct {
	call    realtimevoice.Event
	output  string
	isError bool
	// visual holds the image a visual tool returned. output then carries the
	// tool result with a placeholder for the image, for a model that cannot
	// receive images; a model that can gets the image with the result.
	visual *agent.VisualToolObservation
}

// realtimeSemanticEmitter is the observer-side adapter for native realtime
// events. The daemon remains the owner of stale-response admission and output
// invalidation; this adapter only mirrors accepted events into the shared
// semantic contract. PCM stays on the playback/audio path.
type realtimeSemanticEmitter struct {
	sink           streamcontract.EventSink
	sequence       uint64
	outputEpoch    uint64
	responseEpoch  map[string]uint64
	conversationID string
	sessionEpoch   uint64
	turnID         string
	collaboration  *streamcontract.Collaboration
}

func newRealtimeSemanticEmitter(sink streamcontract.EventSink) *realtimeSemanticEmitter {
	if sink == nil {
		return nil
	}
	return &realtimeSemanticEmitter{
		sink:           sink,
		outputEpoch:    1,
		responseEpoch:  make(map[string]uint64),
		conversationID: "agent",
		sessionEpoch:   1,
	}
}

func (e *realtimeSemanticEmitter) nextResponseEpoch() {
	if e == nil {
		return
	}
	e.outputEpoch++
	if e.outputEpoch == 0 {
		e.outputEpoch = 1
	}
}

func (e *realtimeSemanticEmitter) invalidateOutput() {
	e.nextResponseEpoch()
}

func (e *realtimeSemanticEmitter) beginResponse(responseID string) {
	if e == nil {
		return
	}
	if responseID != "" {
		e.responseEpoch[responseID] = e.outputEpoch
	}
}

func (e *realtimeSemanticEmitter) epochFor(source realtimevoice.Event) uint64 {
	if e == nil {
		return 0
	}
	switch source.Kind {
	case realtimevoice.EventTranscriptDelta, realtimevoice.EventTranscriptFinal,
		realtimevoice.EventToolCall, realtimevoice.EventToolCallCancelled,
		realtimevoice.EventResponseStarted:
		if source.Role != "assistant" && source.Kind != realtimevoice.EventToolCall && source.Kind != realtimevoice.EventToolCallCancelled && source.Kind != realtimevoice.EventResponseStarted {
			return 0
		}
		if source.ResponseID != "" {
			if epoch, ok := e.responseEpoch[source.ResponseID]; ok {
				return epoch
			}
		}
		return e.outputEpoch
	default:
		return 0
	}
}

func (e *realtimeSemanticEmitter) emit(source realtimevoice.Event, outputEpoch ...uint64) {
	if e == nil || e.sink == nil {
		return
	}
	nextSequence := e.sequence + 1
	if nextSequence == 0 {
		nextSequence = 1
	}
	epoch := uint64(0)
	if len(outputEpoch) > 0 {
		epoch = outputEpoch[0]
	} else {
		epoch = e.epochFor(source)
	}
	identity := streamcontract.EventIdentity{
		EventID:        uuid.NewString(),
		Sequence:       nextSequence,
		ConversationID: e.conversationID,
		SessionEpoch:   e.sessionEpoch,
		ResponseID:     source.ResponseID,
		TurnID:         e.turnID,
		ItemID:         source.ItemID,
		OutputEpoch:    epoch,
		CallID:         source.CallID,
	}
	if bridged, ok := realtimevoice.BridgeEvent(identity, e.outputEpoch, source); ok {
		e.sequence = nextSequence
		bridged.Collaboration = e.collaboration
		_ = e.sink.Emit(context.Background(), bridged)
	}
}

func (e *realtimeSemanticEmitter) emitError(err error) {
	if e == nil || err == nil {
		return
	}
	e.emit(realtimevoice.Event{Kind: realtimevoice.EventError, Error: err})
}

// Tool results must be observable independently of model context. Providers
// emit calls, but the local executor owns the corresponding result.
func (e *realtimeSemanticEmitter) emitToolResult(call realtimevoice.Event, turnID, output string, isError bool) {
	if e == nil || e.sink == nil {
		return
	}
	e.sequence++
	kind := streamcontract.EventToolCompleted
	if isError {
		kind = streamcontract.EventToolFailed
	}
	event := streamcontract.NewEvent(streamcontract.EventIdentity{
		EventID: uuid.NewString(), Sequence: e.sequence, ConversationID: e.conversationID,
		SessionEpoch: e.sessionEpoch, TurnID: turnID, ResponseID: call.ResponseID, CallID: call.CallID,
	}, kind, map[string]string{"tool": call.Name, "arguments": call.Arguments, "output": output})
	event.Origin = "realtimevoice"
	event.Visibility = streamcontract.VisibilityUser
	_ = e.sink.Emit(context.Background(), event)
}

type realtimeToolTracker struct {
	pending      map[string]int
	seen         map[string]bool
	responseDone map[string]bool
}

func newRealtimeToolTracker() *realtimeToolTracker {
	return &realtimeToolTracker{
		pending:      make(map[string]int),
		seen:         make(map[string]bool),
		responseDone: make(map[string]bool),
	}
}

func (t *realtimeToolTracker) start(responseID string) {
	t.seen[responseID] = true
	t.pending[responseID]++
}

// complete returns true when response.done was already received and this was
// the final pending tool result, so the caller should create the continuation.
func (t *realtimeToolTracker) complete(responseID string) bool {
	if t.pending[responseID] > 0 {
		t.pending[responseID]--
	}
	if t.pending[responseID] != 0 || !t.responseDone[responseID] {
		return false
	}
	t.clear(responseID)
	return true
}

// done returns true when a tool-bearing response can continue immediately.
// A false return means either no tool was seen or pending tool work remains.
func (t *realtimeToolTracker) done(responseID string) (hasTools bool, continueNow bool) {
	if !t.seen[responseID] {
		return false, false
	}
	if t.pending[responseID] > 0 {
		t.responseDone[responseID] = true
		return true, false
	}
	t.clear(responseID)
	return true, true
}

func (t *realtimeToolTracker) clear(responseID string) {
	if responseID == "" {
		clear(t.pending)
		clear(t.seen)
		clear(t.responseDone)
		return
	}
	delete(t.pending, responseID)
	delete(t.seen, responseID)
	delete(t.responseDone, responseID)
}

// realtimeSleepState carries an end_conversation request through the farewell
// response and its playback drain. Standby is deferred until the goodbye has
// actually been spoken, and abandoned entirely if the user re-engages first.
type realtimeSleepState struct {
	requested bool
	drain     <-chan error
	cancel    context.CancelFunc
}

func (s *realtimeSleepState) request() { s.requested = true }

func (s *realtimeSleepState) pending() bool { return s.requested }

func (s *realtimeSleepState) shouldDrain() bool { return s.requested && s.drain == nil }

func (s *realtimeSleepState) startDrain(drain <-chan error, cancel context.CancelFunc) {
	s.drain = drain
	s.cancel = cancel
}

func (s *realtimeSleepState) draining() <-chan error { return s.drain }

func (s *realtimeSleepState) abandon() bool {
	if !s.requested {
		return false
	}
	s.requested = false
	s.drain = nil
	s.stopDrain()
	return true
}

func (s *realtimeSleepState) stopDrain() {
	if s.cancel != nil {
		s.cancel()
		s.cancel = nil
	}
}

type realtimeChatAdmission uint8

const (
	realtimeChatStart realtimeChatAdmission = iota
	realtimeChatQueueAfterResponse
	realtimeChatRejectBusy
)

type realtimeSessionAdmissionState struct {
	activeChat           bool
	queuedChat           bool
	responseActive       bool
	turnBlocked          bool
	localSpeechActive    bool
	notificationActive   bool
	notificationDraining bool
	// taskDraining is set while a task result that has been generated is
	// still playing. A chat waits for it instead of cutting it off.
	taskDraining     bool
	standbyPending   bool
	bridgePending    bool
	canSendUpdates   bool
	runtimeAvailable bool
	taskUpdatesReady bool
	pendingTaskCount int
}

func (s realtimeSessionAdmissionState) admission() realtimeChatAdmission {
	if s.activeChat || s.queuedChat || s.notificationActive || s.notificationDraining {
		return realtimeChatRejectBusy
	}
	if s.taskDraining {
		return realtimeChatQueueAfterResponse
	}
	if s.localSpeechActive && !s.responseActive && !s.turnBlocked {
		return realtimeChatQueueAfterResponse
	}
	if s.standbyPending {
		if s.responseActive {
			return realtimeChatQueueAfterResponse
		}
		if !s.turnBlocked {
			return realtimeChatStart
		}
	}
	if s.turnBlocked {
		return realtimeChatRejectBusy
	}
	return realtimeChatStart
}

func (s realtimeSessionAdmissionState) canInjectBackgroundResponse() bool {
	return s.canSendUpdates && !s.turnBlocked && !s.localSpeechActive &&
		!s.notificationActive && !s.notificationDraining && !s.taskDraining && !s.activeChat &&
		!s.standbyPending && !s.bridgePending
}

func (s realtimeSessionAdmissionState) canInjectTaskUpdates() bool {
	return s.taskUpdatesReady && s.pendingTaskCount > 0 && s.canInjectBackgroundResponse()
}

func (s realtimeSessionAdmissionState) canInjectVoiceNotification() bool {
	return s.runtimeAvailable && s.canInjectBackgroundResponse()
}

type realtimeChatBridge struct {
	commands chan realtimeChatCommand
	wakeup   func()
	delivery *realtimeTaskEvents // Owned by the serial standby and session loops.

	mu     sync.RWMutex
	active bool
	done   chan struct{}
}

func newRealtimeChatBridge(wakeups ...func()) *realtimeChatBridge {
	bridge := &realtimeChatBridge{commands: make(chan realtimeChatCommand, 8)}
	if len(wakeups) > 0 {
		bridge.wakeup = wakeups[0]
	}
	return bridge
}

func (b *realtimeChatBridge) Handle(ctx context.Context, request agent.RealtimeChatRequest) (<-chan agent.RealtimeChatEvent, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	events := make(chan agent.RealtimeChatEvent, 16)
	b.mu.RLock()
	active, done := b.active, b.done
	b.mu.RUnlock()
	command := realtimeChatCommand{ctx: ctx, request: request, events: events}
	var sessionDone <-chan struct{}
	if active {
		sessionDone = done
	}
	select {
	case b.commands <- command:
		if !active && b.wakeup != nil {
			b.wakeup()
		}
		return events, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-sessionDone:
		return nil, fmt.Errorf("realtime voice session is unavailable")
	}
}

func (b *realtimeChatBridge) activate() {
	b.mu.Lock()
	b.active = true
	b.done = make(chan struct{})
	b.mu.Unlock()
}

func (b *realtimeChatBridge) deactivate() {
	b.mu.Lock()
	if b.active && b.done != nil {
		close(b.done)
	}
	b.active = false
	b.done = nil
	b.mu.Unlock()
}

func (b *realtimeChatBridge) failQueued(message string) {
	for {
		select {
		case command := <-b.commands:
			sendRealtimeChatEvent(command, agent.RealtimeChatEvent{Type: agent.RealtimeChatEventError, Error: message})
			close(command.events)
		default:
			return
		}
	}
}

func sendRealtimeChatEvent(command realtimeChatCommand, event agent.RealtimeChatEvent) bool {
	select {
	case command.events <- event:
		return true
	case <-command.ctx.Done():
		return false
	}
}

func chatBridgeCommands(bridge *realtimeChatBridge) <-chan realtimeChatCommand {
	if bridge == nil {
		return nil
	}
	return bridge.commands
}

func chatCommandDone(command *realtimeChatCommand) <-chan struct{} {
	if command == nil || command.ctx == nil {
		return nil
	}
	return command.ctx.Done()
}

// relayRealtimeSessionEvents marks user re-engagement before forwarding its
// event, so farewell drain completion cannot win a select race and close the
// session while speech is already waiting to be handled.
func relayRealtimeSessionEvents(ctx context.Context, source <-chan realtimevoice.Event, capabilities realtimevoice.Capabilities) (<-chan realtimevoice.Event, <-chan struct{}) {
	events := make(chan realtimevoice.Event, 16)
	reengagement := make(chan struct{}, 1)
	go func() {
		defer close(events)
		// Track source ordering before the event loop consumes it, so a delayed
		// transcript refining an active response cannot win the farewell drain.
		providerResponseActive := false
		for {
			select {
			case <-ctx.Done():
				return
			case event, ok := <-source:
				if !ok {
					return
				}
				switch event.Kind {
				case realtimevoice.EventResponseStarted:
					providerResponseActive = true
				case realtimevoice.EventResponseDone, realtimevoice.EventResponseCancelled:
					providerResponseActive = false
				}
				if event.Kind == realtimevoice.EventSpeechStarted || event.Kind == realtimevoice.EventInterruption ||
					(!capabilities.InputTranscriptDisplayOnly && !providerResponseActive && (event.Kind == realtimevoice.EventTranscriptDelta || event.Kind == realtimevoice.EventTranscriptFinal) && event.Role == "user") {
					select {
					case reengagement <- struct{}{}:
					default:
					}
				}
				select {
				case events <- event:
				case <-ctx.Done():
					return
				}
			}
		}
	}()
	return events, reengagement
}

func consumeRealtimeReengagement(reengagement <-chan struct{}) bool {
	select {
	case <-reengagement:
		return true
	default:
		return false
	}
}

func abandonSleepForPendingRealtimeReengagement(sleep *realtimeSleepState, reengagement <-chan struct{}) bool {
	if !consumeRealtimeReengagement(reengagement) {
		return false
	}
	return sleep.abandon()
}

func runRealtimeWakeupMode(cfg agent.Config, sigChan chan os.Signal, newWatcher voiceWakeupWatcherFactory) {
	runRealtimeWakeupModeWithServer(cfg, sigChan, nil, nil, nil, newWatcher)
}

// runRealtimeWakeupModeWithServer owns the realtime voice path. The legacy wakeup
// runners remain separate so they can be restored without changing this path.
func runRealtimeWakeupModeWithServer(cfg agent.Config, sigChan chan os.Signal, server *agent.Server, runtime *agent.Runtime, tasks *agenttask.Manager, newWatcher voiceWakeupWatcherFactory, reload ...<-chan struct{}) {
	activations := newRealtimeActivations()
	events := activations.events
	// A typed chat request wakes the loop without claiming the device: on its
	// own it opens a text session with no microphone or speaker.
	bridge := newRealtimeChatBridge(activations.Wake)
	voiceNotificationTicker := time.NewTicker(realtimeNotificationPoll)
	defer voiceNotificationTicker.Stop()
	var notificationFallbackCancel context.CancelFunc
	var notificationFallbackDone chan struct{}
	var failureAnnouncementCancel context.CancelFunc
	var failureAnnouncementDone chan struct{}
	failureAnnouncementClipPlayed := false
	pendingActivation := false
	// The prerecorded clip only announces that speech is unavailable; it does
	// not carry the notification text, so the notification stays pending on
	// purpose. Latch it to once per standby period, otherwise the notification
	// poll replays the same clip every realtimeNotificationPoll.
	clipPlayed := false
	clipLatched := false
	collectNotificationFallback := func() {
		if notificationFallbackDone == nil {
			return
		}
		<-notificationFallbackDone
		clipLatched = clipLatched || clipPlayed
		notificationFallbackCancel = nil
		notificationFallbackDone = nil
	}
	stopNotificationFallback := func() {
		if notificationFallbackCancel != nil {
			notificationFallbackCancel()
		}
		collectNotificationFallback()
	}
	defer stopNotificationFallback()
	collectFailureAnnouncement := func() {
		if failureAnnouncementDone == nil {
			return
		}
		<-failureAnnouncementDone
		clipLatched = clipLatched || failureAnnouncementClipPlayed
		failureAnnouncementCancel = nil
		failureAnnouncementDone = nil
	}
	stopFailureAnnouncement := func() {
		if failureAnnouncementCancel != nil {
			failureAnnouncementCancel()
		}
		collectFailureAnnouncement()
	}
	defer stopFailureAnnouncement()
	startFailureAnnouncement := func(sessionErr error) {
		if cfg.Benchmark.RealtimeText {
			return
		}
		if server == nil || !shouldAnnounceRealtimeSessionFailure(sessionErr) || failureAnnouncementDone != nil {
			return
		}
		failureCtx, cancel := context.WithCancel(context.Background())
		done := make(chan struct{})
		failureAnnouncementCancel = cancel
		failureAnnouncementDone = done
		failureAnnouncementClipPlayed = false
		go func() {
			defer close(done)
			failureAnnouncementClipPlayed = announceRealtimeSessionFailure(failureCtx, server, sessionErr)
		}()
	}
	failureAnnouncementFinished := func() <-chan struct{} {
		if failureAnnouncementDone == nil {
			return nil
		}
		return failureAnnouncementDone
	}
	startNotificationFallback := func() {
		if cfg.Benchmark.RealtimeText {
			return
		}
		if server == nil || runtime == nil || notificationFallbackDone != nil || failureAnnouncementDone != nil {
			return
		}
		allowClip := !clipLatched
		if !server.CanSpeakVoiceNotification(allowClip) {
			return
		}
		fallbackCtx, cancel := context.WithCancel(context.Background())
		done := make(chan struct{})
		notificationFallbackCancel = cancel
		notificationFallbackDone = done
		clipPlayed = false
		go func() {
			defer close(done)
			clipPlayed = deliverPendingVoiceNotification(fallbackCtx, runtime, allowClip, server.SpeakVoiceNotification)
		}()
	}
	notificationFallbackFinished := func() <-chan struct{} {
		if notificationFallbackDone == nil {
			return nil
		}
		return notificationFallbackDone
	}
	if server != nil {
		handler := bridge.Handle
		if cfg.RealtimeVoiceOnly() {
			// A typed request must not wake a microphone-only provider or
			// fall through to a different engine against the same history.
			handler = func(context.Context, agent.RealtimeChatRequest) (<-chan agent.RealtimeChatEvent, error) {
				return nil, fmt.Errorf("realtime provider %s does not support text injection", realtimeProviderType(cfg))
			}
		}
		server.SetRealtimeChatHandler(handler)
		defer server.SetRealtimeChatHandler(nil)
		if !cfg.Benchmark.RealtimeText {
			// A browser starting a voice session from the Web UI wakes the
			// loop like any other activation; the session then takes the
			// browser's audio endpoint instead of the device.
			server.SetRealtimeVoiceActivation(activations.Wake)
			defer server.SetRealtimeVoiceActivation(nil)
		}
	}
	logging.Infof("agent", "ready", "Starting realtime MCU wakeup listener...")
	var watchers []wakeupWatcher
	var err error
	if !cfg.Benchmark.RealtimeText {
		watchers, err = startWakeupWatchers(newWatcher, activations.Wakeup)
	}
	if err != nil {
		logging.Warnf("agent", "realtime", "MCU wakeup unavailable: %v; /api/chat activation remains enabled", err)
	} else {
		defer stopWakeupWatchers(watchers)
	}

	logging.Infof("agent", "ready", "Waiting for realtime activation (/api/chat or %s)... Ctrl+C to quit", wakeupReadyLabel(cfg))
	bridge.delivery = newRealtimeTaskEvents(tasks)
	var standby standbyDelivery
	defer standby.finish(bridge.delivery)
	// voice is the conversation in progress. It spans the provider sessions
	// that carry it, so a session the provider rotates reconnects with the
	// same audio endpoint, mute state and stop request. It stays nil without
	// an agent server, where sessions use the device and have no controls.
	var voice *agent.RealtimeVoiceSession
	endVoice := func(reason string) {
		if voice != nil {
			if server != nil {
				server.EndRealtimeVoiceSession(voice, reason)
			} else {
				voice.Audio().Close(reason)
			}
			voice = nil
		}
		activations.SetRunning(false)
		activations.SetTextSession(nil)
	}
	defer endVoice("")
	for {
		if reloadRequested(reload) {
			bridge.failQueued("voice configuration changed; retry the request")
			return
		}
		select {
		case <-reloadStop(reload):
			bridge.failQueued("voice configuration changed; retry the request")
			return
		case <-sigChan:
			stopNotificationFallback()
			stopFailureAnnouncement()
			logging.Infof("agent", "exit", "Stopped.")
			return
		case <-voiceNotificationTicker.C:
			if voice == nil && !cfg.Benchmark.RealtimeText && !pendingActivation && len(events) == 0 {
				standby.poll(bridge.delivery, runtime.SendTaskNotification)
			}
			startNotificationFallback()
		case <-notificationFallbackFinished():
			collectNotificationFallback()
		case <-failureAnnouncementFinished():
			collectFailureAnnouncement()
			if pendingActivation {
				pendingActivation = false
				signalWakeupEvent(events)
			}
		case <-events:
			standby.finish(bridge.delivery)
			// Realtime is the preferred consumer. Stop idle standalone speech
			// before opening the realtime audio session.
			stopNotificationFallback()
			if failureAnnouncementCancel != nil {
				// Do not block the wakeup loop waiting for a provider that is
				// already being canceled. Keep the activation queued and start
				// the session after the failure announcement exits.
				failureAnnouncementCancel()
				pendingActivation = true
				continue
			}
			logging.Infof("agent", "realtime", "Activation requested, connecting realtime voice model...")
			var semanticSink streamcontract.EventSink
			if server != nil {
				semanticSink = server.RealtimeEventSink()
				if cfg.Benchmark.RealtimeText {
					collaboration := server.CollaborationRecorder()
					semanticSink = collaboration
					if tasks != nil {
						tasks.SetEventSink(collaboration)
					}
				}
			}
			realtimeBeforeClaim()
			if voice == nil {
				// A browser waiting to start brings its own audio. Otherwise
				// the device opens only for a device activation; a typed chat
				// request on its own opens a text session.
				requested := realtimeRequestedRoute(activations.TakeDevice(), chatBridgeHasPending(bridge))
				if server != nil && !cfg.Benchmark.RealtimeText {
					voice = server.ClaimRealtimeVoiceSession(cfg, requested)
					if voice == nil {
						// The only wakeup came from a browser start that was
						// since withdrawn, or from a chat request that was
						// canceled. Opening the device would start a session
						// nobody asked for.
						logging.Infof("agent", "realtime", "Activation was withdrawn before the session began; staying in standby")
						continue
					}
				} else if !cfg.Benchmark.RealtimeText && requested == agent.RealtimeAudioRouteDevice {
					voice = agent.NewRealtimeVoiceSession(agent.NewDeviceRealtimeAudioIO(cfg))
				}
				if voice.Route() == agent.RealtimeAudioRouteText {
					activations.SetTextSession(voice.RequestStop)
				} else {
					activations.SetRunning(true)
				}
			}
			sessionErr := realtimeSessionRunner(cfg, sigChan, runtime, tasks, semanticSink, voice, bridge)
			rotated := errors.Is(sessionErr, realtimevoice.ErrSessionRotated)
			if rotated && voice.Stopped() {
				// The conversation was ended while the provider was rotating
				// its session; do not reconnect.
				rotated, sessionErr = false, nil
			}
			route := voice.Route()
			if !rotated {
				reason := ""
				if sessionErr == nil {
					if err := voice.PlaySessionEndPrompt(); err != nil {
						logging.Warnf("agent", "audio", "Session end prompt failed: %v", err)
					}
				} else if !errors.Is(sessionErr, errRealtimeShutdown) {
					reason = sessionErr.Error()
				}
				endVoice(reason)
			}
			if errors.Is(sessionErr, errRealtimeShutdown) {
				return
			} else if rotated {
				// The provider capped session lifetime rather than failing, so the
				// conversation continues in a fresh session instead of dropping back
				// to idle. Queued chat requests are kept: they remain answerable
				// after the handover.
				logging.Warnf("agent", "realtime", "session rotated by provider, reconnecting: %v", sessionErr)
			} else if sessionErr != nil {
				logging.Errorf("agent", "realtime", "session ended: %v", sessionErr)
				bridge.failQueued(sessionErr.Error())
				// The failed Realtime session cannot voice its own failure. Start
				// the standalone announcement without blocking activation handling;
				// a new activation cancels this speech first. A browser session
				// reports its failure in the Web UI instead of on the device.
				if route == agent.RealtimeAudioRouteDevice {
					startFailureAnnouncement(sessionErr)
				}
			}
			// Device activations during the session were served by it. Settle
			// clears them and drains their queued wakeups, keeping any that
			// arrives meanwhile, and wakes the loop again to reconnect a
			// rotated session, to answer an API request that arrived during
			// teardown, or to start a browser voice session queued meanwhile.
			activations.Settle(route != agent.RealtimeAudioRouteText, failureAnnouncementDone != nil, func() bool {
				return rotated || chatBridgeHasPending(bridge) || (server != nil && server.RealtimeVoicePending())
			})
			if !rotated {
				// A new standby period may face a different TTS state, and the
				// user has had a chance to hear the clip already, so re-arm it.
				clipLatched = false
				logging.Infof("agent", "ready", "Waiting for realtime activation...")
			}
		}
	}
}

// realtimeRequestedRoute names the route a session opens for when no browser
// voice start is waiting: the device for a wake word, button press or task
// update, a text session for a typed chat request alone, and nothing
// otherwise.
func realtimeRequestedRoute(device, chatPending bool) agent.RealtimeAudioRoute {
	switch {
	case device:
		return agent.RealtimeAudioRouteDevice
	case chatPending:
		return agent.RealtimeAudioRouteText
	default:
		return ""
	}
}

func drainRealtimeWakeups(events <-chan struct{}, failureAnnouncementPending bool) {
	// A wakeup queued while failure speech starts is a new activation. Leave
	// it for the event loop to cancel the announcement and set pendingActivation.
	// The channel already coalesces ASR/API wakeups into one pending event.
	if failureAnnouncementPending {
		return
	}
	for {
		select {
		case <-events:
		default:
			return
		}
	}
}

func realtimeProviderType(cfg agent.Config) string {
	provider := cfg.RealtimeProviderType()
	if provider == "" {
		return "qwen"
	}
	return provider
}

func realtimeProviderSessionConfig(cfg agent.Config, runtime *agent.Runtime) realtimevoice.SessionConfig {
	return realtimeProviderSessionConfigWithTools(cfg, runtime, nil, cfg.Benchmark.RealtimeText)
}

// The shared Worker manager survives mode changes. Its presence doesn't mean
// this provider delegates work. Use one tool snapshot for declaration and dispatch.
func realtimeSessionSetup(cfg agent.Config, runtime *agent.Runtime, tasks *agenttask.Manager, textOnly bool) (realtimevoice.SessionConfig, realtimeVoiceToolExecutor) {
	var runtimeTools []langtools.Tool
	if !cfg.UseBackendAgentEffective() {
		runtimeTools = runtime.AvailableTools()
		tasks = nil
	}
	return realtimeProviderSessionConfigWithTools(cfg, runtime, runtimeTools, textOnly),
		newRealtimeVoiceToolExecutor(runtime, tasks, runtimeTools)
}

// realtimeProviderSessionConfigWithTools builds the provider session
// configuration. textOnly asks for text replies, for a session that has no
// speaker to play speech on.
func realtimeProviderSessionConfigWithTools(cfg agent.Config, runtime *agent.Runtime, runtimeTools []langtools.Tool, textOnly bool) realtimevoice.SessionConfig {
	voice := cfg.VoiceModel.Voice
	inputFormat := cfg.VoiceModel.InputAudioFormat
	if inputFormat == "" {
		inputFormat = "pcm"
	}
	outputFormat := cfg.VoiceModel.OutputAudioFormat
	if outputFormat == "" {
		outputFormat = "pcm"
	}
	turnType := cfg.VoiceModel.TurnDetection
	turnThreshold := cfg.VoiceModel.TurnDetectionThreshold
	turnSilenceMs := cfg.VoiceModel.TurnDetectionSilenceMs
	turnEagerness := cfg.VoiceModel.TurnDetectionEagerness
	switch realtimeProviderType(cfg) {
	case realtimevoice.ProviderQwen:
		turnEagerness = ""
		if turnType == "" {
			turnType = "smart_turn_v2"
		}
	case realtimevoice.ProviderOpenAI:
		if turnType == "" {
			turnType = "semantic_vad"
		}
		// Send only the selected mode's settings; the other mode's values stay
		// stored for when the user switches back.
		if turnType == "semantic_vad" {
			turnThreshold = nil
			turnSilenceMs = 0
		} else {
			turnEagerness = ""
		}
	default:
		turnType = ""
		turnThreshold = nil
		turnSilenceMs = 0
		turnEagerness = ""
	}
	baseInstructions := agent.DefaultRealtimeToolExecutionInstructions
	if cfg.UseBackendAgentEffective() {
		baseInstructions = agent.DefaultRealtimeVoiceInstructions
		if cfg.RealtimeVoiceOnly() {
			baseInstructions += " Work updates are spoken directly in your voice, without internal identifiers. When the user confirms a requested action, first call query_agent_task to get the current pending action ID and goal revision before calling response_user_action."
		}
	}
	instructionParts := []string{baseInstructions}
	if prompt := strings.TrimSpace(cfg.Prompt); prompt != "" {
		instructionParts = append(instructionParts, prompt)
	}
	instructionParts = append(instructionParts, agent.RealtimeResponseLanguageGuidance(cfg.LocaleOrDefault()))
	instructions := strings.TrimSpace(strings.Join(instructionParts, "\n\n"))
	// The saved profile closes the instructions, as it closes the backend
	// system prompt. Each provider session reads it when it opens, so a
	// profile saved during a conversation applies from the next session. A
	// failed read keeps the section the stored user context already carries.
	profile, profileErr := runtime.UserProfilePrompt(context.Background())
	if profileErr != nil {
		profile = runtime.StoredUserContextProfile()
	}
	instructions = agent.WithUserProfileSection(instructions, profile)
	enableEmotion := cfg.VoiceModel.EnableSpeechEmotion
	if enableEmotion == nil {
		v := true
		enableEmotion = &v
	}
	return realtimevoice.SessionConfig{APIKey: cfg.VoiceModel.APIKey, Model: cfg.VoiceModel.Model, Voice: voice, Instructions: instructions,
		InputAudioFormat: inputFormat, OutputAudioFormat: outputFormat, MaxHistoryTurns: realtimeContextReplayTurns,
		TurnDetection: turnType, TurnDetectionThresh: turnThreshold, TurnDetectionSilenceMs: turnSilenceMs, TurnDetectionEagerness: turnEagerness,
		EnableSpeechEmotion: enableEmotion, ThinkingLevel: cfg.VoiceModel.ThinkingLevel,
		// realtime-text benchmarks score coordination, not speech, and a text
		// session has no speaker; text replies avoid audio generation cost
		// where the provider supports it.
		TextOutputOnly: textOnly,
		Tools:          realtimeVoiceToolDefinitionsWithTools(cfg, runtime, runtimeTools)}
}

// realtimeClientTurnEndpoint tracks a local speech turn when a provider
// requires client-side endpointing. The provider contract exposes commit()
// but does not expose a server VAD stream, so a small energy gate is needed
// to delimit turns on the hardware.
type realtimeClientTurnEndpoint struct {
	silenceDuration time.Duration
	speechActive    bool
	lastSpeechAt    time.Time
}

func newRealtimeClientTurnEndpoint(silenceMs int) *realtimeClientTurnEndpoint {
	silence := realtimeClientTurnEndpointSilence
	if silenceMs > 0 {
		silence = time.Duration(silenceMs) * time.Millisecond
	}
	return &realtimeClientTurnEndpoint{silenceDuration: silence}
}

func (e *realtimeClientTurnEndpoint) Observe(pcm []byte, now time.Time) bool {
	if e == nil || pcm16MeanAbs(pcm) < realtimeClientTurnSpeechThreshold {
		return false
	}
	e.markSpeech(now)
	return true
}

func (e *realtimeClientTurnEndpoint) markSpeech(now time.Time) {
	e.speechActive = true
	e.lastSpeechAt = now
}

func (e *realtimeClientTurnEndpoint) Due(now time.Time) bool {
	return e != nil && e.speechActive && !e.lastSpeechAt.IsZero() && now.Sub(e.lastSpeechAt) >= e.silenceDuration
}

func (e *realtimeClientTurnEndpoint) Reset() {
	if e == nil {
		return
	}
	e.speechActive = false
	e.lastSpeechAt = time.Time{}
}

func realtimeAdmissionSpeechActive(endpoint *realtimeClientTurnEndpoint) bool {
	return endpoint != nil && endpoint.speechActive
}

// shouldTrackRealtimeAdmissionSpeech prevents the local energy gate from
// racing an explicit text response during session startup. The first audio
// chunk can be microphone startup noise (or audio already buffered before the
// chat command is selected); treating it as a new turn retires the pending
// anonymous response before Gemini emits response.created. Providers with
// server-authoritative turn detection still use the gate as a transient
// injection guard, but only provider events may promote audio into an input
// turn.
func shouldTrackRealtimeAdmissionSpeech(state *realtimeTurnState, chatPending bool, capabilities realtimevoice.Capabilities) bool {
	if state == nil || state.responseRequestPending {
		return false
	}
	if chatPending && !capabilities.ServerAuthoritativeTurnDetection {
		return false
	}
	if capabilities.ServerAuthoritativeInterruption && (state.responseActive || state.responseTerminalPending) {
		return false
	}
	return true
}

// observeRealtimeAdmissionSpeech updates the local energy endpoint without
// claiming provider-owned turns. Server-authoritative providers use the
// endpoint only to prevent text injection while speech is still in progress.
func observeRealtimeAdmissionSpeech(endpoint *realtimeClientTurnEndpoint, state *realtimeTurnState, capabilities realtimevoice.Capabilities, pcm []byte, now time.Time, clearAfterSilence bool) (started, stopped bool) {
	if endpoint == nil || state == nil {
		return false, false
	}
	wasActive := endpoint.speechActive
	endpoint.Observe(pcm, now)
	started = !wasActive && endpoint.speechActive
	if started && !capabilities.ServerAuthoritativeTurnDetection {
		state.speechStarted()
	}
	if !clearAfterSilence || !endpoint.speechActive || !endpoint.Due(now) {
		return started, false
	}
	endpoint.Reset()
	if !capabilities.ServerAuthoritativeTurnDetection {
		state.localSpeechStopped()
	}
	return started, true
}

func pcm16MeanAbs(pcm []byte) int {
	const sampleBytes = 2
	if len(pcm) < sampleBytes {
		return 0
	}
	var total uint64
	samples := len(pcm) / sampleBytes
	for i := 0; i < samples; i++ {
		value := int64(int16(binary.LittleEndian.Uint16(pcm[i*sampleBytes:])))
		if value < 0 {
			value = -value
		}
		total += uint64(value)
	}
	return int(total / uint64(samples))
}

const (
	realtimeCurrentTimeTool        = "get_current_time"
	realtimeRecallTool             = "recall_memory"
	realtimeSaveMemoryTool         = "save_memory"
	realtimeForgetMemoryTool       = "forget_memory"
	realtimeRecallChunksTool       = "recall_session_chunks"
	realtimeAudioVolumeTool        = "audio_volume"
	realtimeCreateTaskTool         = "create_agent_task"
	realtimeCancelTaskTool         = "cancel_agent_task"
	realtimeUpdateTaskTool         = "update_agent_task"
	realtimeQueryTaskTool          = "query_agent_task"
	realtimeResponseUserActionTool = "response_user_action"
	realtimeEndConversationTool    = "end_conversation"
	realtimeWaitForWakeupTool      = "wait_for_wakeup"
	realtimeRequestUserActionTool  = "request_user_action"
)

// realtimeTaskKind maps the foreground's optional kind to a worker kind. GUI
// is the default; recap is internal maintenance the foreground cannot request.
func realtimeTaskKind(kind string) (agenttask.Kind, error) {
	switch agenttask.Kind(strings.ToLower(strings.TrimSpace(kind))) {
	case "", agenttask.KindGUI:
		return agenttask.KindGUI, nil
	case agenttask.KindBackground:
		return agenttask.KindBackground, nil
	default:
		return "", fmt.Errorf("unsupported task kind %q; use gui or background", kind)
	}
}

var realtimeDelegatedTools = []string{
	realtimeRecallTool,
	realtimeSaveMemoryTool,
	realtimeForgetMemoryTool,
	realtimeRecallChunksTool,
	realtimeAudioVolumeTool,
}

var realtimeBackendCommunicationRuntimeTools = map[string]struct{}{
	realtimeRequestUserActionTool: {},
	realtimeWaitForWakeupTool:     {},
	// read_image returns an image the realtime protocol cannot attach; the
	// realtime model would receive it as base64 text.
	"read_image": {},
}

func realtimeVoiceToolDefinitions(cfg agent.Config, runtime *agent.Runtime) []realtimevoice.Tool {
	return realtimeVoiceToolDefinitionsWithTools(cfg, runtime, nil)
}

func realtimeVoiceToolDefinitionsWithTools(cfg agent.Config, runtime *agent.Runtime, runtimeTools []langtools.Tool) []realtimevoice.Tool {
	usesBackendAgent := cfg.UseBackendAgentEffective()
	historyTool := agent.NewRecallSessionChunksTool(nil)
	tools := []realtimevoice.Tool{
		realtimeVoiceToolDefinition(
			realtimeCurrentTimeTool,
			"Get the current local date, time, timezone, and UTC offset.",
			map[string]any{"type": "object", "properties": map[string]any{}},
		),
		realtimeDelegatedVoiceToolDefinition(
			agent.NewRecallMemoryTool(nil),
			agent.RecallMemoryDescription(!usesBackendAgent),
		),
		realtimeDelegatedVoiceToolDefinition(
			agent.NewSaveMemoryTool(nil),
			"Save a long-term memory for future recall. Do NOT call it for one-off or time-bound plans, appointments, reminders, passing states, chat, or a secret (password, PIN, card number) the user merely mentions; just reply, without claiming you remembered anything. Call it when the user asks you to remember or save something, and for stable preferences, rules, or procedures you observe. A secret is kept only if the user explicitly asked to keep it. Do not tell the user you remembered it until this tool returns status=saved or status=ignored for a duplicate. Use profile for durable user facts such as name, location, or timezone; preference or rule for future defaults and must/must-not behavior; procedure for how-to steps; fact for stable info worth recalling later.",
		),
		realtimeDelegatedVoiceToolDefinition(
			agent.NewForgetMemoryTool(nil),
			"Delete a saved memory when the user asks you to forget it. First call recall_memory to find the memory id, then pass that id here. Do not tell the user it was forgotten until this tool returns successfully. Never expose the id to the user.",
		),
		realtimeDelegatedVoiceToolDefinition(
			historyTool, historyTool.Description(),
		),
		realtimeDelegatedVoiceToolDefinition(
			agent.NewAudioVolumeTool(""),
			"Get or set your own speaking volume. Omit volume to read the current value. When setting volume, do not tell the user it changed until this tool returns. This controls your playback volume only, not the phone's system volume.",
		),
		realtimeVoiceToolDefinition(
			realtimeEndConversationTool,
			"End the voice conversation and return to standby when the user is done or asks to stop talking, for example goodbye, 退下, 退一下, 再见, stop listening, go idle, or standby. Say a short farewell in the same response; the microphone stays open until you finish speaking. The user can start a new conversation at any time, and you keep your memory and history. Background work continues. Results may arrive by app notification, otherwise they wait for the next session.",
			map[string]any{"type": "object", "properties": map[string]any{}},
		),
	}
	if !usesBackendAgent {
		if runtime != nil {
			if runtimeTools == nil {
				runtimeTools = runtime.AvailableTools()
			}
			for _, tool := range runtimeTools {
				if tool == nil {
					continue
				}
				if _, excluded := realtimeBackendCommunicationRuntimeTools[tool.Name()]; excluded {
					continue
				}
				if containsRealtimeVoiceTool(tools, tool.Name()) {
					continue
				}
				spec := agent.NewToolSpec(tool)
				tools = append(tools, realtimeVoiceToolDefinition(spec.Name, spec.Description, spec.LLMSchema()))
			}
		}
	}

	if usesBackendAgent {
		tools = append(tools, agentTaskToolDefinitions(false)...)
		if runtime != nil && runtime.WorkerTasks() != nil {
			if schedule, ok := runtime.Tool("schedule"); ok {
				tools = append(tools, realtimeDelegatedVoiceToolDefinition(schedule, schedule.Description()))
			}
		}
	}
	return tools
}

func agentTaskToolDefinitions(classic bool) []realtimevoice.Tool {
	const taskListNote = " The tasks array lists outstanding work after the call, without progress summaries."
	const createReceipt = "Submit work asynchronously. A successful call means accepted, NOT done. Once all work is submitted, acknowledge it once and end your reply. Never report completion from this response or its tasks list. Only report success when a later work update or query_agent_task for the returned id shows status completed and the result confirms it. On error, say you could not start the work. "
	createDescription := "Use for phone or device actions, screen reading, apps, the user's connected phone data, external actions, lookups, and multi-step work. Write a self-contained goal that includes what the user told you. If background work reports that it needs a device, create it again with kind gui."
	kindDescription := "gui (the default): anything that needs the phone or another device, including the screen, apps, device state, the user's phone data, sending messages, or any other external action. " +
		"background: only work that needs no device, such as a web search, the weather, an encyclopedia entry, a calculation, or something from memory or earlier conversations; it runs alongside device work. " +
		"When unsure, use gui."
	if classic {
		createDescription = "Use only for work that should continue independently of this turn. Handle ordinary device operations and lookups yourself with the available tools. Include a self-contained goal."
		kindDescription = "For delegated work only: use background for a device-free lookup, or gui (the default) if the work needs a device."
	}
	return []realtimevoice.Tool{
		realtimeVoiceToolDefinition(
			realtimeCreateTaskTool,
			createReceipt+createDescription+taskListNote,
			map[string]any{
				"type": "object",
				"properties": map[string]any{
					"task": map[string]any{"type": "string", "description": "A self-contained description of the work, preserving the user's intent, constraints, and scope. Include relevant information already established in the conversation; leave unknown information unknown."},
					"kind": map[string]any{
						"type":        "string",
						"enum":        []string{string(agenttask.KindGUI), string(agenttask.KindBackground)},
						"description": kindDescription,
					},
				},
				"required": []string{"task"},
			},
		),
		realtimeVoiceToolDefinition(
			realtimeCancelTaskTool,
			"Stop work the user wants stopped. If the work already finished but its result has not been told yet, this clears that result. Status cancelling means the stop is still in progress; confirm the stop only when a later result shows status cancelled."+taskListNote,
			map[string]any{
				"type": "object",
				"properties": map[string]any{
					"task_id": map[string]any{"type": "string"},
				},
				"required": []string{"task_id"},
			},
		),
		realtimeVoiceToolDefinition(
			realtimeUpdateTaskTool,
			"Replace the complete goal of queued, running, or waiting work when the user changes or corrects that same request. Do not use it to add an unrelated request; create a separate task for that. Accepting the new goal does not complete the work. If it returns an error, tell the user you could not update the work."+taskListNote,
			map[string]any{
				"type": "object",
				"properties": map[string]any{
					"task_id": map[string]any{"type": "string"},
					"task":    map[string]any{"type": "string", "description": "The complete updated goal, including all requirements that still apply."},
				},
				"required": []string{"task_id", "task"},
			},
		),
		realtimeVoiceToolDefinition(
			realtimeQueryTaskTool,
			"Check the status, result, and progress summary of work you are handling. Pass the task_id you were given, or omit it to list every outstanding task: work still in flight, and finished work whose result you have not been told about yet.",
			map[string]any{
				"type": "object",
				"properties": map[string]any{
					"task_id": map[string]any{"type": "string", "description": "Task to report. Omit to list every outstanding task."},
				},
			},
		),
		realtimeVoiceToolDefinition(
			realtimeResponseUserActionTool,
			"Continue work after the user did the device action you asked for. Only call after the user confirms completion. Pass the current action_id and goal_revision from the work update along with what the user did as user_message.",
			map[string]any{"type": "object", "properties": map[string]any{"task_id": map[string]any{"type": "string"}, "user_message": map[string]any{"type": "string"}, "action_id": map[string]any{"type": "string"}, "goal_revision": map[string]any{"type": "integer"}}, "required": []string{"task_id", "action_id", "goal_revision", "user_message"}},
		),
	}
}

func containsRealtimeVoiceTool(tools []realtimevoice.Tool, name string) bool {
	for _, tool := range tools {
		if tool.Name == name {
			return true
		}
	}
	return false
}

func realtimeVoiceToolDefinition(name, description string, parameters map[string]any) realtimevoice.Tool {
	encoded, err := json.Marshal(parameters)
	if err != nil {
		encoded = json.RawMessage(`{"type":"object","properties":{}}`)
	}
	return realtimevoice.Tool{Name: name, Description: description, Parameters: encoded}
}

func realtimeDelegatedVoiceToolDefinition(tool langtools.Tool, description string) realtimevoice.Tool {
	spec := agent.NewToolSpec(tool)
	return realtimeVoiceToolDefinition(spec.Name, description, spec.LLMSchema())
}

type realtimeVoiceToolExecutor struct {
	runtime   *agent.Runtime
	delegated map[string]langtools.Tool
	now       func() time.Time
	tasks     *agenttask.Manager
	// timezone returns the session time zone; nil reports now as is.
	timezone func() string
}

func newRealtimeVoiceToolExecutor(runtime *agent.Runtime, tasks *agenttask.Manager, availableTools ...[]langtools.Tool) realtimeVoiceToolExecutor {
	executor := realtimeVoiceToolExecutor{now: time.Now, tasks: tasks, runtime: runtime}
	if runtime == nil {
		return executor
	}
	executor.timezone = func() string { return realtimeSessionTimezone(runtime.ConfigSnapshot(), runtime.PhoneBridge()) }
	var available []langtools.Tool
	if len(availableTools) > 0 && availableTools[0] != nil {
		available = availableTools[0]
	} else {
		available = make([]langtools.Tool, 0, len(realtimeDelegatedTools))
		names := append([]string(nil), realtimeDelegatedTools...)
		names = append(names, "schedule")
		for _, name := range names {
			if tool, ok := runtime.Tool(name); ok {
				available = append(available, tool)
			}
		}
	}
	executor.delegated = make(map[string]langtools.Tool, len(available))
	for _, tool := range available {
		if tool == nil {
			continue
		}
		if _, excluded := realtimeBackendCommunicationRuntimeTools[tool.Name()]; excluded {
			continue
		}
		executor.delegated[tool.Name()] = tool
	}
	return executor
}

// result runs a tool call and separates the image a visual tool returns from
// its text, so the image never reaches the provider as base64 text.
func (e realtimeVoiceToolExecutor) result(ctx context.Context, call realtimevoice.Event) realtimeToolResult {
	result := realtimeToolResult{call: call}
	tool := e.delegated[call.Name]
	if call.Name == "shell" && tool != nil && e.runtime != nil {
		observation := e.runtime.RunRealtimeShell(ctx, tool, call.Arguments)
		result.output = observation.ToolContentWithoutImages(agent.ImageOmittedModelUnsupported)
		if len(observation.Images()) > 0 {
			result.visual = &observation
		}
	} else {
		result.output = e.call(ctx, call.Name, call.Arguments)
		if observation, ok := agent.SplitVisualToolOutput(tool, result.output); ok {
			result.output = observation.ToolContentWithoutImages(agent.ImageOmittedModelUnsupported)
			result.visual = &observation
		}
	}
	// Local tools encode execution errors in the top-level error envelope.
	// Carry that outcome separately from the display text to semantic clients.
	var envelope struct {
		Error json.RawMessage `json:"error"`
	}
	if json.Unmarshal([]byte(result.output), &envelope) == nil {
		value := strings.TrimSpace(string(envelope.Error))
		result.isError = value != "" && value != "null" && value != `""` && value != "false"
	}
	return result
}

// sendRealtimeToolResult returns a tool result to the provider. A model that
// accepts images gets a visual tool's images with the result, as the backend
// model gets them in the following state message; any other model gets the
// result with a placeholder for each image.
func sendRealtimeToolResult(ctx context.Context, sender realtimevoice.ToolResultSender, imageSender realtimevoice.ImageToolResultSender, result realtimeToolResult) error {
	if result.visual != nil && imageSender != nil {
		return imageSender.SendToolResultWithImages(ctx, result.call.CallID, result.visual.ToolContent(), realtimeImages(result.visual.Images()))
	}
	return sender.SendToolResult(ctx, result.call.CallID, result.output)
}

func realtimeImages(images []agent.VisualImage) []realtimevoice.Image {
	converted := make([]realtimevoice.Image, 0, len(images))
	for _, image := range images {
		converted = append(converted, realtimevoice.Image{Caption: image.Caption, MIMEType: image.MIMEType, Data: image.Data})
	}
	return converted
}

func (e realtimeVoiceToolExecutor) call(ctx context.Context, name, arguments string) string {
	switch name {
	case realtimeCurrentTimeTool:
		now := e.now()
		if e.timezone != nil {
			now = agent.ConfiguredTime(now, e.timezone())
		}
		zone, offsetSeconds := now.Zone()
		return realtimeToolJSON(map[string]any{
			"datetime":           now.Format(time.RFC3339),
			"timezone":           zone,
			"utc_offset_seconds": offsetSeconds,
		})
	case realtimeRecallTool, realtimeSaveMemoryTool, realtimeForgetMemoryTool, realtimeRecallChunksTool, realtimeAudioVolumeTool:
		tool := e.delegated[name]
		if tool == nil {
			return realtimeToolJSON(map[string]any{"error": fmt.Sprintf("%s is unavailable", name)})
		}
		output, err := tool.Call(ctx, arguments)
		if err != nil {
			return realtimeToolJSON(map[string]any{"error": err.Error()})
		}
		return output
	case realtimeEndConversationTool:
		// The session loop owns teardown after the farewell finishes playing.
		return realtimeToolJSON(map[string]any{"status": "ending"})
	case realtimeCreateTaskTool:
		var input struct {
			Task string `json:"task"`
			Kind string `json:"kind"`
		}
		if err := json.Unmarshal([]byte(arguments), &input); err != nil {
			return e.taskChangeError("invalid task arguments")
		}
		kind, err := realtimeTaskKind(input.Kind)
		if err != nil {
			return e.taskChangeError(err.Error())
		}
		if e.tasks == nil {
			return realtimeToolJSON(map[string]any{"error": "background agent is unavailable"})
		}
		// Background work is queued with its complete definition. A GUI task
		// carries none: its worker builds the GUI definition when it runs, from
		// the device connected and the tool catalog at that time.
		request := agenttask.Request{Kind: kind, Prompt: input.Task}
		if kind == agenttask.KindBackground {
			request = e.runtime.BackgroundWorkerRequest(input.Task)
		}
		request.Cause = agenttask.CauseFromContext(ctx)
		return e.taskChangeResult(e.tasks.Submit(request))
	case realtimeUpdateTaskTool, realtimeCancelTaskTool, realtimeQueryTaskTool:
		var input struct {
			TaskID string `json:"task_id"`
			Task   string `json:"task"`
		}
		if err := json.Unmarshal([]byte(arguments), &input); err != nil {
			var fieldErr *json.UnmarshalTypeError
			if e.tasks != nil && errors.As(err, &fieldErr) && fieldErr.Field == "task_id" {
				return e.taskIDError(name, "task_id must be a string")
			}
			if name != realtimeQueryTaskTool {
				return e.taskChangeError("invalid task arguments")
			}
			return realtimeToolJSON(map[string]any{"error": "invalid task arguments"})
		}
		if e.tasks == nil {
			return realtimeToolJSON(map[string]any{"error": "background agent is unavailable"})
		}
		if name == realtimeUpdateTaskTool {
			task, err := e.tasks.UpdateWithCause(input.TaskID, input.Task, agenttask.CauseFromContext(ctx))
			if errors.Is(err, agenttask.ErrTaskNotFound) {
				return e.taskIDError(name, err.Error())
			}
			return e.taskChangeResult(task, err)
		}
		if name == realtimeCancelTaskTool {
			task, notificationCleared, err := e.tasks.Cancel(input.TaskID)
			if errors.Is(err, agenttask.ErrTaskNotFound) {
				return e.taskIDError(name, err.Error())
			}
			if err != nil {
				return e.taskChangeError(err.Error())
			}
			return realtimeToolJSON(map[string]any{
				"status":                       task.Status,
				"pending_notification_cleared": notificationCleared,
				"tasks":                        newRealtimeTaskQuery(e.tasks.Outstanding()).Tasks,
			})
		}
		// No task_id asks for everything outstanding, which is how the foreground
		// checks for work it already started before creating more.
		if strings.TrimSpace(input.TaskID) == "" {
			return e.queryTaskProgress(ctx, e.tasks.Outstanding())
		}
		task, ok := e.tasks.Query(input.TaskID)
		if !ok {
			return e.taskIDError(name, agenttask.ErrTaskNotFound.Error())
		}
		return e.queryTaskProgress(ctx, []agenttask.Task{task})
	case realtimeResponseUserActionTool:
		var input struct {
			TaskID      string `json:"task_id"`
			UserMessage string `json:"user_message"`
			ActionID    string `json:"action_id"`
			Revision    uint64 `json:"goal_revision"`
		}
		if err := json.Unmarshal([]byte(arguments), &input); err != nil {
			return realtimeToolJSON(map[string]any{"error": "invalid task arguments"})
		}
		if e.tasks == nil {
			return realtimeToolJSON(map[string]any{"error": "background agent is unavailable"})
		}
		task, err := e.tasks.ContinueAction(input.TaskID, input.ActionID, input.Revision, input.UserMessage)
		if err != nil {
			return realtimeToolJSON(map[string]any{"error": err.Error()})
		}

		return realtimeToolJSON(newRealtimeTask(task))
	default:
		if tool := e.delegated[name]; tool != nil {
			spec := agent.NewToolSpec(tool)
			input := spec.NormalizeInput(arguments)
			if err := spec.ValidateInput(input); err != nil {
				return realtimeToolJSON(map[string]any{"error": err.Error()})
			}
			output, err := tool.Call(ctx, input)
			if err != nil {
				return realtimeToolJSON(map[string]any{"error": err.Error()})
			}
			return output
		}
		return realtimeToolJSON(map[string]any{"error": fmt.Sprintf("unsupported realtime tool %q", name)})
	}
}

// Keep lookup failures actionable without running progress summaries or
// disclosing a result the user may be trying to cancel.
func (e realtimeVoiceToolExecutor) taskIDError(tool, message string) string {
	var tasks []agenttask.Task
	if tool == realtimeUpdateTaskTool {
		tasks = e.tasks.Updatable()
	} else {
		tasks = e.tasks.Outstanding()
	}
	type candidate struct {
		ID     string           `json:"id"`
		Status agenttask.Status `json:"status"`
		Prompt string           `json:"prompt"`
	}
	candidates := make([]candidate, 0, len(tasks))
	for _, task := range tasks {
		candidates = append(candidates, candidate{
			ID: task.ID, Status: task.Status, Prompt: limitRealtimeTaskField(task.Prompt, 300),
		})
	}
	return realtimeToolJSON(map[string]any{"error": message, "tasks": candidates})
}

type realtimeTaskQuery struct {
	Tasks []realtimeTask `json:"tasks"`
}

func (e realtimeVoiceToolExecutor) taskChangeResult(task agenttask.Task, err error) string {
	if err != nil {
		return e.taskChangeError(err.Error())
	}
	return realtimeToolJSON(struct {
		realtimeTask
		realtimeTaskQuery
	}{newRealtimeTask(task), newRealtimeTaskQuery(e.tasks.Outstanding())})
}

func (e realtimeVoiceToolExecutor) taskChangeError(message string) string {
	result := map[string]any{"error": message}
	if e.tasks != nil {
		result["tasks"] = newRealtimeTaskQuery(e.tasks.Outstanding()).Tasks
	}
	return realtimeToolJSON(result)
}

func (e realtimeVoiceToolExecutor) queryTaskProgress(ctx context.Context, tasks []agenttask.Task) string {
	query := newRealtimeTaskQuery(tasks)
	if e.runtime != nil && len(tasks) > 0 {
		ctx, cancel := context.WithTimeout(ctx, realtimeToolCallTimeout)
		defer cancel()
		var summaries sync.WaitGroup
		for i, task := range tasks {
			summaries.Go(func() {
				summary, available, err := e.runtime.SummarizeWorkerProgress(ctx, task)
				if err != nil {
					query.Tasks[i].SummaryError = "Task progress summary is unavailable."
				} else if available {
					query.Tasks[i].Summary = summary
				}
			})
		}
		summaries.Wait()
	}
	return realtimeToolJSON(query)
}

func newRealtimeTaskQuery(tasks []agenttask.Task) realtimeTaskQuery {
	views := make([]realtimeTask, 0, len(tasks))
	for _, task := range tasks {
		views = append(views, newRealtimeTask(task))
	}
	return realtimeTaskQuery{Tasks: views}
}

// realtimeTask is the task as the foreground model sees it. The worker's kind,
// system prompt and tools are execution details the foreground cannot act on.
type realtimeTask struct {
	ID                string                `json:"id"`
	Prompt            string                `json:"prompt"`
	Status            agenttask.Status      `json:"status"`
	Result            string                `json:"result,omitempty"`
	Summary           string                `json:"summary,omitempty"`
	SummaryError      string                `json:"summary_error,omitempty"`
	Error             string                `json:"error,omitempty"`
	CreatedAt         time.Time             `json:"created_at"`
	UpdatedAt         time.Time             `json:"updated_at"`
	StartedAt         *time.Time            `json:"started_at,omitempty"`
	CompletedAt       *time.Time            `json:"completed_at,omitempty"`
	PendingUserAction *agenttask.UserAction `json:"pending_user_action,omitempty"`
	// ActionGoalRevision identifies the goal a pending action belongs to, so
	// the foreground can answer that action and not a later one.
	ActionGoalRevision uint64 `json:"goal_revision,omitempty"`
}

func newRealtimeTask(task agenttask.Task) realtimeTask {
	view := realtimeTask{
		ID: task.ID, Prompt: task.Prompt, Status: task.Status, Result: task.Result, Error: task.Error,
		CreatedAt: task.CreatedAt, UpdatedAt: task.UpdatedAt, StartedAt: task.StartedAt, CompletedAt: task.CompletedAt,
		PendingUserAction: task.PendingUserAction,
	}
	if task.PendingUserAction != nil && task.PendingUserAction.ID != "" {
		view.ActionGoalRevision = task.GoalRevision
	}
	return view
}

func realtimeToolJSON(value any) string {
	encoded, err := json.Marshal(value)
	if err != nil {
		return `{"error":"failed to encode tool result"}`
	}
	return string(encoded)
}

func startRealtimeToolCall(ctx context.Context, executor realtimeVoiceToolExecutor, call realtimevoice.Event, results chan<- realtimeToolResult, done func()) {
	go func() {
		defer done()
		callCtx, cancel := context.WithTimeout(ctx, realtimeToolCallTimeout)
		defer cancel()
		result := executor.result(callCtx, call)
		select {
		case results <- result:
		case <-ctx.Done():
		}
	}()
}

// realtimeToolCallStarter is a test seam for holding a foreground tool in
// flight while the real session loop processes an interruption.
var realtimeToolCallStarter = startRealtimeToolCall

func startRealtimeSuppressedToolCall(ctx context.Context, call realtimevoice.Event, results chan<- realtimeToolResult) {
	go func() {
		result := realtimeToolResult{
			call:    call,
			output:  `{"error":"tools are disabled while delivering a voice notification"}`,
			isError: true,
		}
		select {
		case results <- result:
		case <-ctx.Done():
		}
	}()
}

// announceRealtimeSessionFailure speaks a spoken-language description of a
// failed Realtime session through the standalone speech path. The failed
// session cannot voice its own error, so without this the user hears nothing.
func announceRealtimeSessionFailure(ctx context.Context, server *agent.Server, sessionErr error) bool {
	if server == nil || sessionErr == nil {
		return false
	}
	// Cancellation is a local teardown, not a failure worth announcing.
	if errors.Is(sessionErr, context.Canceled) {
		return false
	}
	failure := agent.TurnFailureFromError(sessionErr)
	if failure == nil {
		return false
	}
	if ctx == nil {
		ctx = context.Background()
	}
	announceCtx, cancel := context.WithTimeout(ctx, realtimeToolCallTimeout)
	defer cancel()
	clipPlayed, err := server.SpeakTurnFailure(announceCtx, failure)
	if err == nil {
		return clipPlayed
	}
	if clipPlayed {
		logging.Warnf("agent", "realtime", "session failure announced with prerecorded clip: %v", err)
		return true
	}
	if !errors.Is(err, context.Canceled) {
		logging.Errorf("agent", "realtime", "could not announce session failure: %v", err)
	}
	return false
}

// deliverPendingVoiceNotification speaks one pending notification through the
// standalone TTS path. It reports whether the prerecorded TTS-unavailable clip
// played in place of the notification text, which leaves the notification
// pending for a later speech path.
func deliverPendingVoiceNotification(ctx context.Context, runtime *agent.Runtime, allowFallbackClip bool, speaker func(context.Context, string, bool) (bool, error)) bool {
	if runtime == nil || speaker == nil {
		return false
	}
	if ctx == nil {
		ctx = context.Background()
	}
	prepared := runtime.PrepareVoiceNotification(ctx)
	if prepared.DeliveryToken == "" || strings.TrimSpace(prepared.Text) == "" {
		return false
	}
	speakCtx, cancel := context.WithTimeout(ctx, realtimeToolCallTimeout)
	defer cancel()
	clipPlayed, err := speaker(speakCtx, prepared.Text, allowFallbackClip)
	runtime.ReportSpokenTextDelivery(prepared.DeliveryToken, err)
	if err != nil {
		if clipPlayed {
			logging.Warnf("agent", "voice_notification", "standalone TTS unavailable, played prerecorded clip; notification stays pending: %v", err)
		} else {
			logging.Errorf("agent", "voice_notification", "standalone TTS fallback failed: %v", err)
		}
	}
	return clipPlayed
}

func realtimePlaybackOutputFormat(cfg agent.Config) agent.AudioFormat {
	return agent.AudioFormat{
		SampleRate: uint32(cfg.Audio.SampleRateOrDefault()),
		Channels:   uint32(cfg.Audio.ChannelsOrDefault()),
		BitWidth:   uint32(cfg.Audio.BitWidthOrDefault()),
	}
}

func realtimeAgentAudioFormat(format realtimevoice.AudioFormat) agent.AudioFormat {
	return agent.AudioFormat{SampleRate: uint32(format.SampleRate), Channels: uint32(format.Channels), BitWidth: uint32(format.BitDepth)}
}

func realtimeVoiceDeviceFormat(cfg agent.Config) realtimevoice.AudioFormat {
	return realtimevoice.AudioFormat{
		Encoding:   "pcm_s16le",
		SampleRate: int(cfg.Audio.SampleRateOrDefault()),
		Channels:   int(cfg.Audio.ChannelsOrDefault()),
		BitDepth:   int(cfg.Audio.BitWidthOrDefault()),
	}
}

// realtimeVoicePlaybackDeviceFormat chooses the PCM rate the managed session
// exposes to audio_service.
//
// For most providers SampleRate stays unset so the session follows the
// provider-native rate and audio_service/AO owns conversion (notably Qwen's
// 24 kHz→16 kHz path, which keeps Go userspace resampling off the hot path).
//
// Moss Live is native 48 kHz. Pushing that PCM through audio_service and
// relying on AO 48→16 underruns on current boards, so keep the board capture
// rate here and let the managed session resample 48→16 in userspace — the path
// that previously played smoothly.
func realtimeVoicePlaybackDeviceFormat(cfg agent.Config) realtimevoice.AudioFormat {
	format := realtimeVoiceDeviceFormat(cfg)
	if realtimeProviderType(cfg) == realtimevoice.ProviderMoss {
		return format
	}
	format.SampleRate = 0
	return format
}

func realtimeProviderAudioFormat(format realtimevoice.AudioFormat, legacyRate, defaultRate int) agent.AudioFormat {
	return realtimeAgentAudioFormat(format.OrDefault(positiveRate(legacyRate, defaultRate)))
}

func positiveRate(primary, fallback int) int {
	if primary > 0 {
		return primary
	}
	return fallback
}

func runRealtimeSession(cfg agent.Config, sigChan chan os.Signal, runtime *agent.Runtime, tasks *agenttask.Manager, chatBridges ...*realtimeChatBridge) error {
	return runRealtimeSessionWithSink(cfg, sigChan, runtime, tasks, nil, nil, chatBridges...)
}

func runRealtimeSessionWithRegistry(cfg agent.Config, sigChan chan os.Signal, runtime *agent.Runtime, tasks *agenttask.Manager, registry *realtimevoice.ProviderRegistry, chatBridges ...*realtimeChatBridge) (returnErr error) {
	return runRealtimeSessionWithRegistryAndSink(cfg, sigChan, runtime, tasks, registry, nil, realtimeResponseIdleTimeout, nil, chatBridges...)
}

func runRealtimeSessionWithSink(cfg agent.Config, sigChan chan os.Signal, runtime *agent.Runtime, tasks *agenttask.Manager, sink streamcontract.EventSink, voice *agent.RealtimeVoiceSession, chatBridges ...*realtimeChatBridge) error {
	return runRealtimeSessionWithRegistryAndSink(cfg, sigChan, runtime, tasks, realtimevoice.DefaultProviderRegistry(), sink, realtimeResponseIdleTimeout, voice, chatBridges...)
}

// realtimeSessionRunner runs one realtime session for the wakeup loop. Tests
// replace it to drive the loop without a provider or audio devices.
var realtimeSessionRunner = runRealtimeSessionWithSink

// realtimeBeforeClaim runs as the loop starts handling an activation, before
// it claims a session. Tests use it to land events in that gap.
var realtimeBeforeClaim = func() {}

func runRealtimeSessionWithIdleTimeout(cfg agent.Config, sigChan chan os.Signal, runtime *agent.Runtime, tasks *agenttask.Manager, registry *realtimevoice.ProviderRegistry, idleTimeout time.Duration, chatBridges ...*realtimeChatBridge) (returnErr error) {
	return runRealtimeSessionWithRegistryAndSink(cfg, sigChan, runtime, tasks, registry, nil, idleTimeout, nil, chatBridges...)
}

// runRealtimeSessionWithRegistryAndSink runs one provider session of a
// realtime conversation. voice carries the conversation's audio endpoint and
// its Web UI controls; nil uses the device audio without controls.
func runRealtimeSessionWithRegistryAndSink(cfg agent.Config, sigChan chan os.Signal, runtime *agent.Runtime, tasks *agenttask.Manager, registry *realtimevoice.ProviderRegistry, sink streamcontract.EventSink, idleTimeout time.Duration, voice *agent.RealtimeVoiceSession, chatBridges ...*realtimeChatBridge) (returnErr error) {
	var chatBridge *realtimeChatBridge
	if len(chatBridges) > 0 {
		chatBridge = chatBridges[0]
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if stop := voice.StopRequested(); stop != nil {
		// A stop from the Web UI also covers the time before the session
		// loop starts: it cancels the provider connection instead of letting
		// it finish and then opening the microphone. Whatever that
		// cancellation interrupts is not a failure: the conversation ended
		// because someone asked it to.
		defer func() {
			if voice.Stopped() && !errors.Is(returnErr, errRealtimeShutdown) {
				returnErr = nil
			}
		}()
		go func() {
			select {
			case <-stop:
				cancel()
			case <-ctx.Done():
			}
		}()
	}
	// A text session, started by a typed chat request alone, opens no
	// microphone or speaker and asks the provider for text replies.
	textOnly := cfg.Benchmark.RealtimeText || voice.Route() == agent.RealtimeAudioRouteText
	sessionConfig, toolExecutor := realtimeSessionSetup(cfg, runtime, tasks, textOnly)
	var foregroundToolCalls sync.WaitGroup
	if runtime != nil {
		runtime.MemoryTaskStarted()
		defer runtime.MemoryTaskFinished()
		sessionDone := make(chan struct{})
		unregisterReset, err := runtime.RegisterUserContextResetHook(func(clearCtx context.Context) error {
			cancel()
			select {
			case <-sessionDone:
				return nil
			case <-clearCtx.Done():
				return clearCtx.Err()
			}
		})
		if err != nil {
			return err
		}
		defer func() {
			// Tools canceled during an earlier response can still be finishing writes.
			cancel()
			foregroundToolCalls.Wait()
			close(sessionDone)
			unregisterReset()
		}()
		if err := runtime.PrepareUserContext(sessionConfig.Instructions); err != nil {
			return err
		}
	}
	userContext, err := agent.InitializeContextManager(
		sessionConfig.Instructions,
		agentpath.UserContextManagerSessionFolder(cfg.ConfigDir),
		nil,
	)
	if err != nil {
		return fmt.Errorf("initialize realtime user context: %w", err)
	}
	if err := agent.SyncUserProfileSection(userContext, sessionConfig.Instructions); err != nil {
		logging.Warnf("agent", "realtime", "Refresh user profile in realtime user context failed: %v", err)
	}
	// The opening time goes only to the provider. The stored user context
	// keeps the stable instructions: a time in them would differ every
	// session and rewrite the stored system message each time.
	// The realtime model gets no <state> block, so it learns the phone's
	// connected apps and time zone here; dates follow the phone's zone.
	var bridge *agent.PhoneBridge
	if runtime != nil {
		bridge = runtime.PhoneBridge()
	}
	sessionTimezone := realtimeSessionTimezone(cfg, bridge)
	phoneSummary := bridge.CompanionAppSummary()
	sessionConfig.Instructions = realtimeInstructionsWithSessionTime(sessionConfig.Instructions, time.Now(), sessionTimezone)
	if phoneSummary != "" {
		sessionConfig.Instructions += "\n\n" + phoneSummary
	}

	providerName := realtimeProviderType(cfg)
	logging.Infof("agent", "realtime", "Connecting: provider=%s model=%s region=%s workspace_configured=%t endpoint_override=%t",
		providerName, cfg.VoiceModel.Model, cfg.VoiceModel.Region, cfg.VoiceModel.WorkspaceID != "", cfg.VoiceModel.Endpoint != "")
	connectCtx, connectCancel := context.WithTimeout(ctx, realtimeConnectTimeout)
	session, err := registry.Open(connectCtx, providerName, realtimevoice.ProviderConfig{Endpoint: cfg.VoiceModel.Endpoint, BaseURL: cfg.VoiceModel.BaseURL, AgentID: cfg.VoiceModel.AgentID, UpstreamProvider: cfg.VoiceModel.UpstreamProvider, WorkspaceID: cfg.VoiceModel.WorkspaceID, Region: cfg.VoiceModel.Region, AuthMode: cfg.VoiceModel.AuthMode, ProjectID: cfg.VoiceModel.ProjectID, Location: cfg.VoiceModel.Location, RealtimeProtocol: cfg.VoiceModel.RealtimeProtocol}, sessionConfig, realtimevoice.DeviceMediaConfig{Input: realtimeVoiceDeviceFormat(cfg), Output: realtimeVoicePlaybackDeviceFormat(cfg)})
	connectCancel()
	if voice.Stopped() {
		if err == nil {
			_ = session.Close()
		}
		logging.Infof("agent", "realtime", "Conversation ended while connecting, returning to standby")
		return nil
	}
	if err != nil {
		return markRealtimeProviderFailure(fmt.Errorf("connect realtime voice model: %w", err))
	}
	defer session.Close()
	voice.MarkReady()
	info := session.Info()
	semanticEmitter := newRealtimeSemanticEmitter(sink)
	if semanticEmitter != nil && runtime != nil && runtime.WorkerTasks() != nil {
		semanticEmitter.conversationID, _ = runtime.UserAgentStreamIdentity()
		semanticEmitter.sessionEpoch = runtime.NextUserAgentEngineEpoch()
	}
	if semanticEmitter != nil {
		// Open returns only after the managed session has negotiated its media
		// contract, so publish readiness even for providers that do not expose a
		// separate ready frame on their event channel.
		semanticEmitter.emit(realtimevoice.Event{Kind: realtimevoice.EventReady, SessionID: info.ID})
	}
	defer func() {
		if semanticEmitter != nil {
			semanticEmitter.emit(realtimevoice.Event{Kind: realtimevoice.EventClosed})
		}
	}()
	turnCommitter := session.TurnCommitter
	responseInterrupter := session.ResponseInterrupter
	canInterrupt := responseInterrupter != nil
	toolResultSender := session.ToolResultSender
	canSendToolResult := toolResultSender != nil
	// Only a model on the image-input list gets images; others get a
	// placeholder in their place.
	var imageToolResultSender realtimevoice.ImageToolResultSender
	if realtimevoice.SupportsImageInput(providerName, cfg.VoiceModel.Model) {
		imageToolResultSender = session.ImageToolResultSender
	}
	imageInput := imageToolResultSender != nil
	responseContinuer := session.ResponseContinuer
	textSession := session.TextSession
	supportsText := textSession != nil
	notificationSender := session.NotificationSender
	taskReporter, _ := notificationSender.(realtimevoice.NotificationSession)
	commentary, _ := notificationSender.(realtimevoice.CommentarySender)
	directSpeech := notificationSender != nil && taskReporter == nil && commentary == nil
	if contextReplayer := session.ContextReplayer; contextReplayer != nil {
		if err := replayRealtimeContext(ctx, contextReplayer, userContext, tasks, imageInput, time.Now(), sessionTimezone); err != nil {
			return markRealtimeProviderFailure(fmt.Errorf("restore realtime user context: %w", err))
		}
	}
	if textOnly && !supportsText {
		// Checked before the chat bridge opens, so the waiting request is
		// failed with this reason.
		return fmt.Errorf("realtime provider %s does not support text injection", providerName)
	}
	logging.Infof("agent", "realtime", "Session ready: id=%s input_rate=%d output_rate=%d provider_input_rate=%d provider_output_rate=%d text_input=%t", info.ID, info.InputSampleRate, info.OutputSampleRate, info.ProviderInputAudioFormat.SampleRate, info.ProviderOutputAudioFormat.SampleRate, supportsText)
	if chatBridge != nil {
		chatBridge.activate()
		defer func() {
			chatBridge.deactivate()
			if shouldFailQueuedRealtimeChat(returnErr) {
				chatBridge.failQueued("realtime voice session ended")
			}
		}()
	}

	chunks := make(chan []byte, 8)
	readErrs := make(chan error, 1)
	playbackAudio := realtimePlaybackAudioAdapter{}
	if cfg.Benchmark.RealtimeText {
		if !supportsText || !canSendToolResult {
			return fmt.Errorf("realtime provider %s lacks text or tool-result support", providerName)
		}
		playbackAudio.backend = &silentRealtimePlayback{}
	} else if textOnly {
		playbackAudio.backend = &silentRealtimePlayback{}
	} else {
		audioIO := voice.Audio()
		if audioIO == nil {
			audioIO = agent.NewDeviceRealtimeAudioIO(cfg)
		}
		recordingAudio := audioIO.Recording()
		playbackAudio.backend = audioIO.Playback()
		// Finish the cue before starting provider audio, so its VAD does not
		// hear our own speaker and its playback does not cut the cue short.
		if err := voice.PlayWakeupPrompt(ctx); err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			logging.Warnf("agent", "audio", "Wakeup prompt failed: %v", err)
		}
		inputFormat := realtimeAgentAudioFormat(info.InputFormatOrDefault(16000))
		recording, err := recordingAudio.StartRecording(inputFormat)
		if err != nil {
			return fmt.Errorf("start realtime recording: %w", err)
		}
		defer func() { _ = recordingAudio.StopRecording(recording.SessionID) }()
		go streamRealtimeAudio(ctx, recordingAudio, recording.SessionID, chunks, readErrs)
	}

	// Play at the negotiated device output rate. With an unset configured
	// playback rate above, that matches the provider native rate; audio_service
	// owns any hardware-rate conversion.
	outputFormat := realtimeAgentAudioFormat(info.OutputFormatOrDefault(int(cfg.Audio.SampleRateOrDefault())))
	if outputFormat.SampleRate == 0 {
		outputFormat = realtimePlaybackOutputFormat(cfg)
	}
	providerOutputRate := info.ProviderOutputAudioFormat.SampleRate
	if providerOutputRate <= 0 {
		providerOutputRate = int(outputFormat.SampleRate)
	}
	logging.Infof("agent", "realtime", "Playback format: source=pcm/%d/%d/%d target=pcm/%d/%d/%d resample=%t",
		providerOutputRate,
		outputFormat.Channels,
		outputFormat.BitWidth,
		outputFormat.SampleRate,
		outputFormat.Channels,
		outputFormat.BitWidth,
		providerOutputRate != int(outputFormat.SampleRate),
	)
	playback := realtimePlaybackState{finalizeResponses: voice.Route() == agent.RealtimeAudioRouteDevice && cfg.AudioBackendOrDefault() == agent.AudioBackendLocal}
	if err := playback.open(playbackAudio, outputFormat); err != nil {
		return fmt.Errorf("open realtime playback: %w", err)
	}
	if !textOnly {
		logging.Infof("agent", "realtime", "Speaker opened: session_id=%d", playback.session.SessionID)
	}
	defer func() { _ = playback.stop(playbackAudio) }()
	playbackKeepAlive := time.NewTicker(realtimePlaybackKeepAlive)
	defer playbackKeepAlive.Stop()
	var clientTurnEndpoint *realtimeClientTurnEndpoint
	var clientTurnCommitTimer *time.Timer
	var clientTurnCommitTimerCh <-chan time.Time
	if info.Capabilities.ClientSideTurnDetection {
		clientTurnEndpoint = newRealtimeClientTurnEndpoint(cfg.VoiceModel.TurnDetectionSilenceMs)
	}
	// Gemini Live and other providers may run server VAD without reporting the
	// input speech boundaries. Keep a local energy gate for task admission so a
	// background update cannot be injected in the gap before the first transcript
	// arrives. This gate does not send provider commit events unless the provider
	// explicitly requires client-side endpointing.
	admissionTurnEndpoint := clientTurnEndpoint
	if admissionTurnEndpoint == nil && !info.Capabilities.EmitsSpeechEvents {
		admissionTurnEndpoint = newRealtimeClientTurnEndpoint(cfg.VoiceModel.TurnDetectionSilenceMs)
	}
	stopClientTurnCommitTimer := func() {
		if clientTurnCommitTimer == nil {
			clientTurnCommitTimerCh = nil
			return
		}
		if !clientTurnCommitTimer.Stop() {
			select {
			case <-clientTurnCommitTimer.C:
			default:
			}
		}
		clientTurnCommitTimerCh = nil
	}
	defer stopClientTurnCommitTimer()
	armClientTurnCommitTimer := func() {
		if clientTurnEndpoint == nil || !clientTurnEndpoint.speechActive {
			return
		}
		delay := clientTurnEndpoint.silenceDuration
		if !clientTurnEndpoint.lastSpeechAt.IsZero() {
			delay = clientTurnEndpoint.silenceDuration - time.Since(clientTurnEndpoint.lastSpeechAt)
			if delay < 0 {
				delay = 0
			}
		}
		if clientTurnCommitTimer == nil {
			clientTurnCommitTimer = time.NewTimer(delay)
		} else {
			if !clientTurnCommitTimer.Stop() {
				select {
				case <-clientTurnCommitTimer.C:
				default:
				}
			}
			clientTurnCommitTimer.Reset(delay)
		}
		clientTurnCommitTimerCh = clientTurnCommitTimer.C
	}
	commitClientTurn := func() error {
		if clientTurnEndpoint == nil || !clientTurnEndpoint.speechActive {
			return nil
		}
		stopClientTurnCommitTimer()
		if err := turnCommitter.Commit(ctx); err != nil {
			return markRealtimeProviderFailure(fmt.Errorf("commit realtime input turn: %w", err))
		}
		clientTurnEndpoint.Reset()
		return nil
	}
	firstAudioChunk := true
	var activeChat *realtimeChatCommand
	var queuedChat *realtimeChatCommand
	var emptyTurn realtimeEmptyTurnGuard
	cancelPending := false
	var cancelAckTimer *time.Timer
	var cancelAckDeadline <-chan time.Time
	stopCancelAckTimer := func() {
		if cancelAckTimer != nil {
			if !cancelAckTimer.Stop() {
				select {
				case <-cancelAckTimer.C:
				default:
				}
			}
		}
		cancelAckDeadline = nil
	}
	defer stopCancelAckTimer()
	startCancelAckTimer := func() {
		provider := session.InterruptionAckTimeoutProvider
		if provider == nil {
			return
		}
		timeout := provider.InterruptionAckTimeout()
		if timeout <= 0 {
			return
		}
		stopCancelAckTimer()
		if cancelAckTimer == nil {
			cancelAckTimer = time.NewTimer(timeout)
		} else {
			cancelAckTimer.Reset(timeout)
		}
		cancelAckDeadline = cancelAckTimer.C
	}
	defer func() {
		failActiveRealtimeChat(activeChat, returnErr)
		failActiveRealtimeChat(queuedChat, returnErr)
	}()
	var chatMode string
	var chatText strings.Builder
	var chatTranscript strings.Builder
	var responseText strings.Builder
	var responseTranscript strings.Builder
	assistantPersisted := false
	var realtimeResponseUsage messages.Usage
	hasRealtimeResponseUsage := false
	turnState := realtimeTurnState{speechStopExpectsResponse: info.Capabilities.SpeechStopExpectsResponse}
	watchdog := realtimeResponseWatchdog{timeout: idleTimeout}
	defer watchdog.stop()
	type foregroundTool struct {
		call     realtimevoice.Event
		turnID   string
		inputSeq uint64
		record   bool
		cancel   context.CancelFunc
	}
	foregroundTools := make(map[string]foregroundTool)
	cancelToolCall := func(tool foregroundTool) {
		tool.cancel()
		delete(foregroundTools, tool.call.CallID)
		if info.Capabilities.ToolsSurviveInterruption {
			semanticEmitter.emitToolResult(tool.call, tool.turnID, `{"error":"Tool call cancelled"}`, true)
		}
	}
	stopResponseTools := func(responseID string, bargeIn bool) {
		for id, tool := range foregroundTools {
			if responseID != "" && tool.call.ResponseID != responseID {
				continue
			}
			// Speech supersedes the farewell, but not work already dispatched.
			if bargeIn && info.Capabilities.ToolsSurviveInterruption && tool.call.Name != realtimeEndConversationTool {
				logging.Infof("agent", "realtime", "Tool continues after barge-in: response_id=%s call_id=%s", responseID, id)
				continue
			}
			cancelToolCall(tool)
		}
	}
	cancelForegroundTools := func(responseID string) { stopResponseTools(responseID, false) }
	defer cancelForegroundTools("")
	requestResponse := func() {
		// Explicit CreateResponse paths share the current input-turn sequence.
		// Clear the empty/exit arm so chat, task updates, notifications, and
		// tool continuations are not canceled; delayed empty transcripts are
		// still scoped by turn id at response.created / cancel time.
		emptyTurn.clear()
		if semanticEmitter != nil {
			semanticEmitter.nextResponseEpoch()
		}
		turnState.responseRequested()
		watchdog.progress()
	}
	defer func() {
		logging.Infof("agent", "realtime", "Session released: active_request_id=%s response_id=%s occupied_ms=%d error=%v",
			realtimeChatRequestID(activeChat), turnState.responseID, watchdog.age().Milliseconds(), returnErr)
	}()
	voiceNotificationTicker := time.NewTicker(realtimeNotificationPoll)
	defer voiceNotificationTicker.Stop()
	activeNotificationToken := ""
	activeNotificationResponseID := ""
	activeNotificationAudioWritten := false
	activeNotificationSilenced := false
	responseSuppressed := false
	suppressedNotificationResponsePending := false
	suppressedNotificationResponseIDs := make(map[string]struct{})
	var notificationDrainDone <-chan error
	var notificationDrainCancel context.CancelFunc
	finishNotification := func(err error) {
		if notificationDrainCancel != nil {
			notificationDrainCancel()
			notificationDrainCancel = nil
		}
		notificationDrainDone = nil
		if activeNotificationToken != "" && runtime != nil {
			runtime.ReportSpokenTextDelivery(activeNotificationToken, err)
		}
		activeNotificationToken = ""
		activeNotificationResponseID = ""
		activeNotificationAudioWritten = false
		activeNotificationSilenced = false
	}
	// deferredAssistantFinal holds the reply's final transcript until the
	// response ends and the reply is saved. Providers send it while the audio
	// still plays; clients that saw it would reload a history that lacks the
	// reply and drop the bubble until it is saved.
	var deferredAssistantFinal *realtimevoice.Event
	var responseUpdateIDs []string
	var pendingResponseUpdateIDs []string
	// responseDiscarded marks a response the session cancelled by policy, such
	// as an answer to noise. Unlike one the user interrupted, it is not saved.
	responseDiscarded := false
	interruptedSuffix := realtimeInterruptedReplySuffix(cfg.LocaleOrDefault())
	// turnTouchedTaskIDs are create/cancel/update targets from one mutate input
	// turn. The result gate only drops freeform on that same turn (including
	// tool continuations and providers that keep one response active across a
	// tool result). A later user turn may chitchat while the worker runs.
	var turnTouchedTaskIDs []string
	// outcomeSuppressLatched drops freeform after a mutate tool result is
	// accepted for outcomeSuppressInputSeq, until a new user input turn or
	// touched work goes terminal.
	var outcomeSuppressLatched bool
	var outcomeSuppressInputSeq uint64
	// outcomeSuppressHistoryResponseID is the mutate-bearing response that may
	// still deliver a delayed final-transcript ack after the latch. Empty with
	// outcomeSuppressHistoryAnonymous means an anonymous in-flight response.
	var outcomeSuppressHistoryResponseID string
	var outcomeSuppressHistoryAnonymous bool
	// outcomeSuppressSawPostLatchOutput is set when gated egress drops
	// delta/audio for that history response. A later final is then tainted.
	var outcomeSuppressSawPostLatchOutput bool
	clearOutcomeSuppressHistory := func() {
		outcomeSuppressHistoryResponseID = ""
		outcomeSuppressHistoryAnonymous = false
		outcomeSuppressSawPostLatchOutput = false
	}
	notePostLatchSuppressedOutput := func(responseID string) {
		if !outcomeSuppressLatched || outcomeSuppressSawPostLatchOutput {
			return
		}
		if realtimeGatedFinalMayBePreLatchAck(responseID, outcomeSuppressHistoryResponseID, outcomeSuppressHistoryAnonymous) {
			outcomeSuppressSawPostLatchOutput = true
		}
	}
	taskQuery := func(id string) (agenttask.Task, bool) {
		if tasks == nil {
			return agenttask.Task{}, false
		}
		return tasks.Query(id)
	}
	pruneTouchedTasks := func() {
		turnTouchedTaskIDs = realtimePruneTouchedTaskIDs(turnTouchedTaskIDs, taskQuery)
		if len(turnTouchedTaskIDs) == 0 {
			outcomeSuppressLatched = false
			clearOutcomeSuppressHistory()
		}
	}
	noteTouchedTaskID := func(id string, inputSeq uint64) {
		id = strings.TrimSpace(id)
		// Keep the record on the turn that issued the tool call, including while
		// a short barge-in temporarily bumps the sequence (may still be
		// turn_invalid). Reject mutates once a newer chat/accepted speech turn
		// has moved the sequence past that tool.
		if id == "" || !realtimeMutateResultMatchesInputTurn(inputSeq, turnState.inputTurnSequence, turnState.inputSpeechActive) {
			return
		}
		if inputSeq != outcomeSuppressInputSeq {
			// First mutate on this input turn replaces any leftover IDs from an
			// earlier turn so an unfinished prior task cannot silence this turn.
			turnTouchedTaskIDs = nil
			outcomeSuppressLatched = false
			clearOutcomeSuppressHistory()
			outcomeSuppressInputSeq = inputSeq
		}
		pruneTouchedTasks()
		if slices.Contains(turnTouchedTaskIDs, id) {
			return
		}
		turnTouchedTaskIDs = append(turnTouchedTaskIDs, id)
	}
	touchedTasksUnfinished := func() bool {
		pruneTouchedTasks()
		return realtimeShouldSuppressUnverifiedOutcome(realtimeResolveTouchedTasks(turnTouchedTaskIDs, taskQuery))
	}
	armOutcomeSuppress := func(inputSeq uint64, responseID string) {
		if !realtimeMutateResultMatchesInputTurn(inputSeq, turnState.inputTurnSequence, turnState.inputSpeechActive) {
			return
		}
		if !touchedTasksUnfinished() {
			outcomeSuppressLatched = false
			clearOutcomeSuppressHistory()
			return
		}
		outcomeSuppressInputSeq = inputSeq
		// Further mutates on the same turn keep the existing latch so a
		// continuation cannot briefly reopen freeform.
		if outcomeSuppressLatched {
			return
		}
		// Latch as soon as the mutate tool result is ready. Providers that
		// continue inside the same active response (e.g. Gemini) would otherwise
		// keep emitting unverified "done" claims until a terminal event.
		// Speech already buffered before this point (acceptance acks) stays.
		responseID = strings.TrimSpace(responseID)
		if responseID == "" {
			responseID = strings.TrimSpace(turnState.responseID)
		}
		outcomeSuppressHistoryResponseID = responseID
		outcomeSuppressHistoryAnonymous = responseID == "" && (turnState.responseActive || turnState.responseTerminalPending)
		outcomeSuppressSawPostLatchOutput = false
		outcomeSuppressLatched = true
		logging.Infof("agent", "realtime", "Result gate active: dropping later freeform for unfinished touched tasks ids=%v", turnTouchedTaskIDs)
	}
	restoreOutcomeSuppressAfterInvalidTurn := func() {
		// turn_invalid rolled the sequence back onto the mutate turn; re-arm if
		// that turn still has unfinished touched work.
		if outcomeSuppressInputSeq == 0 || outcomeSuppressInputSeq != turnState.inputTurnSequence {
			return
		}
		if !touchedTasksUnfinished() {
			outcomeSuppressLatched = false
			clearOutcomeSuppressHistory()
			return
		}
		outcomeSuppressLatched = true
	}
	// suppressUnverifiedOutcomeSpeech drops freeform on the mutate input turn
	// after the mutate tool result is accepted. New user speech/chat is not
	// silenced while the worker runs. Task-update and notification speech stay
	// audible. Streaming already omits post-latch deltas; saveAssistantReply
	// still persists any pre-latch acknowledgment left in the buffers.
	suppressUnverifiedOutcomeSpeech := func() bool {
		if activeNotificationToken != "" || len(responseUpdateIDs) > 0 || len(pendingResponseUpdateIDs) > 0 {
			return false
		}
		if !outcomeSuppressLatched {
			return false
		}
		// Later user turns may chitchat; do not hold the latch across them.
		if turnState.inputTurnSequence != outcomeSuppressInputSeq {
			return false
		}
		if !touchedTasksUnfinished() {
			outcomeSuppressLatched = false
			clearOutcomeSuppressHistory()
			return false
		}
		return true
	}
	// saveAssistantReply stores the current response's text once. An
	// interrupted reply is kept, marked as such, so the user still sees what
	// was said and the model knows it was cut off.
	saveAssistantReply := func(interrupted bool) error {
		if assistantPersisted {
			return nil
		}
		text := strings.TrimSpace(responseText.String())
		if text == "" {
			text = strings.TrimSpace(responseTranscript.String())
		}
		if text == "" {
			return nil
		}
		if interrupted {
			text += interruptedSuffix
		}
		// Post-latch freeform is omitted at the streaming egress, so buffers here
		// are the pre-latch acknowledgment (if any). Always persist that text.
		var usage *messages.Usage
		if hasRealtimeResponseUsage {
			usageCopy := realtimeResponseUsage
			usage = &usageCopy
		}
		if err := appendRealtimeAssistantMessage(userContext, text, usage); err != nil {
			return fmt.Errorf("persist realtime assistant response: %w", err)
		}
		assistantPersisted = true
		// The usage belongs to the saved reply; a continuation reports its own.
		realtimeResponseUsage = messages.Usage{}
		hasRealtimeResponseUsage = false
		return nil
	}
	// saveCutOffReply keeps a reply whose terminal event will not be handled,
	// because the session ends or the response loses its ownership first.
	saveCutOffReply := func(reason string) {
		suppressed := responseSuppressed || suppressedNotificationResponsePending ||
			hasSuppressedNotificationResponse(suppressedNotificationResponseIDs, turnState.responseID)
		if (turnState.responseActive || turnState.responseTerminalPending) && !responseDiscarded && !suppressed && activeNotificationToken == "" {
			if err := saveAssistantReply(true); err != nil {
				logging.Warnf("agent", "realtime", "Save interrupted reply %s failed: %v", reason, err)
			}
		}
	}
	defer finishNotification(context.Canceled)
	defer saveCutOffReply("at session end")
	var sleep realtimeSleepState
	defer sleep.stopDrain()
	collaboration, _ := sink.(*agent.CollaborationRecorder)
	var responseRequestID string
	var pendingResponseRequestID string
	currentTurnID := ""
	recordForeground := func(kind streamcontract.EventKind, payload any, taskID string, meta *streamcontract.Collaboration) {
		if collaboration != nil {
			collaboration.Record(kind, "foreground", taskID, currentTurnID, payload, meta)
		}
	}
	toolResults := make(chan realtimeToolResult, 16)
	toolTracker := newRealtimeToolTracker()
	var taskBatch realtimeTaskBatch
	defer taskBatch.close()
	delivery := newRealtimeTaskEvents(tasks)
	if chatBridge != nil && chatBridge.delivery != nil {
		delivery = chatBridge.delivery
	}
	deliveryChanged := delivery.initialSignal()
	var deliveryRetry <-chan time.Time
	if deliveryChanged != nil {
		ticker := time.NewTicker(realtimeTaskResultDebounce)
		defer ticker.Stop()
		deliveryRetry = ticker.C
	}
	// spokenTaskUpdates were sent to the provider and wait until the user has
	// heard the response that tells them. Sending an update is not delivery:
	// the user may speak over it, or it may never play.
	var spokenTaskUpdates []agenttask.Task
	// Direct synthesis has no assistant text stream. Keep the spoken report
	// for local history, separately from the private task notice.
	var spokenTaskText string
	// unheardTaskUpdates marks updates sent before but not heard in full, and
	// how to bring each one back. The model's earlier reply to them reads as
	// complete in its own context, so without a mark it would treat them as
	// told.
	unheardTaskUpdates := make(map[string]realtimeRetelling)
	// spokenTaskUpdatesAudible is set once the response telling
	// spokenTaskUpdates has played any speech. Speech before that cuts off
	// nothing the user heard.
	spokenTaskUpdatesAudible := false
	// spokenTaskUpdatesSilenced is set when any speech of that response was
	// muted, even if the speaker is unmuted before playback ends, or dropped
	// by an interruption the provider then rejected as a turn.
	spokenTaskUpdatesSilenced := false
	// spokenTaskUpdatesAudioBytes is the speech of that response, so the wait
	// for playback covers all of it, however long it is.
	var spokenTaskUpdatesAudioBytes int64
	// failedTellings counts tellings of each update that failed for a reason
	// other than the user speaking or a mute.
	failedTellings := make(map[string]int)
	// interruptions counts how far each result has stepped down: one step for
	// each time it was spoken over, and one more when the words did not
	// clearly want it. Step 0 tells it again, step 1 only asks, and further
	// steps drop it.
	interruptions := make(map[string]int)
	// taskDrainDone reports when the speech of a task-update response has
	// finished playing. The provider ends a response once it has generated the
	// audio, well before the user has heard it.
	var taskDrainDone <-chan error
	var taskDrainCancel context.CancelFunc
	var taskDrainStarted time.Time
	// Commentary can be accepted silently. Reserve the next unsolicited
	// response briefly, without starting the response watchdog or preventing
	// the user from taking a turn.
	var commentaryWait <-chan time.Time
	commentaryPaused := false
	awaitAnnouncement := func() {
		if commentary != nil {
			commentaryWait = time.After(realtimeCommentaryWait)
			return
		}
		requestResponse()
	}
	currentAdmission := func() realtimeSessionAdmissionState {
		return realtimeSessionAdmissionState{
			activeChat:           activeChat != nil,
			queuedChat:           queuedChat != nil,
			responseActive:       turnState.responseActive,
			turnBlocked:          !turnState.canInjectResponse(),
			localSpeechActive:    realtimeAdmissionSpeechActive(admissionTurnEndpoint),
			notificationActive:   activeNotificationToken != "",
			notificationDraining: notificationDrainDone != nil,
			taskDraining:         taskDrainDone != nil,
			standbyPending:       sleep.pending(),
			bridgePending:        chatBridgeHasPending(chatBridge),
			canSendUpdates:       notificationSender != nil && commentaryWait == nil && !commentaryPaused,
			runtimeAvailable:     runtime != nil,
			taskUpdatesReady:     taskBatch.ready,
			pendingTaskCount:     len(taskBatch.pending),
		}
	}
	defer func() {
		if taskDrainCancel != nil {
			taskDrainCancel()
		}
		delivery.endSession(append(taskBatch.pending, spokenTaskUpdates...))
	}()
	// rejectedResponseRetry is set when the provider refused a response the
	// session asked for because its own response was running. The request is
	// made again once the provider is idle; what it was for (a chat, a task
	// update, a notification) is already in the provider's conversation.
	// rejectedChat is the chat that asked when one was active: it stays open,
	// receives none of the provider's competing response, and completes only
	// with its retried one. Cancelling that chat drops its retry.
	rejectedResponseRetry := false
	var rejectedChat *realtimeChatCommand
	// requestOwner is the chat the last explicit response request was made
	// for, nil for a task update or notification. A refusal names no request,
	// so it is attributed to this one.
	var requestOwner *realtimeChatCommand
	// chatOutput is the chat the current response answers, if any.
	chatOutput := func() *realtimeChatCommand {
		if rejectedChat != nil {
			return nil
		}
		return activeChat
	}
	tryRetryRejectedResponse := func() error {
		if !rejectedResponseRetry {
			return nil
		}
		admission := currentAdmission()
		retryCtx := ctx
		if rejectedChat != nil {
			// The chat itself is the one waiting; only the provider's
			// response and the other gates must be clear. A chat command
			// still on the bridge does not wait for it: it is turned away as
			// busy while this chat is open, so it must not hold the retry.
			admission.activeChat = false
			admission.bridgePending = false
			retryCtx = rejectedChat.ctx
		}
		if !admission.canInjectBackgroundResponse() {
			return nil
		}
		if rejectedChat != nil {
			// Only the retried response answers the chat, under its turn.
			chatMode = ""
			chatText.Reset()
			chatTranscript.Reset()
			currentTurnID = rejectedChat.request.RequestID
		}
		requestOwner = rejectedChat
		rejectedResponseRetry = false
		rejectedChat = nil
		if err := textSession.CreateResponse(retryCtx); err != nil {
			return markRealtimeProviderFailure(fmt.Errorf("retry rejected realtime response: %w", err))
		}
		requestResponse()
		logging.Infof("agent", "realtime", "Retried a response the provider had refused while its own was running: request_id=%s", realtimeChatRequestID(activeChat))
		return nil
	}
	stopTaskDrain := func() {
		if taskDrainCancel != nil {
			taskDrainCancel()
			taskDrainCancel = nil
		}
		taskDrainDone = nil
	}
	resetSpokenTaskUpdates := func() {
		spokenTaskUpdates = nil
		spokenTaskText = ""
		spokenTaskUpdatesAudible = false
		spokenTaskUpdatesSilenced = false
		spokenTaskUpdatesAudioBytes = 0
	}
	// requeueSpokenTaskUpdates returns updates that did not play in full for
	// a reason other than the user speaking over them, so a later response
	// tells them again.
	requeueSpokenTaskUpdates := func(reason error, why realtimeRequeue) {
		stopTaskDrain()
		if len(spokenTaskUpdates) == 0 {
			return
		}
		var requeued, givenUp []agenttask.Task
		for _, task := range spokenTaskUpdates {
			if why == realtimeRequeueFailed {
				failedTellings[task.ID]++
				if failedTellings[task.ID] >= realtimeTaskUpdateTellings && (delivery.queue == nil || (!textOnly && task.PendingUserAction == nil)) {
					givenUp = append(givenUp, task)
					continue
				}
			}
			// Nothing of an unplayed update was heard, so it is told as new.
			if why != realtimeRequeueUnplayed {
				unheardTaskUpdates[task.ID] = realtimeRetell
			}
			requeued = append(requeued, task)
		}
		resetSpokenTaskUpdates()
		if len(givenUp) > 0 {
			logging.Warnf("agent", "realtime", "Task update told %d times without playing out, counted as delivered: tasks=%d reason=%v", realtimeTaskUpdateTellings, len(givenUp), reason)
			for _, task := range givenUp {
				delete(unheardTaskUpdates, task.ID)
				delete(failedTellings, task.ID)
				delete(interruptions, task.ID)
			}
			delivery.settle(givenUp)
		}
		if len(requeued) == 0 {
			return
		}
		logging.Infof("agent", "realtime", "Task update not heard in full, returned to the queue: tasks=%d reason=%v", len(requeued), reason)
		if tasks != nil {
			delivery.restore(requeued)
		}
	}
	// A silent append isn't delivery. Keep the update queued, but don't
	// repeatedly append it or mistake the user's next reply for its playback.
	releaseSilentCommentary := func() {
		commentaryWait = nil
		commentaryPaused = true
		pendingResponseRequestID, pendingResponseUpdateIDs = "", nil
		finishNotification(context.Canceled)
		requeueSpokenTaskUpdates(errors.New("commentary did not start playback"), realtimeRequeueUnplayed)
	}
	// interruptedTaskUpdates are results the user spoke over. Whether to
	// finish one is decided from what the user said: the decision model
	// judges whether they want the rest, and the code delivers it, since the
	// realtime model did not reliably come back to it on its own.
	var interruptedTaskUpdates []agenttask.Task
	// interruptedWordsDue is set until the user's words over the result are
	// transcribed; interruptedWordsTimeout finishes the result if they never
	// are.
	interruptedWordsDue := false
	var interruptedWordsTimer *time.Timer
	var interruptedWordsTimeout <-chan time.Time
	interruptedVerdicts := make(chan realtimeInterruptedVerdict, 1)
	// judgingTaskUpdates are interrupted results whose words are being judged.
	var judgingTaskUpdates []agenttask.Task
	stopInterruptedWordsTimer := func() {
		if interruptedWordsTimer != nil {
			interruptedWordsTimer.Stop()
		}
		interruptedWordsTimer = nil
		interruptedWordsTimeout = nil
	}
	// armInterruptedWordsTimer (re)starts the wait for the user's words. It
	// is restarted when their speech ends, so a long utterance is not cut off.
	armInterruptedWordsTimer := func() {
		stopInterruptedWordsTimer()
		interruptedWordsTimer = time.NewTimer(realtimeInterruptedWordsWait)
		interruptedWordsTimeout = interruptedWordsTimer.C
	}
	// settleInterruptedTaskUpdates drops the interrupted results when the user
	// does not want the rest, and otherwise queues them to be finished once
	// the user's turn has been answered.
	settleInterruptedTaskUpdates := func(batch []agenttask.Task, verdict agent.InterruptedReportVerdict, why string) {
		var settled, dropped []agenttask.Task
		for _, task := range batch {
			// Clear words bring a result back in full; unclear ones only ask.
			// Each interruption steps it down once more, from telling to
			// asking to dropping, so a result the user keeps speaking over
			// does not come back for the whole session.
			if verdict != agent.InterruptedReportWanted {
				interruptions[task.ID]++
			}
			step := interruptions[task.ID] - 1
			switch {
			case realtimeTaskAwaitsUserAction(task):
				// The task cannot go on until the user acts, so the request
				// is told again whatever their words were.
				unheardTaskUpdates[task.ID] = realtimeRetell
				settled = append(settled, task)
			case verdict == agent.InterruptedReportUnwanted || step > 1:
				dropped = append(dropped, task)
			case step == 1:
				unheardTaskUpdates[task.ID] = realtimeAskToRetell
				settled = append(settled, task)
			default:
				unheardTaskUpdates[task.ID] = realtimeRetell
				settled = append(settled, task)
			}
		}
		if len(dropped) > 0 {
			logging.Infof("agent", "realtime", "Interrupted task update dropped: tasks=%d verdict=%s (%s)", len(dropped), verdict, why)
			for _, task := range dropped {
				delete(unheardTaskUpdates, task.ID)
				delete(interruptions, task.ID)
			}
			delivery.settle(dropped)
		}
		if len(settled) == 0 {
			return
		}
		logging.Infof("agent", "realtime", "Interrupted task update queued: tasks=%d verdict=%s (%s)", len(settled), verdict, why)
		if tasks != nil {
			delivery.restore(settled)
		}
	}
	// settleWaitingTaskUpdates settles the results still waiting for the
	// user's words.
	settleWaitingTaskUpdates := func(verdict agent.InterruptedReportVerdict, why string) {
		stopInterruptedWordsTimer()
		interruptedWordsDue = false
		batch := interruptedTaskUpdates
		interruptedTaskUpdates = nil
		settleInterruptedTaskUpdates(batch, verdict, why)
	}
	defer func() {
		stopInterruptedWordsTimer()
		// Results still waiting on, or being judged from, the user's words
		// are told next session.
		if waiting := append(interruptedTaskUpdates, judgingTaskUpdates...); tasks != nil && len(waiting) > 0 {
			delivery.restore(waiting)
		}
	}()
	// noteInterruptedTaskUpdates handles the user speaking over an update.
	// How much they heard is not known: the board only sees when audio was
	// sent, and a voice client plays it from its own buffer.
	noteInterruptedTaskUpdates := func() error {
		if len(spokenTaskUpdates) == 0 {
			return nil
		}
		if !spokenTaskUpdatesAudible {
			// Nothing of it had played; it is told once the user is answered.
			requeueSpokenTaskUpdates(errors.New("the user spoke before it played"), realtimeRequeueUnplayed)
			return nil
		}
		stopTaskDrain()
		newly := spokenTaskUpdates
		resetSpokenTaskUpdates()
		for _, task := range newly {
			unheardTaskUpdates[task.ID] = realtimeRetell
			interruptions[task.ID]++
		}
		interruptedTaskUpdates = append(interruptedTaskUpdates, newly...)
		interruptedWordsDue = true
		armInterruptedWordsTimer()
		note := formatInterruptedTaskUpdatesNote(newly)
		logging.Infof("agent", "realtime", "Task update interrupted by the user: tasks=%d", len(newly))
		// This is a silent context note, not another request to speak.
		if supportsText {
			if err := textSession.SendText(ctx, note); err != nil {
				return markRealtimeProviderFailure(fmt.Errorf("note interrupted task update: %w", err))
			}
		}
		if err := appendRealtimeNoticeMessage(userContext, note); err != nil {
			logging.Warnf("agent", "realtime", "Persist interrupted task update note failed: %v", err)
		}
		return nil
	}
	// judgeInterruptedTaskUpdates asks, from the user's words over the
	// results, whether they want the rest.
	judgeInterruptedTaskUpdates := func(words string) {
		if !interruptedWordsDue || len(interruptedTaskUpdates) == 0 {
			return
		}
		if words == "" {
			settleWaitingTaskUpdates(agent.InterruptedReportUnsure, "no words transcribed")
			return
		}
		interruptedWordsDue = false
		stopInterruptedWordsTimer()
		// The verdict applies to these results only: others spoken over while
		// it is decided wait for their own words.
		batch := interruptedTaskUpdates
		interruptedTaskUpdates = nil
		judgingTaskUpdates = append(judgingTaskUpdates, batch...)
		var reports []string
		for _, task := range batch {
			reports = append(reports, formatRealtimeTaskLine(task))
		}
		report := strings.Join(reports, "\n")
		go func() {
			decideCtx, cancel := context.WithTimeout(ctx, realtimeInterruptedDecisionTimeout)
			defer cancel()
			verdict := decideRealtimeInterruptedResult(decideCtx, runtime, words, report)
			select {
			case interruptedVerdicts <- realtimeInterruptedVerdict{tasks: batch, verdict: verdict}:
			case <-ctx.Done():
			}
		}()
	}
	tryInjectTaskUpdates := func() error {
		if err := tryRetryRejectedResponse(); err != nil || rejectedResponseRetry {
			return err
		}
		if !currentAdmission().canInjectTaskUpdates() {
			return nil
		}
		if !textOnly && voice.SpeakerMuted() {
			// An update is spoken to be heard; it waits for the speaker to be
			// unmuted, which tries again.
			return nil
		}
		delivering, remaining := taskBatch.prepare(delivery)
		if len(delivering) == 0 {
			taskBatch.ready = false
			return nil
		}
		currentTurnID = ""
		var content, status string
		if commentary != nil {
			var count int
			content, status, count = realtimeCommentaryBatch(delivering, unheardTaskUpdates, cfg.LocaleOrDefault(), info.Capabilities.MaxCommentaryRunes)
			if count < len(delivering) {
				if delivery.queue == nil {
					delivery.restore(delivering[count:])
				} else {
					remaining = append(delivering[count:], remaining...)
				}
				delivering = delivering[:count]
			}
		}
		message := formatRealtimeTaskUpdates(delivering, unheardTaskUpdates)
		if err := appendRealtimeNoticeMessage(userContext, message); err != nil {
			return fmt.Errorf("persist task update in realtime context: %w", err)
		}
		var sendErr error
		if commentary != nil {
			sendErr = commentary.SendCommentary(ctx, content, status)
		} else if directSpeech {
			spokenTaskText = spokenRealtimeTaskUpdates(delivering, unheardTaskUpdates, cfg.LocaleOrDefault())
			sendErr = notificationSender.SendNotification(ctx, spokenTaskText)
		} else {
			sendErr = taskReporter.SendTaskUpdate(ctx, message)
		}
		if sendErr != nil {
			return markRealtimeProviderFailure(fmt.Errorf("request background task report: %w", sendErr))
		}
		pendingResponseUpdateIDs = nil
		updates := make([]map[string]any, 0, len(delivering))
		for _, update := range delivering {
			id := uuid.NewString()
			pendingResponseUpdateIDs = append(pendingResponseUpdateIDs, id)
			revision := update.GoalRevision
			updates = append(updates, map[string]any{"update_id": id, "task_id": update.ID,
				"goal_revision": revision, "status": update.Status, "result": update.Result,
				"error": update.Error, "pending_user_action": update.PendingUserAction})
		}
		pendingResponseRequestID = uuid.NewString()
		recordForeground("task.result_injected", map[string]any{"updates": updates}, "",
			&streamcontract.Collaboration{Version: 1, UpdateIDs: append([]string(nil), pendingResponseUpdateIDs...)})
		requestOwner = nil
		// Delivered only once the user has heard the response it asks for.
		spokenTaskUpdates = append(spokenTaskUpdates, delivering...)
		spokenTaskUpdatesAudible = false
		spokenTaskUpdatesSilenced = false
		spokenTaskUpdatesAudioBytes = 0
		taskBatch.sent(remaining)
		awaitAnnouncement()
		recordForeground("response.requested", nil, "",
			&streamcontract.Collaboration{Version: 1, ResponseRequestID: pendingResponseRequestID,
				UpdateIDs: append([]string(nil), pendingResponseUpdateIDs...)})
		return nil
	}
	tryInjectVoiceNotification := func() error {
		if textOnly {
			// Nobody would hear it; it stays pending for a voice session or
			// the standalone speech path in standby.
			return nil
		}
		if !currentAdmission().canInjectVoiceNotification() {
			return nil
		}
		if voice.SpeakerMuted() {
			// A notification is spoken only to be heard. Keep it pending
			// until the speaker is unmuted or the next standby period.
			return nil
		}
		prepared := runtime.PrepareVoiceNotification(ctx)
		if prepared.DeliveryToken == "" || strings.TrimSpace(prepared.Text) == "" {
			return nil
		}
		if err := notificationSender.SendNotification(ctx, prepared.Text); err != nil {
			runtime.ReportSpokenTextDelivery(prepared.DeliveryToken, err)
			return markRealtimeProviderFailure(fmt.Errorf("inject realtime voice notification: %w", err))
		}
		requestOwner = nil
		activeNotificationToken = prepared.DeliveryToken
		activeNotificationResponseID = ""
		activeNotificationAudioWritten = false
		activeNotificationSilenced = false
		awaitAnnouncement()
		return nil
	}
	startChat := func(command realtimeChatCommand) error {
		activeChat = &command
		currentTurnID = command.request.RequestID
		// Each typed chat is its own user turn; the result gate does not follow
		// into this follow-up so chitchat stays audible while the worker runs.
		turnState.inputTurnSequence++
		pruneTouchedTasks()
		turnState.recall = realtimeRecallInput{before: time.Now()}
		recordForeground(streamcontract.EventTurnCommitted, map[string]string{"text": command.request.Message}, "", nil)
		watchdog.stop()
		logging.Infof("agent", "realtime", "Chat started: request_id=%s", command.request.RequestID)
		chatMode = ""
		chatText.Reset()
		chatTranscript.Reset()
		if err := appendRealtimeUserMessage(userContext, command.request.Message); err != nil {
			return fmt.Errorf("persist realtime chat: %w", err)
		}
		if err := textSession.SendText(command.ctx, command.request.Message); err != nil {
			return fmt.Errorf("send realtime chat: %w", err)
		}
		requestResponse()
		pendingResponseRequestID = uuid.NewString()
		pendingResponseUpdateIDs = nil
		requestOwner = &command
		if err := textSession.CreateResponse(command.ctx); err != nil {
			// The write may have partially reached the provider. Only closing
			// the session prevents a delayed answer from owning the next chat.
			return fmt.Errorf("create realtime chat response: %w", err)
		}
		recordForeground("response.requested", nil, "",
			&streamcontract.Collaboration{Version: 1, ResponseRequestID: pendingResponseRequestID})
		return nil
	}
	tryStartQueuedChat := func() error {
		if queuedChat == nil || taskDrainDone != nil || realtimeAdmissionSpeechActive(admissionTurnEndpoint) {
			return nil
		}
		if !turnState.canInjectResponse() {
			// Providers without speech boundary events still use the local gate
			// as an admission guard. Once that synthetic gate has gone quiet, a
			// queued chat must retain the pre-existing terminal-event behavior;
			// there is no provider transcript or client-side commit to wait for.
			if info.Capabilities.EmitsSpeechEvents || clientTurnEndpoint != nil || turnState.inputSpeechActive || turnState.inputTurnTranscriptSeen || turnState.responseActive || turnState.responseTerminalPending {
				return nil
			}
		}
		command := *queuedChat
		queuedChat = nil
		return startChat(command)
	}
	sessionErrors := session.Errors()
	// The event stream is the authoritative completion signal. Providers may
	// close Done before the final buffered transcript or response event is read.
	sessionEvents, realtimeReengagement := relayRealtimeSessionEvents(ctx, session.Events(), info.Capabilities)
	observeProviderUserTranscript := func() {
		consumeRealtimeReengagement(realtimeReengagement)
		if turnState.userTranscriptObserved() && sleep.abandon() {
			logging.Infof("agent", "realtime", "Standby canceled by provider user transcript")
		}
	}
	for {
		watchdog.setBusy(cancelPending || activeChat != nil || turnState.responseActive || turnState.responseRequestPending || turnState.responseTerminalPending || len(foregroundTools) > 0 ||
			(turnState.inputTurnPending && !turnState.inputSpeechActive))
		select {
		case <-commentaryWait:
			logging.Infof("agent", "realtime", "No reply to commentary; keeping the update pending until the next turn")
			releaseSilentCommentary()
		case <-watchdog.deadline:
			logging.Errorf("agent", "realtime", "Response timeout: active_request_id=%s response_id=%s occupied_ms=%d idle_ms=%d active_chat=%t response_active=%t input_pending=%t tools=%d",
				realtimeChatRequestID(activeChat), turnState.responseID, watchdog.age().Milliseconds(), time.Since(watchdog.lastProgress).Milliseconds(),
				activeChat != nil, turnState.responseActive, turnState.inputTurnPending, len(foregroundTools))
			return fmt.Errorf("realtime response timed out: no progress for %s; session closed", idleTimeout)
		case <-cancelAckDeadline:
			return fmt.Errorf("realtime interruption acknowledgement timed out; session closed")
		case <-ctx.Done():
			return nil
		case <-sigChan:
			return errRealtimeShutdown
		case <-voice.StopRequested():
			logging.Infof("agent", "realtime", "Conversation stop requested (Web UI, browser leaving, or a voice start replacing a text session), returning to standby")
			return nil
		case <-voice.MuteChanged():
			if !voice.SpeakerMuted() {
				// Updates held while muted can be told now.
				if err := tryInjectTaskUpdates(); err != nil {
					return err
				}
				continue
			}
			// Later speech is replaced by silence as it arrives; this stops
			// what the speaker or the browser already holds.
			if activeNotificationToken != "" {
				activeNotificationSilenced = true
			}
			if len(spokenTaskUpdates) > 0 {
				spokenTaskUpdatesSilenced = true
			}
			if err := playback.dropQueued(playbackAudio, outputFormat); err != nil {
				return fmt.Errorf("silence realtime playback: %w", err)
			}
			logging.Infof("agent", "realtime", "Speaker muted; dropped queued playback")
		case err, ok := <-sessionErrors:
			if !ok {
				sessionErrors = nil
				continue
			}
			if err != nil {
				if semanticEmitter != nil {
					semanticEmitter.emitError(err)
				}
				return markRealtimeProviderFailure(err)
			}
		case err := <-readErrs:
			if err != nil {
				if semanticEmitter != nil {
					semanticEmitter.emitError(err)
				}
				return err
			}
		case <-voiceNotificationTicker.C:
			if err := tryInjectVoiceNotification(); err != nil {
				return err
			}
		case err := <-sleep.draining():
			sleep.stopDrain()
			if abandonSleepForPendingRealtimeReengagement(&sleep, realtimeReengagement) {
				logging.Infof("agent", "realtime", "Standby canceled by pending user re-engagement")
				continue
			}
			if err != nil {
				logging.Warnf("agent", "realtime", "farewell playback drain: %v", err)
			}
			logging.Infof("agent", "realtime", "Conversation ended by request, returning to standby")
			return nil
		case judged := <-interruptedVerdicts:
			judgingTaskUpdates = withoutRealtimeTasks(judgingTaskUpdates, judged.tasks)
			settleInterruptedTaskUpdates(judged.tasks, judged.verdict, "decided from the user's words")
		case <-interruptedWordsTimeout:
			if turnState.inputSpeechActive || realtimeAdmissionSpeechActive(admissionTurnEndpoint) {
				// The user is still speaking; the wait starts again when they stop.
				armInterruptedWordsTimer()
				continue
			}
			settleWaitingTaskUpdates(agent.InterruptedReportUnsure, "the user's words were not transcribed in time")
		case err := <-taskDrainDone:
			stopTaskDrain()
			if err == nil && !textOnly && (voice.SpeakerMuted() || spokenTaskUpdatesSilenced) {
				requeueSpokenTaskUpdates(errors.New("some of the task update speech was muted or dropped"), realtimeRequeueMuted)
			} else if err != nil {
				requeueSpokenTaskUpdates(err, realtimeRequeueFailed)
			} else if len(spokenTaskUpdates) > 0 {
				logging.Infof("agent", "realtime", "Task update heard: tasks=%d playback_wait_ms=%d", len(spokenTaskUpdates), time.Since(taskDrainStarted).Milliseconds())
				delivery.delivered(spokenTaskUpdates)
				for _, task := range spokenTaskUpdates {
					delete(unheardTaskUpdates, task.ID)
					delete(failedTellings, task.ID)
					delete(interruptions, task.ID)
				}
				resetSpokenTaskUpdates()
			}
			if err := tryStartQueuedChat(); err != nil {
				return err
			}
			if err := tryInjectTaskUpdates(); err != nil {
				return err
			}
		case err := <-notificationDrainDone:
			if err == nil && (voice.SpeakerMuted() || activeNotificationSilenced) {
				// A mute after the last audio chunk silences what was still
				// queued; the notice was not heard, so keep it pending.
				err = errors.New("realtime notification was muted before playback finished")
			}
			finishNotification(err)
			if err != nil {
				if stopErr := playback.stop(playbackAudio); stopErr != nil {
					return fmt.Errorf("stop failed realtime notification playback: %w", stopErr)
				}
			}
			if err := tryInjectVoiceNotification(); err != nil {
				return err
			}
			if err := tryInjectTaskUpdates(); err != nil {
				return err
			}
		case result := <-toolResults:
			call := result.call
			tool, pending := foregroundTools[call.CallID]
			if !pending || tool.call.ResponseID != call.ResponseID {
				// A canceled tool may race its result into the channel. Do not
				// send it to the provider or renew the next response's deadline.
				continue
			}
			delete(foregroundTools, call.CallID)
			tool.cancel()
			if !canSendToolResult {
				return fmt.Errorf("realtime provider %s cannot send tool results", providerName)
			}
			semanticEmitter.emitToolResult(call, tool.turnID, result.output, result.isError)
			// Arm before sendRealtimeToolResult: providers often continue as soon
			// as they see the tool output, and a later arm loses the race to
			// freeform "already done" claims on the continuation response.
			if taskID, ok := realtimeMutateTaskID(call.Name, call.Arguments, result.output, result.isError); ok {
				noteTouchedTaskID(taskID, tool.inputSeq)
				armOutcomeSuppress(tool.inputSeq, call.ResponseID)
			}
			if err := sendRealtimeToolResult(ctx, toolResultSender, imageToolResultSender, result); err != nil {
				return markRealtimeProviderFailure(fmt.Errorf("send realtime tool result: %w", err))
			}
			recordForeground(streamcontract.EventToolCompleted, map[string]any{"tool": call.Name, "call_id": call.CallID,
				"arguments": call.Arguments, "output": result.output}, "", nil)
			watchdog.progress()
			if tool.record {
				if err := appendRealtimeToolExecution(userContext, call, result.output, result.visual); err != nil {
					return fmt.Errorf("persist realtime tool call and result: %w", err)
				}
				if call.Name == realtimeEndConversationTool {
					sleep.request()
				}
			}
			if info.Capabilities.ExplicitToolContinuation && toolTracker.complete(call.ResponseID) {
				requestResponse()
				if responseContinuer == nil {
					return fmt.Errorf("realtime provider %s cannot continue tool responses", providerName)
				}
				requestOwner = chatOutput()
				if err := responseContinuer.CreateResponse(ctx); err != nil {
					return markRealtimeProviderFailure(fmt.Errorf("continue realtime response after tool call: %w", err))
				}
			}
		case pcm, ok := <-chunks:
			if !ok {
				if err := commitClientTurn(); err != nil {
					return err
				}
				return nil
			}
			if voice.Muted() {
				// Keep the provider's input stream continuous while muted so
				// its turn detection sees silence rather than a stalled feed.
				pcm = make([]byte, len(pcm))
			}
			if err := session.SendAudio(ctx, pcm); err != nil {
				return markRealtimeProviderFailure(err)
			}
			if admissionTurnEndpoint != nil && shouldTrackRealtimeAdmissionSpeech(&turnState, realtimeChatPending(chatBridge, queuedChat), info.Capabilities) {
				now := time.Now()
				started, stopped := observeRealtimeAdmissionSpeech(admissionTurnEndpoint, &turnState, info.Capabilities, pcm, now, clientTurnEndpoint == nil)
				if started && !info.Capabilities.ServerAuthoritativeTurnDetection {
					if sleep.abandon() {
						logging.Infof("agent", "realtime", "Standby canceled by local user speech")
					}
				}
				if clientTurnEndpoint != nil && admissionTurnEndpoint.speechActive {
					armClientTurnCommitTimer()
				}
				if clientTurnEndpoint == nil && stopped {
					if err := tryStartQueuedChat(); err != nil {
						return err
					}
					if err := tryInjectTaskUpdates(); err != nil {
						return err
					}
				}
			}
			if firstAudioChunk {
				firstAudioChunk = false
				logging.Infof("agent", "realtime", "Audio streaming started: first_chunk_bytes=%d", len(pcm))
			}
		case <-playbackKeepAlive.C:
			// audio_service reaps sessions after 30 seconds without a write.
			// A zero-length non-final write keeps the speaker hardware open
			// without adding audible silence to the playback queue.
			if err := playback.keepAlive(playbackAudio, outputFormat); err != nil {
				return fmt.Errorf("keep realtime playback alive: %w", err)
			}
		case <-deliveryChanged:
			deliveryChanged = delivery.subscribe()
			delivery.reconcile()
			taskBatch.collect(delivery, spokenTaskUpdates, interruptedTaskUpdates, judgingTaskUpdates)
			if err := tryInjectTaskUpdates(); err != nil {
				return err
			}
		case <-deliveryRetry:
			delivery.reconcile()
			taskBatch.collect(delivery, spokenTaskUpdates, interruptedTaskUpdates, judgingTaskUpdates)
			if err := tryInjectTaskUpdates(); err != nil {
				return err
			}
		case <-agentTaskNotifications(tasks):
			taskBatch.pending = append(taskBatch.pending, tasks.DrainTerminalTasks()...)
			taskBatch.debounce()
		case <-agentTaskUserActionNotifications(tasks):
			for _, task := range tasks.DrainUserActionTasks() {
				taskBatch.pending = append(taskBatch.pending, task)
			}
			// User-action requests should be announced as soon as the
			// foreground is idle. The normal guards in tryInjectTaskUpdates
			// defer delivery while speech or a response is active.
			taskBatch.ready = true
			if err := tryInjectTaskUpdates(); err != nil {
				return err
			}
		case <-taskBatch.deadline:
			taskBatch.expire()
			if err := tryInjectTaskUpdates(); err != nil {
				return err
			}
		case <-clientTurnCommitTimerCh:
			if clientTurnEndpoint != nil && clientTurnEndpoint.Due(time.Now()) {
				if err := commitClientTurn(); err != nil {
					return err
				}
				turnState.localSpeechStopped()
				if err := tryInjectTaskUpdates(); err != nil {
					return err
				}
			} else if clientTurnEndpoint != nil && clientTurnEndpoint.speechActive {
				armClientTurnCommitTimer()
			}
		case command := <-chatBridgeCommands(chatBridge):
			if !supportsText {
				sendRealtimeChatEvent(command, agent.RealtimeChatEvent{Type: agent.RealtimeChatEventError, Error: fmt.Sprintf("realtime provider %s does not support text injection", providerName)})
				close(command.events)
				continue
			}
			admission := currentAdmission().admission()
			logging.Infof("agent", "realtime", "Chat admission: request_id=%s active_request_id=%s response_id=%s occupied_ms=%d active_chat=%t queued_chat=%t response_active=%t terminal_pending=%t can_inject=%t input_speech=%t input_pending=%t local_speech=%t notification=%t draining=%t standby=%t admission=%d",
				command.request.RequestID, realtimeChatRequestID(activeChat), turnState.responseID, watchdog.age().Milliseconds(),
				activeChat != nil, queuedChat != nil, turnState.responseActive, turnState.responseTerminalPending, turnState.canInjectResponse(),
				turnState.inputSpeechActive, turnState.inputTurnPending, realtimeAdmissionSpeechActive(admissionTurnEndpoint), activeNotificationToken != "", notificationDrainDone != nil, sleep.pending(), admission)
			if admission == realtimeChatRejectBusy {
				logging.Warnf("agent", "realtime", "Chat rejected busy: request_id=%s active_request_id=%s", command.request.RequestID, realtimeChatRequestID(activeChat))
				sendRealtimeChatEvent(command, agent.RealtimeChatEvent{Type: agent.RealtimeChatEventError, Error: "realtime response is busy"})
				close(command.events)
				// The command may have been what held a refused response back.
				if err := tryInjectTaskUpdates(); err != nil {
					return err
				}
				continue
			}
			if sleep.abandon() {
				logging.Infof("agent", "realtime", "Standby canceled by text request")
			}
			if admission == realtimeChatQueueAfterResponse {
				queuedChat = &command
				continue
			}
			if err := startChat(command); err != nil {
				return err
			}
		case <-chatCommandDone(queuedChat):
			sendRealtimeChatEvent(*queuedChat, agent.RealtimeChatEvent{Type: agent.RealtimeChatEventError, Error: "request canceled"})
			close(queuedChat.events)
			queuedChat = nil
		case <-chatCommandDone(activeChat):
			if rejectedChat == activeChat && turnState.supersededResponse.refused {
				// The provider refused the chat and the superseded response was
				// already canceled. Drop the retry without issuing another cancel.
				rejectedResponseRetry = false
				rejectedChat = nil
				requestOwner = nil
				close(activeChat.events)
				activeChat = nil
				continue
			}
			if !canInterrupt {
				return fmt.Errorf("realtime provider %s cannot cancel response; session closed: %w", providerName, context.Canceled)
			}
			if err := responseInterrupter.Interrupt(ctx, playback.responseInterruption(outputFormat)); err != nil {
				return fmt.Errorf("cancel realtime response; session closed: %w", err)
			}
			if semanticEmitter != nil {
				semanticEmitter.invalidateOutput()
			}
			if err := playback.interrupt(playbackAudio, outputFormat); err != nil {
				return fmt.Errorf("stop canceled realtime playback: %w", err)
			}
			logging.Infof("agent", "realtime", "Chat canceled: request_id=%s response_id=%s; awaiting terminal acknowledgement", realtimeChatRequestID(activeChat), turnState.responseID)
			if rejectedChat != nil && rejectedChat == activeChat {
				// Its refused request must not be made after the cancel.
				rejectedResponseRetry = false
				rejectedChat = nil
			}
			cancelPending = true
			startCancelAckTimer()
			cancelForegroundTools(turnState.responseID)
			turnState.responseInterrupted()
			turnState.responseTerminalPending = true
			watchdog.progress()
			close(activeChat.events)
			activeChat = nil
		case event, ok := <-sessionEvents:
			if !ok {
				if err := realtimeSessionEventClosureError(sessionErrors); err != nil {
					if semanticEmitter != nil {
						semanticEmitter.emitError(err)
					}
					return err
				}
				return nil
			}
			// Late output must neither resurrect a canceled request nor keep its
			// acknowledgement deadline alive. Input events remain observable.
			if cancelPending && (event.Kind == realtimevoice.EventResponseStarted || event.Kind == realtimevoice.EventAudio || event.Kind == realtimevoice.EventToolCall ||
				((event.Kind == realtimevoice.EventTranscriptDelta || event.Kind == realtimevoice.EventTranscriptFinal) && event.Role == "assistant")) {
				continue
			}
			switch event.Kind {
			case realtimevoice.EventReady:
				// Providers may emit a ready frame after Open; negotiated rates
				// are already available in Session.Info(). The synthetic ready
				// event above keeps the lifecycle observable for providers that omit
				// this frame, so do not publish a duplicate here.
			case realtimevoice.EventSpeechStarted:
				if commentaryWait != nil {
					releaseSilentCommentary()
				}
				consumeRealtimeReengagement(realtimeReengagement)
				if semanticEmitter != nil {
					semanticEmitter.invalidateOutput()
				}
				emptyTurn.clear()
				turnState.speechStarted()
				if sleep.abandon() {
					logging.Infof("agent", "realtime", "Standby canceled by new user speech")
				}
				// The user spoke over an update, before or while it played.
				// While its response is still running, the provider may yet
				// reject this speech as turn_invalid and the response plays
				// on; its terminal event tells which, cancelled or completed.
				if !(canInterrupt && turnState.responseActive) {
					if err := noteInterruptedTaskUpdates(); err != nil {
						return err
					}
				} else if len(spokenTaskUpdates) > 0 {
					// Speech of it already sent is dropped below, and speech that
					// arrives while the user speaks is ignored as stale; neither
					// is played again if the response goes on, so it is not
					// heard in full.
					spokenTaskUpdatesSilenced = true
				}
				if activeNotificationToken != "" {
					if notificationDrainDone == nil {
						markSuppressedRealtimeNotificationResponse(activeNotificationResponseID, &suppressedNotificationResponsePending, suppressedNotificationResponseIDs)
					}
					finishNotification(context.Canceled)
				}
				logging.Infof("agent", "realtime", "Input speech started: provider=%s session_id=%s item_id=%s audio_start_ms=%d; interrupting local playback", providerName, info.ID, event.ItemID, event.AudioStartMS)
				if canInterrupt {
					interruption := playback.responseInterruption(outputFormat)
					interruption.ServerDetected = providerName == realtimevoice.ProviderQwen
					if err := interruptRealtimeResponse(ctx, turnState.responseActive, responseInterrupter, interruption); err != nil {
						return markRealtimeProviderFailure(fmt.Errorf("interrupt realtime provider response: %w", err))
					}
				}
				// Clear the queued response immediately, then reopen the speaker
				// session so mic and speaker remain active for the next turn.
				if err := playback.interrupt(playbackAudio, outputFormat); err != nil {
					return fmt.Errorf("interrupt realtime playback: %w", err)
				}
				if semanticEmitter != nil {
					semanticEmitter.emit(event)
				}
			case realtimevoice.EventSpeechStopped:
				turnState.speechStopped(event.Status)
				logging.Infof("agent", "realtime", "Input speech stopped: provider=%s session_id=%s item_id=%s audio_end_ms=%d status=%s", providerName, info.ID, event.ItemID, event.AudioEndMS, event.Status)
				if interruptedWordsDue {
					// Their words are transcribed after they stop speaking.
					armInterruptedWordsTimer()
				}
				if event.Status == "turn_invalid" {
					restoreOutcomeSuppressAfterInvalidTurn()
					if err := restoreRealtimePlaybackAfterInvalidTurn(&turnState, &playback, playbackAudio, outputFormat); err != nil {
						return fmt.Errorf("restore realtime playback after invalid turn: %w", err)
					}
				}
				if clientTurnEndpoint != nil {
					if err := commitClientTurn(); err != nil {
						return err
					}
				}
				if err := tryStartQueuedChat(); err != nil {
					return err
				}
				if err := tryInjectTaskUpdates(); err != nil {
					return err
				}
				if semanticEmitter != nil {
					semanticEmitter.emit(event)
				}
			case realtimevoice.EventInputCommitted:
				// Server VAD already owns the commit. This event is diagnostic only
				// and must not commit the buffer or change response admission again.
				logging.Infof("agent", "realtime", "Input audio committed: provider=%s session_id=%s item_id=%s previous_item_id=%s", providerName, info.ID, event.ItemID, event.PreviousItemID)
				if semanticEmitter != nil {
					semanticEmitter.emit(event)
				}
			case realtimevoice.EventTranscriptFinal:
				if event.Role == "user" {
					transcript := strings.TrimSpace(event.Text)
					logging.Infof("agent", "realtime", "User transcript: provider=%s session_id=%s item_id=%s sequence=%d status=completed transcript_len=%d", providerName, info.ID, event.ItemID, event.Sequence, len([]rune(transcript)))
					turnState.noteRecallTranscript(event.ItemID)
					if semanticEmitter != nil {
						semanticEmitter.emit(event)
					}
					if err := appendRealtimeUserMessage(userContext, transcript); err != nil {
						return fmt.Errorf("persist realtime user transcript: %w", err)
					}
					judgeInterruptedTaskUpdates(transcript)
					if info.Capabilities.InputTranscriptDisplayOnly {
						continue
					}
					if realtimeUserTranscriptIsEmpty(transcript) {
						// Server VAD already admitted the turn. An empty transcript is
						// not usable speech, so do not treat it as re-engagement and
						// suppress only the response that still belongs to this turn.
						emptyTurn.suppressTurn(turnState.ensureInputTurnSequence())
						logging.Infof("agent", "realtime", "Suppressing empty user transcript turn: provider=%s session_id=%s item_id=%s turn=%d", providerName, info.ID, event.ItemID, turnState.inputTurnSequence)
						if activeChat == nil && activeNotificationToken == "" && emptyTurn.shouldSuppressTurn(turnState.responseOwnerTurn()) {
							responseDiscarded = true
							if _, err := cancelRealtimeOutputForPolicy(ctx, &turnState, &cancelPending, startCancelAckTimer, cancelForegroundTools, canInterrupt, responseInterrupter, &playback, playbackAudio, outputFormat, semanticEmitter, &watchdog, "empty user transcript"); err != nil {
								return err
							}
						}
						continue
					}
					// Providers without speech_started (for example Gemini) never clear
					// the guard on a new utterance, so a usable transcript must reset it
					// before ordinary responses are admitted again.
					emptyTurn.clear()
					observeProviderUserTranscript()
					if realtimeConversationExitIntent(transcript) {
						// High-precision local exit phrases must not depend on the
						// model calling end_conversation. Request standby and drop
						// any greeting/response already in flight for this turn.
						emptyTurn.suppressTurn(turnState.ensureInputTurnSequence())
						sleep.request()
						logging.Infof("agent", "realtime", "Local conversation-exit intent: provider=%s session_id=%s transcript=%q", providerName, info.ID, transcript)
						if turnState.responseActive || turnState.responseTerminalPending || turnState.responseRequestPending {
							responseDiscarded = true
							awaitingProvider, err := cancelRealtimeOutputForPolicy(ctx, &turnState, &cancelPending, startCancelAckTimer, cancelForegroundTools, canInterrupt, responseInterrupter, &playback, playbackAudio, outputFormat, semanticEmitter, &watchdog, "local conversation-exit intent")
							if err != nil {
								return err
							}
							if awaitingProvider {
								continue
							}
							// No provider interrupt is available, so do not wait for a
							// cancellation acknowledgement or tool round-trip that will
							// never complete. Enter standby immediately.
						}
						logging.Infof("agent", "realtime", "Conversation ended by local exit intent, returning to standby")
						return nil
					}
				} else if event.Role == "assistant" {
					if !turnState.acceptsResponseEvent(event.ResponseID) {
						logging.Warnf("agent", "realtime", "Ignoring stale assistant transcript: response_id=%s active_response_id=%s", event.ResponseID, turnState.responseID)
						continue
					}
					if event.Text != "" {
						watchdog.progress()
					}
					if activeNotificationToken != "" || responseSuppressed {
						// Private reminders are audio only, not chat history.
						continue
					}
					if suppressUnverifiedOutcomeSpeech() {
						// Keep a delayed pre-latch ack only when this response
						// has not already emitted suppressed post-latch output.
						// Same-response Gemini continuations finish with a final
						// that can include "done" claims after the latch.
						if realtimeGatedFinalRetainForHistory(
							realtimeGatedFinalMayBePreLatchAck(event.ResponseID, outcomeSuppressHistoryResponseID, outcomeSuppressHistoryAnonymous),
							outcomeSuppressSawPostLatchOutput,
							responseTranscript.Len() == 0,
							event.Text,
						) {
							responseTranscript.WriteString(event.Text)
						}
						continue
					}
					if chat := chatOutput(); chat != nil {
						if recordRealtimeFinalTranscript(event.Text, &responseTranscript, &chatText, &chatTranscript) {
							chatMode = "transcript"
							sendRealtimeChatEvent(*chat, agent.RealtimeChatEvent{Type: agent.RealtimeChatEventDelta, Delta: event.Text})
						}
					} else if responseTranscript.Len() == 0 {
						responseTranscript.WriteString(event.Text)
					}
					if !responseSuppressed && !responseDiscarded && !playback.suppressDeltas {
						agent.SetPlaybackPreview(playbackAudio.backend, responseTranscript.String())
					}
					if turnState.responseActive || turnState.responseTerminalPending {
						final := event
						deferredAssistantFinal = &final
					} else if semanticEmitter != nil {
						// The response already ended; nothing will send it later.
						semanticEmitter.emit(event)
					}
				}
			case realtimevoice.EventResponseStarted:
				ownerTurn := turnState.responseOwnerTurn()
				duplicateCreated := event.ResponseID != "" && event.ResponseID == turnState.responseID && !turnState.responseRequestPending
				if !turnState.responseStarted(event.ResponseID) {
					logging.Warnf("agent", "realtime", "Ignoring stale response.created: response_id=%s input_turn=%d request_turn=%d", event.ResponseID, turnState.inputTurnSequence, turnState.responseRequestTurn)
					// The user spoke after this response was requested. Left
					// running, it holds the provider: some providers then
					// answer the user's turn with nothing at all.
					if canInterrupt && event.ResponseID != "" && !duplicateCreated {
						if err := responseInterrupter.Interrupt(ctx, realtimevoice.ResponseInterruption{}); err != nil {
							logging.Warnf("agent", "realtime", "Cancel superseded response failed: response_id=%s err=%v", event.ResponseID, err)
						}
					}
					continue
				}
				commentaryWait = nil
				commentaryPaused = false
				// A fresh turn can cut off buffered direct speech after its
				// synthesis has ended, without a separate speech_started event.
				if directSpeech {
					if notificationDrainDone != nil {
						finishNotification(context.Canceled)
					}
					if taskDrainDone != nil {
						if err := noteInterruptedTaskUpdates(); err != nil {
							return err
						}
					}
				}
				if pendingResponseRequestID != "" {
					responseRequestID = pendingResponseRequestID
					responseUpdateIDs = append([]string(nil), pendingResponseUpdateIDs...)
					pendingResponseRequestID = ""
					pendingResponseUpdateIDs = nil
				}
				if semanticEmitter != nil {
					// Observers tie the response to the chat request that
					// started it; without the turn ID the Web UI shows the
					// request's own reply a second time under the provider's
					// response ID. Voice turns have no request and keep it empty.
					semanticEmitter.turnID = currentTurnID
				}
				if semanticEmitter != nil && collaboration != nil {
					semanticEmitter.collaboration = &streamcontract.Collaboration{Version: 1,
						ResponseRequestID: responseRequestID, UpdateIDs: append([]string(nil), responseUpdateIDs...), ProviderSessionID: info.ID}
				}
				if semanticEmitter != nil {
					semanticEmitter.beginResponse(event.ResponseID)
					semanticEmitter.emit(event, semanticEmitter.outputEpoch)
				}
				recordForeground("response.associated", map[string]string{"response_id": event.ResponseID}, "",
					&streamcontract.Collaboration{Version: 1, ResponseRequestID: responseRequestID,
						UpdateIDs: responseUpdateIDs, ProviderSessionID: info.ID})
				if info.Capabilities.ServerAuthoritativeTurnDetection {
					admissionTurnEndpoint.Reset()
				}
				logging.Infof("agent", "realtime", "Response created: provider=%s session_id=%s request_id=%s response_id=%s", providerName, info.ID, realtimeChatRequestID(activeChat), event.ResponseID)
				responseSuppressed = bindSuppressedRealtimeNotificationResponse(event.ResponseID, &suppressedNotificationResponsePending, suppressedNotificationResponseIDs)
				if activeNotificationToken != "" && activeNotificationResponseID == "" && !responseSuppressed {
					activeNotificationResponseID = event.ResponseID
				}
				responseText.Reset()
				responseTranscript.Reset()
				deferredAssistantFinal = nil
				assistantPersisted = false
				responseDiscarded = false
				if outcomeSuppressLatched {
					if outcomeSuppressHistoryResponseID != "" {
						if event.ResponseID != outcomeSuppressHistoryResponseID {
							// Post-latch continuation: do not treat its final as an ack.
							clearOutcomeSuppressHistory()
						}
					} else if outcomeSuppressHistoryAnonymous {
						// Anonymous providers emit created only for a new response.
						clearOutcomeSuppressHistory()
					}
				}
				if emptyTurn.shouldSuppressTurn(ownerTurn) && activeNotificationToken == "" && !responseSuppressed && activeChat == nil {
					// Consume the arm only for the matching user-audio turn.
					emptyTurn.clear()
					logging.Infof("agent", "realtime", "Suppressing provider response for empty or local-exit turn: provider=%s session_id=%s response_id=%s turn=%d", providerName, info.ID, event.ResponseID, ownerTurn)
					responseDiscarded = true
					awaitingProvider, err := cancelRealtimeOutputForPolicy(ctx, &turnState, &cancelPending, startCancelAckTimer, cancelForegroundTools, canInterrupt, responseInterrupter, &playback, playbackAudio, outputFormat, semanticEmitter, &watchdog, "suppressed turn policy")
					if err != nil {
						return err
					}
					if sleep.pending() && !awaitingProvider {
						logging.Infof("agent", "realtime", "Conversation ended by local exit intent without provider interrupt, returning to standby")
						return nil
					}
					continue
				}
				// Ignore any late deltas from the interrupted response until the
				// server explicitly starts the next one. The speaker session stays
				// open across responses.
				agent.SetPlaybackPreview(playbackAudio.backend, "")
				if err := playback.beginResponse(playbackAudio, outputFormat); err != nil {
					return fmt.Errorf("begin realtime playback response: %w", err)
				}
			case realtimevoice.EventTranscriptDelta:
				if event.Role != "assistant" {
					if event.Role == "user" {
						if !info.Capabilities.InputTranscriptDisplayOnly {
							observeProviderUserTranscript()
						}
						if semanticEmitter != nil {
							semanticEmitter.emit(event)
						}
					}
					continue
				}
				if !turnState.acceptsResponseEvent(event.ResponseID) {
					logging.Warnf("agent", "realtime", "Ignoring stale assistant transcript delta: response_id=%s active_response_id=%s", event.ResponseID, turnState.responseID)
					continue
				}
				if event.Text != "" {
					watchdog.progress()
				}
				if activeNotificationToken != "" || responseSuppressed {
					continue
				}
				if suppressUnverifiedOutcomeSpeech() {
					// Drop unverified freeform text at the egress; task-update
					// speech is excluded by suppressUnverifiedOutcomeSpeech.
					if event.Text != "" {
						notePostLatchSuppressedOutput(event.ResponseID)
					}
					continue
				}
				if !supportsText && (!turnState.responseActive || playback.suppressDeltas) {
					if err := ensureImplicitRealtimeResponse(&turnState.responseActive, &assistantPersisted, &responseText, &responseTranscript, &playback, playbackAudio, outputFormat); err != nil {
						return err
					}
					turnState.responseOutputObserved(event.ResponseID)
				}
				if event.TextSource == "text" {
					responseText.WriteString(event.Text)
					if chat := chatOutput(); chat != nil {
						if chatMode == "" {
							chatMode = "text"
						}
						if chatMode == "text" && event.Text != "" {
							chatText.WriteString(event.Text)
							sendRealtimeChatEvent(*chat, agent.RealtimeChatEvent{Type: agent.RealtimeChatEventDelta, Delta: event.Text})
						}
					}
				} else {
					responseTranscript.WriteString(event.Text)
					if chat := chatOutput(); chat != nil {
						if chatMode == "" {
							chatMode = "transcript"
						}
						if chatMode == "transcript" && event.Text != "" {
							chatTranscript.WriteString(event.Text)
							sendRealtimeChatEvent(*chat, agent.RealtimeChatEvent{Type: agent.RealtimeChatEventDelta, Delta: event.Text})
						}
					}
				}
				if !responseSuppressed && !responseDiscarded && !playback.suppressDeltas && event.TextSource != "text" {
					agent.SetPlaybackPreview(playbackAudio.backend, responseTranscript.String())
				}
				if semanticEmitter != nil {
					semanticEmitter.emit(event)
				}
			case realtimevoice.EventTranscriptFailed:
				logging.Errorf("agent", "realtime", "User transcript: provider=%s session_id=%s item_id=%s status=failed error=%q", providerName, info.ID, event.ItemID, event.Error)
				if semanticEmitter != nil {
					semanticEmitter.emit(event)
				}
			case realtimevoice.EventAudio:
				if !turnState.acceptsResponseEvent(event.ResponseID) {
					logging.Warnf("agent", "realtime", "Ignoring stale response audio: response_id=%s active_response_id=%s", event.ResponseID, turnState.responseID)
					continue
				}
				if responseSuppressed || suppressedNotificationResponsePending || hasSuppressedNotificationResponse(suppressedNotificationResponseIDs, event.ResponseID) {
					continue
				}
				if suppressUnverifiedOutcomeSpeech() {
					if len(event.PCM) > 0 {
						notePostLatchSuppressedOutput(event.ResponseID)
						watchdog.progress()
					}
					continue
				}
				if !supportsText {
					if err := ensureImplicitRealtimeResponse(&turnState.responseActive, &assistantPersisted, &responseText, &responseTranscript, &playback, playbackAudio, outputFormat); err != nil {
						return err
					}
					turnState.responseOutputObserved(event.ResponseID)
				}
				pcm := event.PCM
				if len(pcm) > 0 {
					watchdog.progress()
				}
				audible := len(pcm) > 0
				if voice.SpeakerMuted() {
					// Keep the playback position moving so barge-in still
					// truncates the provider's reply at the right point, but
					// play silence instead of speech.
					pcm = make([]byte, len(pcm))
					audible = false
				}
				if err := playback.appendItem(playbackAudio, outputFormat, event.ItemID, pcm); err != nil {
					return err
				}
				if len(responseUpdateIDs) > 0 && len(spokenTaskUpdates) > 0 && !playback.suppressDeltas {
					if audible && !spokenTaskUpdatesAudible && spokenTaskText != "" {
						responseTranscript.WriteString(spokenTaskText)
						agent.SetPlaybackPreview(playbackAudio.backend, spokenTaskText)
						deferredAssistantFinal = &realtimevoice.Event{
							Kind: realtimevoice.EventTranscriptFinal, ResponseID: event.ResponseID,
							Role: "assistant", TextSource: "audio", Text: spokenTaskText, Final: true,
						}
					}
					spokenTaskUpdatesAudible = spokenTaskUpdatesAudible || audible
					spokenTaskUpdatesSilenced = spokenTaskUpdatesSilenced || (len(pcm) > 0 && !audible)
					spokenTaskUpdatesAudioBytes += int64(len(pcm))
				}
				if activeNotificationToken != "" {
					// Only speech the user heard in full counts as delivered; a
					// notification muted at any point stays pending and is
					// retried.
					activeNotificationAudioWritten = activeNotificationAudioWritten || audible
					activeNotificationSilenced = activeNotificationSilenced || (len(pcm) > 0 && !audible)
				}
			case realtimevoice.EventToolCall:
				if !turnState.acceptsResponseEvent(event.ResponseID) {
					logging.Warnf("agent", "realtime", "Ignoring stale response tool call: response_id=%s active_response_id=%s", event.ResponseID, turnState.responseID)
					continue
				}
				logging.Infof("agent", "realtime", "Tool call: name=%s provider=%s session_id=%s request_id=%s response_id=%s item_id=%s call_id=%s", event.Name, providerName, info.ID, realtimeChatRequestID(activeChat), event.ResponseID, event.ItemID, event.CallID)
				toolCtx, cancelTool := context.WithCancel(ctx)
				if event.Name == realtimeRecallChunksTool {
					toolCtx = agent.WithRecallBoundary(toolCtx, currentTurnID, turnState.recall.before, streamcontract.EventScope{ItemID: turnState.recall.itemID})
				}
				toolCtx = agenttask.WithCause(toolCtx, agenttask.Cause{TurnID: currentTurnID, ResponseID: event.ResponseID, CallID: event.CallID})
				// A later response may be active by the time this tool finishes.
				notification := activeNotificationToken != "" || suppressedNotificationResponsePending || hasSuppressedNotificationResponse(suppressedNotificationResponseIDs, event.ResponseID)
				foregroundTools[event.CallID] = foregroundTool{
					call:     event,
					turnID:   currentTurnID,
					inputSeq: turnState.inputTurnSequence,
					record:   !notification,
					cancel:   cancelTool,
				}
				watchdog.progress()
				if info.Capabilities.ExplicitToolContinuation {
					toolTracker.start(event.ResponseID)
				}
				if notification ||
					(event.Name == realtimeResponseUserActionTool && (len(responseUpdateIDs) > 0 || len(pendingResponseUpdateIDs) > 0)) {
					startRealtimeSuppressedToolCall(toolCtx, event, toolResults)
				} else {
					foregroundToolCalls.Add(1)
					realtimeToolCallStarter(toolCtx, toolExecutor, event, toolResults, foregroundToolCalls.Done)
				}
				if semanticEmitter != nil {
					semanticEmitter.emit(event)
				}
			case realtimevoice.EventToolCallCancelled:
				if !info.Capabilities.ToolsSurviveInterruption && semanticEmitter != nil && turnState.acceptsResponseEvent(event.ResponseID) {
					semanticEmitter.emit(event)
				}
				tool, pending := foregroundTools[event.CallID]
				if !pending {
					continue
				}
				if event.ResponseID != "" && tool.call.ResponseID != "" && event.ResponseID != tool.call.ResponseID {
					continue
				}
				cancelToolCall(tool)
				// A tool-level cancellation does not interrupt the response or
				// discard other tools that the provider is still waiting for.
				if info.Capabilities.ExplicitToolContinuation && toolTracker.complete(tool.call.ResponseID) {
					requestResponse()
					if responseContinuer == nil {
						return fmt.Errorf("realtime provider %s cannot continue tool responses", providerName)
					}
					requestOwner = chatOutput()
					if err := responseContinuer.CreateResponse(ctx); err != nil {
						return fmt.Errorf("continue realtime response after tool cancellation: %w", err)
					}
				}
			case realtimevoice.EventUsage:
				realtimeResponseUsage.TotalTokens += event.Usage.TotalTokens
				realtimeResponseUsage.InputTokens += event.Usage.InputTokens
				realtimeResponseUsage.OutputTokens += event.Usage.OutputTokens
				hasRealtimeResponseUsage = true
				if semanticEmitter != nil {
					semanticEmitter.emit(event)
				}
			case realtimevoice.EventResponseDone, realtimevoice.EventResponseCancelled:
				if turnState.finishSupersededResponse(event.ResponseID) {
					if err := tryInjectTaskUpdates(); err != nil {
						return err
					}
					continue
				}
				if !turnState.responseFinished(event.ResponseID) {
					logging.Warnf("agent", "realtime", "Ignoring stale terminal response event: response_id=%s active_response_id=%s", event.ResponseID, turnState.responseID)
					continue
				}
				wasCanceled := cancelPending || event.Kind == realtimevoice.EventResponseCancelled
				// emitTerminal sends the reply's final transcript, unless the
				// response was cut off, and then the terminal event. It runs once
				// the reply is saved, so a client that reloads history on either
				// event finds it there.
				terminalEvent := event
				emitTerminal := func() {
					final := deferredAssistantFinal
					deferredAssistantFinal = nil
					if semanticEmitter == nil {
						return
					}
					sameResponse := final != nil && (final.ResponseID == "" || terminalEvent.ResponseID == "" || final.ResponseID == terminalEvent.ResponseID)
					if sameResponse && !wasCanceled && !responseDiscarded && terminalEvent.Kind == realtimevoice.EventResponseDone {
						semanticEmitter.emit(*final)
					}
					// Terminal events describe the response outcome even when the
					// response was invalidated by a user interruption. They are
					// lifecycle/control events, so do not attach the old output epoch.
					semanticEmitter.emit(terminalEvent, 0)
				}
				cancelPending = false
				stopCancelAckTimer()
				if wasCanceled {
					// A provider can follow the interruption with an aborted
					// terminal for the same reply. It isn't a tool cancellation.
					bargeIn := turnState.bargedInResponseID != "" || turnState.bargedInAnonymous
					stopResponseTools(event.ResponseID, bargeIn)
					if event.ResponseID != "" {
						toolTracker.clear(event.ResponseID)
					}
				}
				logging.Infof("agent", "realtime", "Response terminal: provider=%s session_id=%s request_id=%s response_id=%s kind=%s status=%s occupied_ms=%d",
					providerName, info.ID, realtimeChatRequestID(activeChat), event.ResponseID, event.Kind, event.Status, watchdog.age().Milliseconds())
				if suppressedNotificationResponsePending && event.ResponseID != "" {
					bindSuppressedRealtimeNotificationResponse(event.ResponseID, &suppressedNotificationResponsePending, suppressedNotificationResponseIDs)
				}
				suppressedResponse := hasSuppressedNotificationResponse(suppressedNotificationResponseIDs, event.ResponseID)
				notificationResponse := activeNotificationToken != "" && (activeNotificationResponseID == "" || activeNotificationResponseID == event.ResponseID)
				if suppressedResponse {
					delete(suppressedNotificationResponseIDs, event.ResponseID)
					if event.ResponseID != "" {
						toolTracker.clear(event.ResponseID)
					}
				}
				if event.Usage.TotalTokens > 0 || event.Usage.InputTokens > 0 || event.Usage.OutputTokens > 0 {
					realtimeResponseUsage.TotalTokens += event.Usage.TotalTokens
					realtimeResponseUsage.InputTokens += event.Usage.InputTokens
					realtimeResponseUsage.OutputTokens += event.Usage.OutputTokens
					hasRealtimeResponseUsage = true
				}
				if !suppressedResponse && !notificationResponse {
					if err := playback.finishResponse(playbackAudio); err != nil {
						return fmt.Errorf("finish realtime playback response: %w", err)
					}
				}
				if !suppressedResponse && !notificationResponse && !wasCanceled {
					if hasTools, continueNow := toolTracker.done(event.ResponseID); hasTools {
						// What it said before calling the tool is part of the
						// conversation too; dropping it made the bubble vanish.
						if !notificationResponse && !suppressedResponse && !responseDiscarded {
							if err := saveAssistantReply(false); err != nil {
								return err
							}
						}
						emitTerminal()
						if !continueNow {
							continue
						}
						requestResponse()
						if responseContinuer == nil {
							continue
						}
						requestOwner = chatOutput()
						if err := responseContinuer.CreateResponse(ctx); err != nil {
							return markRealtimeProviderFailure(fmt.Errorf("continue realtime response after tool call: %w", err))
						}
						continue
					}
				}
				if !notificationResponse && !suppressedResponse {
					completed := !wasCanceled && (event.Status == "" || event.Status == "completed")
					if !responseDiscarded && (completed || wasCanceled) {
						if err := saveAssistantReply(!completed); err != nil {
							return err
						}
					}
				}
				assistantPersistedBeforeDelivery := assistantPersisted
				realtimeResponseUsage = messages.Usage{}
				hasRealtimeResponseUsage = false
				// This reply is settled; the next response start resets it.
				assistantPersisted = true
				emitTerminal()
				feedbackStatus := event.Status
				if feedbackStatus == "" {
					feedbackStatus = "completed"
				}
				if wasCanceled || notificationResponse || suppressedResponse {
					feedbackStatus = "cancelled"
				}
				recordForeground("response.feedback_terminal", map[string]any{"response_id": event.ResponseID,
					"text": strings.TrimSpace(responseText.String()), "transcript": strings.TrimSpace(responseTranscript.String()),
					"status": feedbackStatus}, "", &streamcontract.Collaboration{Version: 1,
					ResponseRequestID: responseRequestID, UpdateIDs: responseUpdateIDs, ProviderSessionID: info.ID})
				// The response that tells the user the updates has ended.
				// A cancelled one was cut off by the user: providers with
				// server-side turn detection cancel it before they report the
				// speech, so it is treated like speech over the update.
				if len(responseUpdateIDs) > 0 && len(spokenTaskUpdates) > 0 && taskDrainDone == nil && !notificationResponse && !suppressedResponse {
					var finishErr error
					if !wasCanceled {
						if feedbackStatus != "completed" {
							finishErr = fmt.Errorf("task update response ended with status %q", feedbackStatus)
						} else if textOnly && !assistantPersistedBeforeDelivery {
							finishErr = errors.New("task update response produced no text")
						} else if !textOnly && spokenTaskUpdatesAudioBytes == 0 {
							// A voice response that played nothing told the user nothing.
							finishErr = errors.New("task update response produced no audio")
						} else {
							finishErr = playback.finishResponse(playbackAudio, true)
						}
					}
					if wasCanceled {
						if err := noteInterruptedTaskUpdates(); err != nil {
							return err
						}
					} else if finishErr != nil {
						requeueSpokenTaskUpdates(finishErr, realtimeRequeueFailed)
					} else {
						// The speech generated may all be still to play.
						drainCtx, cancel := context.WithTimeout(ctx, realtimeNotificationDrain+realtimeAudioDuration(spokenTaskUpdatesAudioBytes, outputFormat))
						taskDrainCancel = cancel
						taskDrainStarted = time.Now()
						logging.Infof("agent", "realtime", "Task update speech generated; waiting for playback: tasks=%d", len(spokenTaskUpdates))
						doneCh := make(chan error, 1)
						taskDrainDone = doneCh
						go func() { doneCh <- playbackAudio.WaitForPlaybackDrain(drainCtx) }()
					}
				}
				responseRequestID, responseUpdateIDs = "", nil
				if chat := chatOutput(); chat != nil {
					logging.Infof("agent", "realtime", "Chat completed: request_id=%s occupied_ms=%d", chat.request.RequestID, watchdog.age().Milliseconds())
					content := chatText.String()
					if content == "" {
						content = chatTranscript.String()
					}
					sendRealtimeChatEvent(*activeChat, agent.RealtimeChatEvent{Type: agent.RealtimeChatEventDone, Response: content, ResponseID: event.ResponseID, ProviderSessionID: info.ID})
					close(activeChat.events)
					if requestOwner == activeChat {
						// Served; a later refusal is not this chat's.
						requestOwner = nil
					}
					activeChat = nil
				}
				currentTurnID = ""
				turnState.finishRecallInput()
				if semanticEmitter != nil {
					// Speech before the next response belongs to no chat
					// request; do not label it with the finished one.
					semanticEmitter.turnID = ""
				}
				if err := tryStartQueuedChat(); err != nil {
					return err
				}
				if err := tryInjectTaskUpdates(); err != nil {
					return err
				}
				if notificationResponse {
					var deliveryErr error
					if event.Kind == realtimevoice.EventResponseCancelled || (event.Status != "" && event.Status != "completed") {
						deliveryErr = fmt.Errorf("realtime notification response ended with status %q", event.Status)
					} else if !activeNotificationAudioWritten {
						deliveryErr = errors.New("realtime notification response produced no audio")
					} else if activeNotificationSilenced {
						deliveryErr = errors.New("realtime notification was muted before it finished")
					}
					if deliveryErr == nil {
						if err := playback.finishResponse(playbackAudio, true); err != nil {
							deliveryErr = fmt.Errorf("finish realtime notification playback: %w", err)
						}
					}
					if deliveryErr != nil {
						finishNotification(deliveryErr)
						if stopErr := playback.stop(playbackAudio); stopErr != nil {
							return fmt.Errorf("stop failed realtime notification playback: %w", stopErr)
						}
					} else {
						drainCtx, cancel := context.WithTimeout(ctx, realtimeNotificationDrain+realtimeAudioDuration(playback.submittedBytes, outputFormat))
						notificationDrainCancel = cancel
						doneCh := make(chan error, 1)
						notificationDrainDone = doneCh
						go func() { doneCh <- playbackAudio.WaitForPlaybackDrain(drainCtx) }()
					}
				}
				if sleep.shouldDrain() && activeNotificationToken == "" && notificationDrainDone == nil {
					if err := playback.finishResponse(playbackAudio, true); err != nil {
						logging.Warnf("agent", "realtime", "finalize farewell playback: %v", err)
						logging.Infof("agent", "realtime", "Conversation ended by request, returning to standby")
						return nil
					}
					drainCtx, cancel := context.WithTimeout(ctx, realtimeSleepDrain)
					doneCh := make(chan error, 1)
					sleep.startDrain(doneCh, cancel)
					go func() { doneCh <- playbackAudio.WaitForPlaybackDrain(drainCtx) }()
				}
				responseSuppressed = false
				if err := tryInjectVoiceNotification(); err != nil {
					return err
				}
				if err := tryInjectTaskUpdates(); err != nil {
					return err
				}
			case realtimevoice.EventInterruption:
				consumeRealtimeReengagement(realtimeReengagement)
				sleep.abandon()
				turnState.responseInterrupted()
				// Seed reports barge-in before the next response. Don't
				// immediately speak a queued retry over the user's words.
				if directSpeech && admissionTurnEndpoint != nil {
					admissionTurnEndpoint.markSpeech(time.Now())
				}
				if notificationDrainDone != nil {
					finishNotification(context.Canceled)
				}
				// The provider cut the response off for the user's speech.
				// Noted now, not at its terminal event: Gemini sends the
				// user's words before that event, and they must find the
				// interruption waiting for them.
				if err := noteInterruptedTaskUpdates(); err != nil {
					return err
				}
				if semanticEmitter != nil {
					semanticEmitter.invalidateOutput()
				}
				stopResponseTools(event.ResponseID, true)
				// Use the current response ID if the event didn't provide one
				responseIDForCleanup := event.ResponseID
				if responseIDForCleanup == "" {
					responseIDForCleanup = turnState.responseID
				}
				if responseIDForCleanup != "" {
					toolTracker.clear(responseIDForCleanup)
				}
				if err := playback.interrupt(playbackAudio, outputFormat); err != nil {
					return err
				}
				if semanticEmitter != nil {
					semanticEmitter.emit(event)
				}
			case realtimevoice.EventTurnResponseMissed:
				if !supportsText {
					return markRealtimeProviderFailure(fmt.Errorf("realtime provider %s cannot retry an unanswered turn", providerName))
				}
				// The user's turn was committed but not answered because a
				// response this session requested was running. Stop that one
				// and ask for an answer to the user's turn.
				logging.Warnf("agent", "realtime", "Provider left the user turn unanswered while a requested response ran; answering it now: %v", event.Error)
				if canInterrupt {
					if err := responseInterrupter.Interrupt(ctx, realtimevoice.ResponseInterruption{}); err != nil {
						logging.Warnf("agent", "realtime", "Cancel running response failed: %v", err)
					}
				}
				// The new request retires the running response, so its late
				// cancellation is ignored: save what it said now.
				saveCutOffReply("before answering the unanswered turn")
				turnState.inputTurnPending = false
				requestOwner = nil
				if err := textSession.CreateResponse(ctx); err != nil {
					return markRealtimeProviderFailure(fmt.Errorf("answer unanswered user turn: %w", err))
				}
				requestResponse()
			case realtimevoice.EventResponseRejected:
				// Only text sessions have a previously injected item to retry.
				if !supportsText {
					return markRealtimeProviderFailure(fmt.Errorf("realtime provider %s rejected a notification: %v", providerName, event.Error))
				}
				// Our response.create lost a race with the provider's own
				// response (usually to speech it just detected). The request
				// we made will never start: forget it, and ask again once
				// the provider's response has finished.
				logging.Infof("agent", "realtime", "Provider refused a requested response while its own was running; will retry: %v", event.Error)
				if turnState.responseRequestPending {
					turnState.responseRequestPending = false
				}
				if requestOwner != nil && requestOwner != activeChat {
					// The chat that asked was cancelled (a served chat clears
					// its ownership); nothing is owed to it.
					logging.Infof("agent", "realtime", "Dropping the refused response of a cancelled chat: request_id=%s", requestOwner.request.RequestID)
					requestOwner = nil
					break
				}
				rejectedResponseRetry = true
				rejectedChat = requestOwner
				if turnState.rejectSupersededResponse(event.ResponseID) {
					if err := tryInjectTaskUpdates(); err != nil {
						return err
					}
				}
			case realtimevoice.EventError:
				if event.Error != nil {
					if semanticEmitter != nil {
						semanticEmitter.emit(event)
					}
					return markRealtimeProviderFailure(event.Error)
				}
			}
		}
	}
}

func shouldFailQueuedRealtimeChat(err error) bool {
	return !errors.Is(err, realtimevoice.ErrSessionRotated)
}

func failActiveRealtimeChat(command *realtimeChatCommand, err error) {
	if command == nil {
		return
	}
	message := "realtime voice session ended"
	if err != nil {
		message = err.Error()
	}
	sendRealtimeChatEvent(*command, agent.RealtimeChatEvent{Type: agent.RealtimeChatEventError, Error: message})
	close(command.events)
}

func realtimeSessionEventClosureError(errs <-chan error) error {
	err := realtimeSessionTerminationError(errs)
	if err == nil {
		return nil
	}
	return markRealtimeProviderFailure(err)
}

func realtimeSessionTerminationError(errs <-chan error) error {
	if errs == nil {
		return nil
	}
	select {
	case err, ok := <-errs:
		if ok && err != nil {
			return err
		}
	default:
	}
	return nil
}

// A response that arrived after a newer speech turn can be the manual request
// we meant to supersede, or the automatic reply that won the race. Keep it
// eligible to settle that turn if the provider confirms it refused our request.
type supersededRealtimeResponse struct {
	id                string
	inputTurn         uint64
	terminal, refused bool
}

type realtimeRecallInput struct {
	before time.Time
	itemID string
}

type realtimeTurnState struct {
	recall                    realtimeRecallInput
	recallBeforeSpeech        realtimeRecallInput
	responseInputTurn         uint64
	speechStopExpectsResponse bool
	supersededResponse        supersededRealtimeResponse

	responseActive          bool
	responseTerminalPending bool
	responseID              string
	responseRequestPending  bool
	responseRequestTurn     uint64
	anonymousResponseStale  bool
	retiredResponseIDs      map[string]struct{}
	retiredResponseOrder    []string
	inputSpeechActive       bool
	inputTurnPending        bool
	// Keep interrupted output suppressed independently of input admission.
	bargedInResponseID      string
	bargedInAnonymous       bool
	inputTurnSequence       uint64
	inputTurnTranscriptSeen bool
}

func (s *realtimeTurnState) noteRecallTranscript(itemID string) {
	if s.recall.before.IsZero() {
		s.recall.before = time.Now()
	}
	if itemID != "" {
		s.recall.itemID = itemID
	}
}

// Called only after tool continuations have settled. An interrupted reply
// can finish while the next input is pending, even after speech_stopped
// cleared inputTurnPending on a client-managed endpoint.
func (s *realtimeTurnState) finishRecallInput() {
	s.recallBeforeSpeech = realtimeRecallInput{}
	if !s.inputTurnPending && s.responseInputTurn == s.inputTurnSequence {
		s.recall = realtimeRecallInput{}
	}
}

func (s *realtimeTurnState) canInjectResponse() bool {
	return !s.responseActive && !s.responseTerminalPending && !s.inputSpeechActive && !s.inputTurnPending
}

// responseOwnerTurn identifies which input turn a newly arriving response
// answers before responseStarted mutates request state.
func (s *realtimeTurnState) responseOwnerTurn() uint64 {
	if s.responseRequestPending {
		return s.responseRequestTurn
	}
	return s.inputTurnSequence
}

// ensureInputTurnSequence gives empty/exit transcripts a stable turn id when
// the provider omitted speech_started (for example Gemini Live).
func (s *realtimeTurnState) ensureInputTurnSequence() uint64 {
	if s.inputTurnSequence == 0 {
		s.inputTurnSequence = 1
	}
	return s.inputTurnSequence
}

func (s *realtimeTurnState) responseRequested() {
	s.supersededResponse = supersededRealtimeResponse{}
	s.responseTerminalPending = false
	s.responseRequestPending = true
	s.responseRequestTurn = s.inputTurnSequence
	s.responseInputTurn = s.inputTurnSequence
	s.anonymousResponseStale = false
	s.retireResponseID(s.responseID)
	s.responseActive = true
	s.responseID = ""
}

func (s *realtimeTurnState) speechStarted() {
	if !s.inputSpeechActive {
		s.recallBeforeSpeech = s.recall
		s.recall = realtimeRecallInput{before: time.Now()}
		s.inputTurnSequence++
	}
	s.inputSpeechActive = true
	s.inputTurnPending = true
	if s.responseActive || s.responseTerminalPending {
		if s.responseID != "" {
			s.bargedInResponseID = s.responseID
		} else {
			s.bargedInAnonymous = true
		}
	}
	s.inputTurnTranscriptSeen = false
}

// Keep a valid speech turn pending if the provider will answer it automatically.
func (s *realtimeTurnState) speechStopped(status string) {
	s.inputSpeechActive = false
	if !s.speechStopExpectsResponse || status == "turn_invalid" {
		s.inputTurnPending = false
	}
	if status == "turn_invalid" {
		// The provider rejected this speech as a turn, so roll back the
		// sequence and leave any response that was interrupted eligible to
		// resume.
		if s.inputTurnSequence > 0 {
			s.inputTurnSequence--
		}
		s.recall = s.recallBeforeSpeech
		s.bargedInResponseID = ""
		s.bargedInAnonymous = false
	}
}

func (s *realtimeTurnState) localSpeechStopped() {
	s.inputSpeechActive = false
	// If a response already started while the local gate was active, that
	// response consumed the input turn. Do not create a second pending turn when
	// the trailing silence timer fires.
	if !s.responseActive {
		s.inputTurnPending = true
	}
}

func (s *realtimeTurnState) userTranscriptObserved() bool {
	if s.responseActive && !s.inputTurnPending {
		// A provider may finish refining the input transcript after it has
		// already started the answer. That refinement belongs to the turn that
		// produced the current response, not to a new pending user turn.
		return false
	}
	// A transcript is the first provider-neutral marker of a new turn for
	// adapters whose response events do not carry IDs (Gemini Live).
	s.anonymousResponseStale = false
	s.inputTurnTranscriptSeen = true
	if !s.inputTurnPending {
		s.inputTurnSequence++
	}
	s.inputTurnPending = true
	return true
}

// responseStarted returns false when the event belongs to a response request
// that was superseded by a newer speech turn. The caller must discard that
// response's output and wait for the response created for the current turn.
func (s *realtimeTurnState) responseStarted(responseID string) bool {
	if responseID != "" && responseID == s.responseID && !s.responseRequestPending {
		// A duplicate response.created for an already identified response must
		// not consume a newer input turn that arrived while this response was
		// producing output.
		return false
	}
	staleRequest := s.responseRequestPending && s.responseRequestTurn < s.inputTurnSequence
	// Gemini Live does not attach a response ID to model turns. Once a
	// transcript for the new input turn has arrived, an anonymous response is
	// the provider's answer to that turn rather than the delayed old request.
	if staleRequest && responseID == "" && s.inputTurnTranscriptSeen {
		staleRequest = false
	}
	s.responseRequestPending = false
	s.responseTerminalPending = false
	if staleRequest {
		if s.speechStopExpectsResponse && responseID != "" && s.inputTurnPending && !s.inputSpeechActive {
			s.supersededResponse = supersededRealtimeResponse{id: responseID, inputTurn: s.inputTurnSequence}
		}
		s.retireResponseID(responseID)
		s.anonymousResponseStale = responseID == ""
		s.responseActive = false
		s.responseID = ""
		return false
	}
	s.retireResponseID(s.bargedInResponseID)
	s.responseInputTurn = s.inputTurnSequence
	s.responseActive = true
	s.responseID = responseID
	s.bargedInResponseID = ""
	s.bargedInAnonymous = false
	s.anonymousResponseStale = false
	s.inputTurnPending = false
	return true
}

func (s *realtimeTurnState) responseOutputObserved(responseID string) {
	s.responseInputTurn = s.inputTurnSequence
	s.responseActive = true
	if responseID != "" {
		s.responseID = responseID
	}
	s.inputTurnPending = false
}

func (s *realtimeTurnState) acceptsResponseEvent(responseID string) bool {
	if responseID == "" {
		return !s.anonymousResponseStale && !s.bargedInAnonymous
	}
	if s.isRetiredResponseID(responseID) {
		return false
	}
	if s.bargedInResponseID == responseID {
		return false
	}
	if s.responseID != "" && s.responseID != responseID {
		return false
	}
	// Once a new input turn has started, output carrying the previous response
	// ID is late output from the interrupted answer. It must not leak into chat
	// text or the assistant transcript while playback is suppressed.
	if s.responseID == responseID && s.inputTurnPending {
		return false
	}
	return true
}

func (s *realtimeTurnState) finishSupersededResponse(responseID string) bool {
	if responseID == "" || responseID != s.supersededResponse.id {
		return false
	}
	s.supersededResponse.terminal = true
	return s.settleSupersededResponse()
}

func (s *realtimeTurnState) rejectSupersededResponse(responseID string) bool {
	if s.supersededResponse.id == "" || (responseID != "" && responseID != s.supersededResponse.id) {
		return false
	}
	s.supersededResponse.refused = true
	return s.settleSupersededResponse()
}

func (s *realtimeTurnState) settleSupersededResponse() bool {
	response := s.supersededResponse
	if !response.terminal || !response.refused {
		return false
	}
	s.supersededResponse = supersededRealtimeResponse{}
	if response.inputTurn == s.inputTurnSequence {
		s.inputTurnPending = false
	}
	return true
}

func (s *realtimeTurnState) responseFinished(responseID string) bool {
	if responseID == "" && s.anonymousResponseStale {
		return false
	}
	if s.isRetiredResponseID(responseID) {
		return false
	}
	if responseID == "" && !s.responseActive && !s.responseTerminalPending && s.responseID == "" && s.inputTurnPending {
		// Gemini can complete an input turn without emitting a separate
		// response.created event when no model output was produced.
		s.responseInputTurn = s.inputTurnSequence
		s.inputTurnPending = false
		return true
	}
	// An interrupted response may still deliver its terminal event. Keep that
	// event eligible for the old response cleanup until another response is
	// requested, which retires the old ID above.
	if !s.responseActive && !s.responseTerminalPending && s.responseID == "" {
		return false
	}
	if s.responseID != "" && responseID != "" && responseID != s.responseID {
		return false
	}
	s.retireResponseID(s.responseID)
	s.retireResponseID(responseID)
	s.responseActive = false
	s.responseTerminalPending = false
	s.responseRequestPending = false
	s.responseID = ""
	return true
}

func (s *realtimeTurnState) responseInterrupted() {
	if s.responseID != "" {
		s.bargedInResponseID = s.responseID
	} else if s.responseActive || s.responseTerminalPending {
		s.bargedInAnonymous = true
	}
	s.responseTerminalPending = s.responseTerminalPending || s.responseActive || s.responseID != ""
	s.responseActive = false
}

func (s *realtimeTurnState) isRetiredResponseID(responseID string) bool {
	if responseID == "" || len(s.retiredResponseIDs) == 0 {
		return false
	}
	_, ok := s.retiredResponseIDs[responseID]
	return ok
}

func (s *realtimeTurnState) retireResponseID(responseID string) {
	if responseID == "" {
		return
	}
	if s.retiredResponseIDs == nil {
		s.retiredResponseIDs = make(map[string]struct{})
	}
	if _, exists := s.retiredResponseIDs[responseID]; exists {
		return
	}
	if len(s.retiredResponseOrder) >= maxRetiredRealtimeResponseIDs {
		oldest := s.retiredResponseOrder[0]
		delete(s.retiredResponseIDs, oldest)
		s.retiredResponseOrder = s.retiredResponseOrder[1:]
	}
	s.retiredResponseIDs[responseID] = struct{}{}
	s.retiredResponseOrder = append(s.retiredResponseOrder, responseID)
}

func interruptRealtimeResponse(ctx context.Context, responseActive bool, interrupter realtimevoice.ResponseInterrupter, interruption realtimevoice.ResponseInterruption) error {
	if !responseActive || interrupter == nil {
		return nil
	}
	return interrupter.Interrupt(ctx, interruption)
}

// cancelRealtimeOutputForPolicy drops in-flight provider/local output for an
// empty transcript or a local conversation-exit phrase. awaitingProvider is
// true only when an interrupt was actually sent and the caller must wait for a
// terminal event. If responseActive is already false (for example after
// EventInterruption), or the provider cannot interrupt, do not set
// cancelPending: that would hang a local exit on an ack that never arrives.
func cancelRealtimeOutputForPolicy(
	ctx context.Context,
	turnState *realtimeTurnState,
	cancelPending *bool,
	startCancelAckTimer func(),
	cancelForegroundTools func(string),
	canInterrupt bool,
	responseInterrupter realtimevoice.ResponseInterrupter,
	playback *realtimePlaybackState,
	playbackAudio realtimePlaybackAudio,
	outputFormat agent.AudioFormat,
	semanticEmitter *realtimeSemanticEmitter,
	watchdog *realtimeResponseWatchdog,
	reason string,
) (awaitingProvider bool, err error) {
	if turnState == nil || cancelPending == nil || *cancelPending {
		return false, nil
	}
	if !turnState.responseActive && !turnState.responseTerminalPending && !turnState.responseRequestPending {
		return false, nil
	}
	// Only wait for a provider terminal when an interrupt was actually sent.
	// After EventInterruption, responseActive is already false while
	// responseTerminalPending may still be set; starting an ack timer then
	// would hang a local exit until Gemini's cancel timeout errors the session.
	sentProviderInterrupt := canInterrupt && turnState.responseActive
	if sentProviderInterrupt {
		if err := interruptRealtimeResponse(ctx, true, responseInterrupter, playback.responseInterruption(outputFormat)); err != nil {
			return false, markRealtimeProviderFailure(fmt.Errorf("interrupt realtime provider response (%s): %w", reason, err))
		}
	}
	if err := playback.interrupt(playbackAudio, outputFormat); err != nil {
		return false, fmt.Errorf("interrupt realtime playback (%s): %w", reason, err)
	}
	if semanticEmitter != nil {
		semanticEmitter.invalidateOutput()
	}
	if cancelForegroundTools != nil {
		cancelForegroundTools(turnState.responseID)
	}
	turnState.responseInterrupted()
	turnState.responseTerminalPending = true
	if watchdog != nil {
		watchdog.progress()
	}
	if sentProviderInterrupt {
		*cancelPending = true
		if startCancelAckTimer != nil {
			startCancelAckTimer()
		}
		logging.Infof("agent", "realtime", "Canceled in-flight response for turn policy: reason=%s response_id=%s awaiting_provider=true", reason, turnState.responseID)
		return true, nil
	}
	logging.Infof("agent", "realtime", "Dropped local in-flight response for turn policy without provider interrupt: reason=%s response_id=%s", reason, turnState.responseID)
	return false, nil
}

// restoreRealtimePlaybackAfterInvalidTurn resumes an answer that server VAD
// kept alive after rejecting a short interruption as turn_invalid. The daemon
// has already stopped and suppressed playback on speech_started, so the next
// audio delta must reopen the low-latency playback session.
func restoreRealtimePlaybackAfterInvalidTurn(state *realtimeTurnState, playback *realtimePlaybackState, audio realtimePlaybackAudio, format agent.AudioFormat) error {
	if state == nil || playback == nil || !state.responseActive || !playback.suppressDeltas {
		return nil
	}
	return playback.beginResponse(audio, format)
}

func ensureImplicitRealtimeResponse(
	active *bool,
	assistantPersisted *bool,
	responseText *strings.Builder,
	responseTranscript *strings.Builder,
	playback *realtimePlaybackState,
	audio realtimePlaybackAudio,
	format agent.AudioFormat,
) error {
	if active == nil || assistantPersisted == nil || responseText == nil || responseTranscript == nil || playback == nil {
		return errors.New("realtime response state is unavailable")
	}
	if *active && !playback.suppressDeltas {
		return nil
	}
	*active = true
	*assistantPersisted = false
	responseText.Reset()
	responseTranscript.Reset()
	// A reply started by its audio has no response-start event to clear the
	// previous reply's preview.
	if adapter, ok := audio.(realtimePlaybackAudioAdapter); ok {
		agent.SetPlaybackPreview(adapter.backend, "")
	}
	if err := playback.beginResponse(audio, format); err != nil {
		return err
	}
	return nil
}

func recordRealtimeFinalTranscript(text string, responseTranscript, chatText, chatTranscript *strings.Builder) bool {
	if responseTranscript == nil || chatText == nil || chatTranscript == nil {
		return false
	}
	if responseTranscript.Len() == 0 {
		responseTranscript.WriteString(text)
	}
	if chatText.Len() == 0 && chatTranscript.Len() == 0 && strings.TrimSpace(text) != "" {
		chatTranscript.WriteString(text)
		return true
	}
	return false
}

func agentTaskNotifications(tasks *agenttask.Manager) <-chan struct{} {
	if tasks == nil {
		return nil
	}
	return tasks.TerminalNotifications()
}

func agentTaskUserActionNotifications(tasks *agenttask.Manager) <-chan struct{} {
	if tasks == nil {
		return nil
	}
	return tasks.UserActionNotifications()
}

func chatBridgeHasPending(bridge *realtimeChatBridge) bool {
	return bridge != nil && len(bridge.commands) > 0
}

// realtimeChatPending reports whether an explicit /api/chat request is waiting
// to start: either still unread on the bridge, or already selected off the
// bridge and parked in queuedChat until the active response completes.
func realtimeChatPending(bridge *realtimeChatBridge, queued *realtimeChatCommand) bool {
	return chatBridgeHasPending(bridge) || queued != nil
}

func hasSuppressedNotificationResponse(responses map[string]struct{}, responseID string) bool {
	if responseID == "" {
		return false
	}
	_, ok := responses[responseID]
	return ok
}

func markSuppressedRealtimeNotificationResponse(responseID string, pending *bool, responses map[string]struct{}) {
	if responseID != "" {
		responses[responseID] = struct{}{}
		return
	}
	if pending != nil {
		*pending = true
	}
}

func bindSuppressedRealtimeNotificationResponse(responseID string, pending *bool, responses map[string]struct{}) bool {
	if pending != nil && *pending && responseID != "" {
		responses[responseID] = struct{}{}
		*pending = false
		return true
	}
	return hasSuppressedNotificationResponse(responses, responseID)
}

// formatRealtimeTaskUpdates describes tasks for the foreground model. unheard
// marks updates sent before that did not reach the user in full.
func formatRealtimeTaskUpdates(tasks []agenttask.Task, unheard map[string]realtimeRetelling) string {
	var output strings.Builder
	output.WriteString("Private work-status update for the assistant. Present these outcomes naturally as your own work; never mention agents, background execution, queues, orchestration, tools, or task IDs. For pending_user_action, explain what the user must do on the device, ask them to say when it is complete, and then continue using the internal response action:\n")
	for _, task := range tasks {
		output.WriteString("- " + formatRealtimeTaskLine(task))
		switch unheard[task.ID] {
		case realtimeRetell:
			output.WriteString(" not_heard=true (your earlier report of this was cut off and the user may have missed most of it; tell it again briefly)")
		case realtimeAskToRetell:
			output.WriteString(" not_heard=true (your earlier report of this was cut off and it is unclear whether the user still wants it; only ask briefly whether they want to hear it now, without telling it, and tell it if they say yes)")
		}
		output.WriteByte('\n')
	}
	return strings.TrimSpace(output.String())
}

// realtimeRequeue is why an update sent to the provider goes back to the
// queue without the user speaking over it.
type realtimeRequeue uint8

const (
	// realtimeRequeueUnplayed: the user spoke before any of it played.
	realtimeRequeueUnplayed realtimeRequeue = iota
	// realtimeRequeueMuted: some of its speech was muted, or dropped by speech
	// the provider then rejected as a turn; it is told again once the speaker
	// is unmuted.
	realtimeRequeueMuted
	// realtimeRequeueFailed: the response failed or did not finish playing.
	realtimeRequeueFailed
)

// realtimeInterruptedVerdict is the decision on the user's words over the
// results in tasks.
type realtimeInterruptedVerdict struct {
	tasks   []agenttask.Task
	verdict agent.InterruptedReportVerdict
}

// withoutRealtimeTasks returns tasks without those in remove.
func withoutRealtimeTasks(tasks, remove []agenttask.Task) []agenttask.Task {
	ids := make(map[string]struct{}, len(remove))
	for _, task := range remove {
		ids[task.ID] = struct{}{}
	}
	var kept []agenttask.Task
	for _, task := range tasks {
		if _, ok := ids[task.ID]; !ok {
			kept = append(kept, task)
		}
	}
	return kept
}

// realtimeAudioDuration is how long size bytes of format take to play.
func realtimeAudioDuration(size int64, format agent.AudioFormat) time.Duration {
	bytesPerSecond := int64(format.SampleRate) * int64(format.Channels) * int64(format.BitWidth) / 8
	if bytesPerSecond <= 0 || size <= 0 {
		return 0
	}
	return time.Duration(size) * time.Second / time.Duration(bytesPerSecond)
}

// realtimeRetelling is how an update the user did not hear in full is
// brought back.
type realtimeRetelling string

const (
	realtimeRetell      realtimeRetelling = "retell"
	realtimeAskToRetell realtimeRetelling = "ask"
)

// formatInterruptedTaskUpdatesNote tells the model that the user spoke over
// its report of these results. It joins the conversation without asking for
// a response, so the reply to the user's words reads it. That reply answers
// them only: whether to tell the result again is decided from their words,
// and it is delivered afterwards as an update of its own.
func formatInterruptedTaskUpdatesNote(tasks []agenttask.Task) string {
	var output strings.Builder
	output.WriteString("Private note for the assistant: the user spoke while you were telling them the result below, so they may have missed some or most of it. " +
		"Reply only to what they say now and do not go back to the result in this reply; if they still want it, you will be asked to tell it afterwards.\n")
	for _, task := range tasks {
		output.WriteString("- " + formatRealtimeTaskLine(task) + "\n")
	}
	return strings.TrimSpace(output.String())
}

// decideRealtimeInterruptedResult judges from the user's words over a result
// whether they want the rest. A variable so tests can answer for the models.
var decideRealtimeInterruptedResult = func(ctx context.Context, runtime *agent.Runtime, words, report string) agent.InterruptedReportVerdict {
	if runtime == nil {
		return agent.InterruptedReportUnsure
	}
	return runtime.DecideInterruptedReport(ctx, words, report)
}

// realtimeTaskAwaitsUserAction reports whether an update asks the user to act
// on the device (request_user_action), which the task waits for.
func realtimeTaskAwaitsUserAction(task agenttask.Task) bool {
	return task.Status == agenttask.StatusRunning && task.PendingUserAction != nil
}

// restoreRealtimeTaskUpdates returns updates the user has not heard to the
// task manager's queue so a later response delivers them.
func restoreRealtimeTaskUpdates(tasks *agenttask.Manager, updates []agenttask.Task) {
	var terminal, actions []agenttask.Task
	for _, task := range updates {
		// Only a running task can be waiting for a user action; a terminal
		// snapshot is always a result update.
		if realtimeTaskAwaitsUserAction(task) {
			actions = append(actions, task)
		} else {
			terminal = append(terminal, task)
		}
	}
	tasks.RestoreTerminalTasks(terminal)
	tasks.RestoreUserActionTasks(actions)
	logging.Infof("agent", "realtime", "Task updates returned to the queue: terminal=%d user_action=%d", len(terminal), len(actions))
}

// formatRealtimeTaskLine renders one task as a work update states it.
func formatRealtimeTaskLine(task agenttask.Task) string {
	line := fmt.Sprintf("task_id=%s status=%s task=%q", task.ID, task.Status, limitRealtimeTaskField(task.Prompt, 300))
	if task.Result != "" {
		line += fmt.Sprintf(" result=%q", limitRealtimeTaskField(task.Result, 2000))
	}
	if task.Error != "" {
		line += fmt.Sprintf(" error=%q", limitRealtimeTaskField(task.Error, 500))
	}
	if task.PendingUserAction != nil {
		if task.PendingUserAction.ID != "" {
			line += fmt.Sprintf(" action_id=%s goal_revision=%d", task.PendingUserAction.ID, task.GoalRevision)
		}
		line += fmt.Sprintf(" pending_user_action={reason:%q details:%q suggested_action:%q}",
			task.PendingUserAction.Reason,
			task.PendingUserAction.Details,
			task.PendingUserAction.SuggestedAction)
	}
	return line
}

func appendRealtimeUserMessage(manager *contextmanager.ContextManager, content string) error {
	content = strings.TrimSpace(content)
	if manager == nil || content == "" {
		return nil
	}
	return manager.AppendMessage(messages.Message{Role: messages.MessageRoleUser, Content: content})
}

func appendRealtimeNoticeMessage(manager *contextmanager.ContextManager, content string) error {
	content = strings.TrimSpace(content)
	if manager == nil || content == "" {
		return nil
	}
	return manager.AppendMessage(messages.Message{Role: messages.MessageRoleNotice, Content: content})
}

func appendRealtimeAssistantMessage(manager *contextmanager.ContextManager, content string, usage *messages.Usage) error {
	content = strings.TrimSpace(content)
	if manager == nil || content == "" {
		return nil
	}
	return manager.AppendMessage(messages.Message{Role: messages.MessageRoleAssistant, Content: content, Usage: usage})
}

// appendRealtimeToolExecution persists the protocol pair only after the tool
// has produced an output, so an interrupted call cannot remain in user context.
// A visual tool's result is stored as the backend loop stores it: the tool
// result without the image, followed by a state message with the image as an
// attachment, whichever model is in use.
func appendRealtimeToolExecution(manager *contextmanager.ContextManager, call realtimevoice.Event, output string, visual *agent.VisualToolObservation) error {
	if manager == nil {
		return nil
	}
	if visual != nil {
		output = visual.ToolContent()
	}
	pair := []messages.Message{
		{
			Role: messages.MessageRoleToolCall,
			ToolCalls: []messages.ToolCall{{
				ID:        strings.TrimSpace(call.CallID),
				Name:      strings.TrimSpace(call.Name),
				Arguments: strings.TrimSpace(call.Arguments),
			}},
		},
		{
			Role: messages.MessageRoleToolResult,
			ToolResults: []messages.ToolResult{{
				ToolCallID: strings.TrimSpace(call.CallID),
				Name:       strings.TrimSpace(call.Name),
				Content:    output,
			}},
		},
	}
	if visual != nil {
		pair = append(pair, visual.StateMessages(manager)...)
	}
	return manager.AppendMessages(pair)
}

// realtimeSessionTimezone is the zone for every clock a realtime session
// shows: the opening time, the replayed time state, and the time tool. It is
// the phone's zone when the companion app reported one, else the configured
// zone.
func realtimeSessionTimezone(cfg agent.Config, bridge *agent.PhoneBridge) string {
	if tz := bridge.CompanionAppFacts().TimeZone; tz != "" {
		return tz
	}
	return cfg.TimezoneOrDefault()
}

// realtimeInstructionsWithSessionTime tells the provider when the session
// opened. Realtime sessions get no per-turn state, so without it the model
// knows neither the date nor that time has passed since earlier turns.
func realtimeInstructionsWithSessionTime(instructions string, now time.Time, timezone string) string {
	return strings.TrimSpace(instructions) + "\n\nThis conversation session opened at " + agent.ControllerTimeState(now, timezone) +
		". Use get_current_time for the exact time later in the session."
}

// lastRealtimeMessageTime returns when the latest non-system message was
// written, or the zero time when there is none.
func lastRealtimeMessageTime(recent []messages.Message) time.Time {
	var last time.Time
	for _, message := range recent {
		if message.Role != messages.MessageRoleSystem && message.Timestamp.After(last) {
			last = message.Timestamp
		}
	}
	return last
}

// realtimeReplayTimeState tells the model when the earlier conversation ended
// and what time it is now, so it can tell a reconnect from a conversation
// resumed later. restored reports whether those messages were replayed.
func realtimeReplayTimeState(last, now time.Time, timezone string, restored bool, work []string) string {
	elapsed := now.Sub(last).Round(time.Minute)
	if elapsed < 0 {
		elapsed = 0
	}
	lead := "The messages above are restored from the earlier conversation."
	if !restored {
		lead = "The earlier conversation above ended long ago and is shown only as an old transcript."
	}
	state := lead + "\n" +
		"last_message_time: " + agent.ControllerTimeState(last, timezone) + "\n" +
		"current_time: " + agent.ControllerTimeState(now, timezone) + "\n" +
		"elapsed: " + elapsed.String()
	for _, line := range work {
		state += "\nwork: " + line
	}
	return util.STag("state", state)
}

// replayedRealtimeWork describes, as of now, each piece of work started in the
// restored turns. Those turns show only that it was accepted; it may since have
// been stopped from a screen, which tells the conversation nothing, or lost to
// a restart, since tasks live in memory. Without this the model reports work
// as still in progress, or reports old work as new.
func replayedRealtimeWork(recent []messages.Message, tasks *agenttask.Manager) []string {
	if tasks == nil {
		return nil
	}
	var work []string
	for _, message := range recent {
		if message.Role != messages.MessageRoleToolResult {
			continue
		}
		for _, result := range message.ToolResults {
			if result.Name != realtimeCreateTaskTool {
				continue
			}
			var created agenttask.Task
			if json.Unmarshal([]byte(result.Content), &created) != nil || created.ID == "" {
				continue
			}
			current, ok := tasks.Query(created.ID)
			if !ok {
				goal := strconv.Quote(limitRealtimeTaskField(created.Prompt, 300))
				if realtimeTaskOutcomeRecorded(recent, created.ID) {
					work = append(work, goal+" finished and its result was reported earlier; it is not running.")
				} else {
					work = append(work, goal+" stopped without a result when the device restarted; it is not running.")
				}
				continue
			}
			// The goal may have been replaced since it was created.
			goal := strconv.Quote(limitRealtimeTaskField(current.Prompt, 300))
			switch current.Status {
			case agenttask.StatusCancelled:
				work = append(work, goal+" was stopped; it is not running.")
			case agenttask.StatusCancelling:
				work = append(work, goal+" is being stopped; the stop is not confirmed yet.")
			default:
				work = append(work, goal+" status="+string(current.Status)+".")
			}
		}
	}
	return work
}

// realtimeTaskOutcomeRecorded reports whether the restored turns hold a
// finished result for the task: a work update or a query result giving that
// task a terminal status. Tasks live in memory, so after a restart this is the
// only sign that the work finished. A work update for a task waiting on the
// user is not a result.
func realtimeTaskOutcomeRecorded(recent []messages.Message, taskID string) bool {
	for _, message := range recent {
		switch message.Role {
		case messages.MessageRoleNotice:
			for _, status := range realtimeTaskOutcomeStatuses {
				if strings.Contains(message.Content, "- task_id="+taskID+" status="+string(status)+" ") {
					return true
				}
			}
		case messages.MessageRoleToolResult:
			for _, task := range realtimeQueriedTaskOutcomes(message) {
				if task.ID == taskID {
					return true
				}
			}
		}
	}
	return false
}

// realtimeTaskOutcomeStatuses are the statuses that give a task its result.
var realtimeTaskOutcomeStatuses = []agenttask.Status{agenttask.StatusCompleted, agenttask.StatusFailed, agenttask.StatusCancelled}

// Only successful queries report outcomes. An invalid ID returns candidate
// statuses, not the results the foreground would need to report them.
func realtimeQueriedTaskOutcomes(message messages.Message) []agenttask.Task {
	var outcomes []agenttask.Task
	for _, result := range message.ToolResults {
		if result.Name != realtimeQueryTaskTool {
			continue
		}
		var listed struct {
			Error string           `json:"error"`
			Tasks []agenttask.Task `json:"tasks"`
		}
		if json.Unmarshal([]byte(result.Content), &listed) != nil || listed.Error != "" {
			continue
		}
		for _, task := range listed.Tasks {
			if slices.Contains(realtimeTaskOutcomeStatuses, task.Status) {
				outcomes = append(outcomes, task)
			}
		}
	}
	return outcomes
}

// realtimeEarlierConversation renders turns from a conversation that ended
// long ago as one dated transcript. Replayed as live turns they would steer the model into
// resuming an old topic.
func realtimeEarlierConversation(recent []messages.Message, timezone string) string {
	var lines []string
	var lastDate string
	for _, message := range recent {
		before := len(lines)
		content := strings.TrimSpace(message.Content)
		switch message.Role {
		case messages.MessageRoleUser:
			if content != "" {
				lines = append(lines, "user: "+content)
			}
		case messages.MessageRoleAssistant:
			if content != "" {
				lines = append(lines, "assistant: "+content)
			}
		case messages.MessageRoleNotice:
			// A work update opens with instructions for the live turn. Only its
			// task lines belong in the transcript.
			for _, line := range strings.Split(content, "\n") {
				if task, ok := strings.CutPrefix(strings.TrimSpace(line), "- "); ok && strings.HasPrefix(task, "task_id=") {
					lines = append(lines, "work update: "+task)
				}
			}
		case messages.MessageRoleToolResult:
			// A queried result may be the only copy of a task's outcome, as
			// when the device restarted before the reply was stored. Tool
			// calls themselves are not restored.
			for _, task := range realtimeQueriedTaskOutcomes(message) {
				lines = append(lines, "work update: "+formatRealtimeTaskLine(task))
			}
		}
		if len(lines) > before && !message.Timestamp.IsZero() {
			date := agent.ConfiguredTime(message.Timestamp, timezone).Format("2006-01-02")
			if date != lastDate {
				lines[before] = date + "\n" + lines[before]
				lastDate = date
			}
		}
	}
	if len(lines) == 0 {
		return ""
	}
	return util.STag("earlier_conversation", "An old conversation, kept for reference only. It is finished: do not resume, repeat, or report anything from it unless the user brings it up.\n"+strings.Join(lines, "\n"))
}

func replayRealtimeContext(ctx context.Context, session realtimevoice.ContextReplayer, manager *contextmanager.ContextManager, tasks *agenttask.Manager, imageInput bool, now time.Time, timezone string) error {
	if session == nil || manager == nil {
		return nil
	}
	recent := recentRealtimeContextMessages(manager.MessageListDump().Messages, realtimeContextReplayTurns)
	last := lastRealtimeMessageTime(recent)
	if last.IsZero() {
		return nil
	}
	work := replayedRealtimeWork(recent, tasks)
	reference := func(content string) realtimevoice.ContextItem {
		return realtimevoice.ContextItem{Type: "message", Role: "user", Content: content, ReplayReference: true}
	}
	if now.Sub(last) > realtimeContextReplayGap {
		var items []realtimevoice.ContextItem
		if earlier := realtimeEarlierConversation(recent, timezone); earlier != "" {
			items = append(items, reference(earlier))
		}
		items = append(items, reference(realtimeReplayTimeState(last, now, timezone, false, work)))
		return session.ReplayContext(ctx, items)
	}
	toolStates := realtimeToolStateMessages(recent)
	// Only the latest image is replayed: earlier screens are stale, and
	// replaying every one would grow each restored context.
	latestImage := -1
	if imageInput {
		for i, message := range recent {
			if message.Role == messages.MessageRoleState && realtimeStateHasImage(message) {
				latestImage = i
			}
		}
	}
	var items []realtimevoice.ContextItem
	for i, message := range recent {
		content := strings.TrimSpace(message.Content)
		if message.Role == messages.MessageRoleSystem {
			continue
		}
		if message.Role == messages.MessageRoleState {
			text, images := replayedRealtimeState(manager, message, imageInput, i == latestImage)
			if toolStates[i] {
				// A state message that follows a tool result carries that
				// result's image and is replayed with it.
				item := &items[len(items)-1]
				item.Output = strings.TrimSpace(item.Output + "\n" + text)
				item.Images = append(item.Images, images...)
			} else if text != "" || len(images) > 0 {
				items = append(items, realtimevoice.ContextItem{Type: "message", Role: "user", Content: text, Images: images})
			}
			continue
		}
		if message.Role == messages.MessageRoleToolCall {
			for _, call := range message.ToolCalls {
				items = append(items, realtimevoice.ContextItem{Type: "function_call", CallID: call.ID, Name: call.Name, Arguments: call.Arguments})
			}
			continue
		}
		if message.Role == messages.MessageRoleToolResult {
			for _, result := range message.ToolResults {
				items = append(items, realtimevoice.ContextItem{Type: "function_call_output", CallID: result.ToolCallID, Output: result.Content})
			}
			continue
		}
		if content == "" {
			continue
		}
		role := "user"
		switch message.Role {
		case messages.MessageRoleAssistant:
			role = "assistant"
		case messages.MessageRoleNotice:
			// Realtime providers have no notice role. The tag keeps an
			// earlier work update from reading as something the user said.
			items = append(items, reference(util.STag("notice", content)))
			continue
		}
		items = append(items, realtimevoice.ContextItem{Type: "message", Role: role, Content: content})
	}
	if len(items) > 0 {
		items = append(items, reference(realtimeReplayTimeState(last, now, timezone, true, work)))
	}
	return session.ReplayContext(ctx, items)
}

// realtimeToolStateMessages marks the state messages that follow a tool
// result, directly or after another such state message.
func realtimeToolStateMessages(recent []messages.Message) map[int]bool {
	marked := make(map[int]bool)
	afterToolResult := false
	for i, message := range recent {
		switch message.Role {
		case messages.MessageRoleSystem:
		case messages.MessageRoleToolResult:
			afterToolResult = len(message.ToolResults) > 0
		case messages.MessageRoleState:
			marked[i] = afterToolResult
		default:
			afterToolResult = false
		}
	}
	return marked
}

func realtimeStateHasImage(message messages.Message) bool {
	for _, attachment := range message.Attachments {
		if strings.HasPrefix(strings.ToLower(attachment.MIMEType), "image/") {
			return true
		}
	}
	return false
}

// replayedRealtimeState restores a state message for replay: its images for
// the latest image of a model that accepts images, otherwise its caption with
// a placeholder for each image.
func replayedRealtimeState(manager *contextmanager.ContextManager, state messages.Message, imageInput, latest bool) (string, []realtimevoice.Image) {
	caption := strings.TrimSpace(state.Content)
	if !realtimeStateHasImage(state) {
		if caption == "" {
			return "", nil
		}
		return util.STag("state", caption), nil
	}
	if imageInput && latest {
		var images []realtimevoice.Image
		for _, attachment := range state.Attachments {
			if !strings.HasPrefix(strings.ToLower(attachment.MIMEType), "image/") {
				continue
			}
			data, err := manager.ReadAttachment(filepath.Base(attachment.FilePath))
			if err != nil || len(data) == 0 {
				logging.Warnf("agent", "realtime", "Replay omitted a stored image: %v", err)
				continue
			}
			images = append(images, realtimevoice.Image{Caption: caption, MIMEType: attachment.MIMEType, Data: data})
		}
		if len(images) > 0 {
			return "", images
		}
	}
	reason := agent.ImageOmittedModelUnsupported
	if imageInput {
		reason = agent.ImageOmittedNotReplayed
	}
	return agent.ToolResultWithOmittedImages("", []string{caption}, reason), nil
}

func recentRealtimeContextMessages(all []messages.Message, maxTurns int) []messages.Message {
	// A turn starts at a user message and owns every following assistant,
	// tool-call, and tool-result message until the next user message. Slice only
	// at these boundaries so a tool call can never be replayed without its
	// matching result (or vice versa).
	if len(all) == 0 || maxTurns <= 0 {
		return nil
	}
	userCount := 0
	for _, message := range all {
		if message.Role == messages.MessageRoleUser {
			userCount++
		}
	}
	if userCount <= maxTurns {
		return all
	}
	cutoff := userCount - maxTurns
	seen := 0
	start := len(all)
	for i, message := range all {
		if message.Role != messages.MessageRoleUser {
			continue
		}
		if seen == cutoff {
			start = i
			break
		}
		seen++
	}
	// A user turn's state message is stored before the user message, so it
	// starts the turn with it. State that follows a tool result belongs to
	// that earlier turn and is left out with it.
	first := start
	for first > 0 && all[first-1].Role == messages.MessageRoleState {
		first--
	}
	if first == 0 || all[first-1].Role != messages.MessageRoleToolResult {
		start = first
	}
	return all[start:]
}

// rotateRealtimeContextForReplay makes the durable session match the context
// restored into a new provider session. Keeping the shortened context under
// the old session ID would violate the invariant that one session identifies
// one conversation context.
func rotateRealtimeContextForReplay(manager *contextmanager.ContextManager, maxTurns int) (*contextmanager.ContextManager, error) {
	if manager == nil {
		return nil, nil
	}
	all := manager.MessageListDump().Messages
	recent := recentRealtimeContextMessages(all, maxTurns)
	if len(recent) == len(all) {
		return manager, nil
	}
	parentSessionID := manager.GetSessionID()
	retained := make([]messages.Message, 0, len(recent)+1)
	if len(all) > 0 && all[0].Role == messages.MessageRoleSystem {
		retained = append(retained, all[0])
	}
	retained = append(retained, recent...)
	revision, err := contextmanager.NewContextManagerRevisionFromMessageList(manager, retained)
	if err != nil {
		return nil, err
	}
	if err := manager.Activate(revision); err != nil {
		return nil, err
	}
	logging.Warnf("agent", "realtime", "Rotated user context after replay truncation: parent=%s session=%s retained_messages=%d",
		parentSessionID, revision.GetSessionID(), len(retained))
	return manager, nil
}

func limitRealtimeTaskField(value string, maxRunes int) string {
	runes := []rune(strings.TrimSpace(value))
	if len(runes) <= maxRunes {
		return string(runes)
	}
	return string(runes[:maxRunes]) + "…"
}

type realtimePlaybackAudio interface {
	StartPlayback(agent.AudioFormat) (*agent.PlaybackStartResult, error)
	WritePlayChunk(uint64, []byte, bool) error
	StopPlayback(uint64) error
}

type realtimePlaybackAudioAdapter struct {
	backend tts.AudioServiceBackend
}

// silentRealtimePlayback discards reply audio, for sessions without a
// speaker: realtime-text benchmarks and text sessions.
type silentRealtimePlayback struct{ next uint64 }

func (p *silentRealtimePlayback) StartPlayback(tts.AudioFormat) (uint64, error) {
	p.next++
	return p.next, nil
}
func (*silentRealtimePlayback) WritePlayChunk(uint64, []byte, bool) error { return nil }
func (*silentRealtimePlayback) StopPlayback(uint64) error                 { return nil }

type realtimePlaybackDrainWaiter interface {
	WaitForPlaybackDrain(context.Context) error
}

func (a realtimePlaybackAudioAdapter) StartPlayback(format agent.AudioFormat) (*agent.PlaybackStartResult, error) {
	if a.backend == nil {
		return nil, errors.New("realtime playback backend is unavailable")
	}
	sessionID, err := a.backend.StartPlayback(tts.AudioFormat{
		SampleRate: int(format.SampleRate),
		Channels:   int(format.Channels),
		BitWidth:   int(format.BitWidth),
	})
	if err != nil {
		return nil, err
	}
	return &agent.PlaybackStartResult{SessionID: sessionID}, nil
}

func (a realtimePlaybackAudioAdapter) WritePlayChunk(sessionID uint64, data []byte, final bool) error {
	return a.backend.WritePlayChunk(sessionID, data, final)
}

func (a realtimePlaybackAudioAdapter) StopPlayback(sessionID uint64) error {
	err := a.backend.StopPlayback(sessionID)
	if err == nil {
		return nil
	}
	message := strings.ToLower(err.Error())
	if strings.Contains(message, "session_not_found") || strings.Contains(message, "session not found") {
		return nil
	}
	return err
}

func (a realtimePlaybackAudioAdapter) WaitForPlaybackDrain(ctx context.Context) error {
	if _, silent := a.backend.(*silentRealtimePlayback); silent {
		return nil
	}
	if waiter, ok := a.backend.(realtimePlaybackDrainWaiter); ok {
		return waiter.WaitForPlaybackDrain(ctx)
	}
	return errors.New("realtime playback backend cannot confirm drain")
}

type realtimePlaybackState struct {
	session        *agent.PlaybackStartResult
	suppressDeltas bool
	finalized      bool
	itemID         string
	submittedBytes int64
	itemStartedAt  time.Time
	now            func() time.Time
	// Host players consume a finalized WAV response, while audio_service keeps
	// one low-latency PCM session open across responses.
	finalizeResponses bool
}

const realtimePlaybackChunkBytes = 4096

func (p *realtimePlaybackState) open(audio realtimePlaybackAudio, format agent.AudioFormat) error {
	if p.session != nil {
		return nil
	}
	session, err := audio.StartPlayback(format)
	if err != nil {
		return err
	}
	p.session = session
	return nil
}

func (p *realtimePlaybackState) append(audio realtimePlaybackAudio, format agent.AudioFormat, pcm []byte) error {
	return p.appendItem(audio, format, "", pcm)
}

func (p *realtimePlaybackState) appendItem(audio realtimePlaybackAudio, format agent.AudioFormat, itemID string, pcm []byte) error {
	if p.suppressDeltas || len(pcm) == 0 {
		return nil
	}
	if err := p.open(audio, format); err != nil {
		return err
	}
	for offset := 0; offset < len(pcm); offset += realtimePlaybackChunkBytes {
		end := offset + realtimePlaybackChunkBytes
		if end > len(pcm) {
			end = len(pcm)
		}
		if err := audio.WritePlayChunk(p.session.SessionID, pcm[offset:end], false); err != nil {
			return err
		}
		if itemID != "" && p.itemID != itemID {
			p.itemID = itemID
			p.submittedBytes = 0
			p.itemStartedAt = p.currentTime()
		} else if itemID != "" && p.itemStartedAt.IsZero() {
			p.itemStartedAt = p.currentTime()
		}
		p.submittedBytes += int64(end - offset)
	}
	return nil
}

func (p *realtimePlaybackState) responseInterruption(format agent.AudioFormat) realtimevoice.ResponseInterruption {
	bytesPerSecond := int64(format.SampleRate) * int64(format.Channels) * int64(format.BitWidth) / 8
	submittedDuration := time.Duration(0)
	if bytesPerSecond > 0 {
		submittedDuration = time.Duration(p.submittedBytes) * time.Second / time.Duration(bytesPerSecond)
	}
	playedDuration := submittedDuration
	if !p.itemStartedAt.IsZero() {
		playedDuration = p.currentTime().Sub(p.itemStartedAt)
		if playedDuration < 0 {
			playedDuration = 0
		}
		if playedDuration > submittedDuration {
			playedDuration = submittedDuration
		}
	}
	return realtimevoice.ResponseInterruption{ItemID: p.itemID, AudioEndMS: int(playedDuration / time.Millisecond)}
}

func (p *realtimePlaybackState) currentTime() time.Time {
	if p.now != nil {
		return p.now()
	}
	return time.Now()
}

func (p *realtimePlaybackState) keepAlive(audio realtimePlaybackAudio, format agent.AudioFormat) error {
	// Even persistent playback can be finalized to drain a task update or
	// notification. Its ID is still useful for stopping the tail, not writing.
	if p.finalizeResponses || p.finalized {
		return nil
	}
	if err := p.open(audio, format); err != nil {
		return err
	}
	return audio.WritePlayChunk(p.session.SessionID, nil, false)
}

func (p *realtimePlaybackState) interrupt(audio realtimePlaybackAudio, format agent.AudioFormat) error {
	p.suppressDeltas = true
	p.finalized = false
	if err := p.stop(audio); err != nil {
		return err
	}
	p.itemID = ""
	p.submittedBytes = 0
	p.itemStartedAt = time.Time{}
	return p.open(audio, format)
}

func (p *realtimePlaybackState) beginResponse(audio realtimePlaybackAudio, format agent.AudioFormat) error {
	p.suppressDeltas = false
	p.itemID = ""
	p.submittedBytes = 0
	p.itemStartedAt = time.Time{}
	if p.finalized {
		if err := p.stop(audio); err != nil {
			return err
		}
		p.finalized = false
	}
	return p.open(audio, format)
}

func (p *realtimePlaybackState) finishResponse(audio realtimePlaybackAudio, force ...bool) error {
	finalize := p.finalizeResponses
	if len(force) > 0 && force[0] {
		finalize = true
	}
	if !finalize || p.session == nil || p.finalized {
		return nil
	}
	if err := audio.WritePlayChunk(p.session.SessionID, nil, true); err != nil {
		return err
	}
	p.finalized = true
	return nil
}

// dropQueued discards audio the playback session has not played yet and
// opens a fresh session. The position within the current reply is kept, so a
// later barge-in still truncates the provider's reply at the right point.
func (p *realtimePlaybackState) dropQueued(audio realtimePlaybackAudio, format agent.AudioFormat) error {
	if p.session == nil {
		return nil
	}
	itemID, submittedBytes, itemStartedAt := p.itemID, p.submittedBytes, p.itemStartedAt
	if err := p.stop(audio); err != nil {
		return err
	}
	if err := p.open(audio, format); err != nil {
		return err
	}
	p.itemID, p.submittedBytes, p.itemStartedAt = itemID, submittedBytes, itemStartedAt
	return nil
}

func (p *realtimePlaybackState) stop(audio realtimePlaybackAudio) error {
	if p.session == nil {
		return nil
	}
	sessionID := p.session.SessionID
	p.session = nil
	p.finalized = false
	p.itemID = ""
	p.submittedBytes = 0
	p.itemStartedAt = time.Time{}
	return audio.StopPlayback(sessionID)
}

type realtimeRecordingAudio interface {
	ReadRecordChunk(uint64, uint32) (*agent.AudioChunkResult, error)
}

type realtimeRecordChunkReader interface {
	Read(uint32) (*agent.AudioChunkResult, error)
	Close() error
}

type realtimeRecordChunkStreamOpener interface {
	OpenRecordChunkStream(uint64) *agent.RecordChunkStream
}

// streamRealtimeAudio forwards microphone chunks to the realtime session. For
// audio_service it reads through a RecordChunkStream, which falls back to
// per-request reads when audio_service drops the persistent connection instead
// of ending the conversation.
func streamRealtimeAudio(ctx context.Context, audio realtimeRecordingAudio, sessionID uint64, chunks chan<- []byte, errs chan<- error) {
	defer close(chunks)
	var reader realtimeRecordChunkReader = realtimeRecordingBackendReader{audio: audio, sessionID: sessionID}
	if opener, ok := audio.(realtimeRecordChunkStreamOpener); ok {
		reader = opener.OpenRecordChunkStream(sessionID)
	}
	defer reader.Close()
	for {
		chunk, err := reader.Read(realtimeAudioReadTimeoutMs)
		if err != nil {
			select {
			case errs <- err:
			case <-ctx.Done():
			}
			return
		}
		if chunk.EndOfStream {
			return
		}
		if len(chunk.PCM) == 0 {
			// A quiet microphone must not keep this reader alive after its
			// session has ended.
			if ctx.Err() != nil {
				return
			}
			continue
		}
		select {
		case chunks <- chunk.PCM:
		case <-ctx.Done():
			return
		}
	}
}

type realtimeRecordingBackendReader struct {
	audio     realtimeRecordingAudio
	sessionID uint64
}

func (r realtimeRecordingBackendReader) Read(timeoutMs uint32) (*agent.AudioChunkResult, error) {
	return r.audio.ReadRecordChunk(r.sessionID, timeoutMs)
}

func (realtimeRecordingBackendReader) Close() error { return nil }

// realtimeInterruptedReplySuffix marks a saved reply the user cut off.
func realtimeInterruptedReplySuffix(locale string) string {
	if strings.HasPrefix(strings.ToLower(strings.TrimSpace(locale)), "zh") {
		return "（已中断）"
	}
	return " (interrupted)"
}
