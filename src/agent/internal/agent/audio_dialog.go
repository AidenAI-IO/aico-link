package agent

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"aico-agent/internal/agent/speech"
	"aico-agent/internal/agent/tts"
	"aico-agent/internal/logging"
	"aico-agent/internal/stream"
)

const (
	toolContentSpeechTimeout   = 15 * time.Second
	outputInterruptWaitTimeout = 250 * time.Millisecond
)

var (
	recordingStartRetryTimeout             = 5 * time.Second
	recordingStartRetryInterval            = 250 * time.Millisecond
	audioDialogStreamingSTTFinalizeTimeout = 2 * time.Second
	audioDialogRecordDrainTimeout          = 2 * time.Second
)

// AudioDialog manages the audio conversation loop
type AudioDialog struct {
	config             Config
	runtime            *Runtime
	audioClient        *AudioServiceClient
	recordBackend      audioRecordingBackend
	sttClient          STTClient
	ttsManager         *tts.ProviderManager
	ttsPlaybackBackend tts.AudioServiceBackend
	vad                *AudioVAD
	// recordReadMu serializes reads with session start/stop and STT finalization.
	recordReadMu        sync.Mutex
	recordMu            sync.Mutex
	recordActive        bool
	sessionID           uint64
	recordReader        *AudioRecordChunkReader
	recordSTTMu         sync.Mutex
	recordSTT           *streamingSTTSession
	recordSTTSessionID  uint64
	recordSTTPreReady   *sttPCMPreReadyBuffer
	recordText          string
	recordTail          []byte
	recordSTTTelemetry  *sttTurnTelemetry
	pendingSTTTelemetry *sttTurnTelemetry
	recordSTTRotateGen  uint64
	speechMu            sync.Mutex
	latestSpeech        latestTTSOutput
	outputMu            sync.Mutex
	activeOutputs       map[*activeTTSOutput]struct{}
	runControl          voiceRunControl
	messagePublish      func(Message)
	transcriptObserver  func(uint64, stream.TranscriptEvent)
	audioArchive        *AudioArchiveManager
	connWarmer          *ConnectionWarmer
	// voice is the conversation the dialog currently serves, or nil outside
	// one. A browser conversation captures and plays through its endpoint;
	// either route applies the conversation's mute state.
	voice atomic.Pointer[RealtimeVoiceSession]
	// activeRecordBackend is the backend the open recording started on, so a
	// recording never moves between endpoints while it runs.
	activeRecordBackend audioRecordingBackend
	// activitySink receives the conversation's listening, thinking and
	// speaking transitions for the Web UI voice mode.
	activitySink stream.EventSink
}

type activeTTSOutput struct {
	cancel     context.CancelFunc
	done       chan struct{}
	generation uint64

	mu     sync.Mutex
	stream interface {
		interrupt()
		startedPlayback() bool
	}
	interrupted bool
	superseded  bool
}

func newActiveTTSOutput(cancel context.CancelFunc) *activeTTSOutput {
	return &activeTTSOutput{
		cancel: cancel,
		done:   make(chan struct{}),
	}
}

func (o *activeTTSOutput) setStream(stream interface {
	interrupt()
	startedPlayback() bool
}) {
	if o == nil {
		return
	}
	o.mu.Lock()
	o.stream = stream
	interrupted := o.interrupted
	o.mu.Unlock()
	if interrupted && stream != nil {
		stream.interrupt()
	}
}

func (o *activeTTSOutput) clearStream(stream *streamSessionWriter) {
	if o == nil {
		return
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.stream == stream {
		o.stream = nil
	}
}

func (o *activeTTSOutput) setCancel(cancel context.CancelFunc) {
	if o == nil {
		return
	}
	o.mu.Lock()
	interrupted := o.interrupted
	o.cancel = cancel
	o.mu.Unlock()
	// InterruptOutput already ran: cancel immediately so fallback cannot start
	// on a fresh Background context after the earlier interruption.
	if interrupted && cancel != nil {
		cancel()
	}
}

func (o *activeTTSOutput) interrupt() {
	if o == nil {
		return
	}
	o.mu.Lock()
	o.interrupted = true
	stream := o.stream
	cancel := o.cancel
	o.mu.Unlock()
	if stream != nil {
		stream.interrupt()
	}
	if cancel != nil {
		cancel()
	}
}

func (o *activeTTSOutput) supersede() {
	if o == nil {
		return
	}
	o.mu.Lock()
	o.superseded = true
	o.mu.Unlock()
	o.interrupt()
}

func (o *activeTTSOutput) wasSuperseded() bool {
	if o == nil {
		return false
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.superseded
}

func (o *activeTTSOutput) finish() {
	if o == nil {
		return
	}
	select {
	case <-o.done:
	default:
		close(o.done)
	}
}

// collectWarmupEndpoints extracts base URLs from LLM, STT, and TTS configurations
func collectWarmupEndpoints(cfg Config) []string {
	seen := make(map[string]bool)
	var endpoints []string

	// LLM endpoint
	if cfg.Model.BaseURL != "" {
		base := extractBaseURL(cfg.Model.BaseURL)
		if !seen[base] {
			seen[base] = true
			endpoints = append(endpoints, base)
		}
	}

	// STT endpoint
	if cfg.STT.BaseURL != "" {
		base := extractBaseURL(cfg.STT.BaseURL)
		if !seen[base] {
			seen[base] = true
			endpoints = append(endpoints, base)
		}
	}

	// TTS endpoints - providers typically use different base URLs
	// Most TTS providers have built-in endpoints, we skip warmup for those

	return endpoints
}

// NewAudioDialog creates a new audio dialog manager backed by Runtime's shared
// TTS provider manager.
func NewAudioDialog(runtime *Runtime) (*AudioDialog, error) {
	if runtime == nil {
		return nil, fmt.Errorf("runtime is required")
	}
	return NewAudioDialogWithConfig(runtime, runtime.ConfigSnapshot())
}

func NewAudioDialogWithConfig(runtime *Runtime, cfg Config) (*AudioDialog, error) {
	// Create audio client
	audioClient := NewAudioServiceClient(cfg.Audio.SocketOrDefault())
	recordBackend := newAudioRecordingBackendFromConfig(cfg, audioClient, nil)

	// Create STT client if needed
	var sttClient STTClient
	if cfg.InputModeOrDefault() == "stt" {
		var err error
		sttClient, err = NewSTTClientFromConfig(cfg)
		if err != nil {
			return nil, err
		}
	}

	// Borrow the process-wide provider manager. Playback and interruption remain
	// dialog-owned, while provider selection has exactly one owner.
	ttsManager := runtime.ttsProviderManager()

	silenceMs := cfg.SilenceMs
	if silenceMs == 0 {
		silenceMs = defaultSilenceMs
	}
	minSpeechMs := cfg.MinSpeechMs
	if minSpeechMs == 0 {
		minSpeechMs = defaultMinSpeechMs
	}

	// Smart Turn is opt-in: empty classic turn_detection_* paths keep
	// silence-based Silero endpointing. Auto-starting the NPU helper by
	// default contended with rknn_vad and broke basic listen/follow-up.
	var turnDetector TurnDetector
	turnModelPath := strings.TrimSpace(cfg.TurnDetectionModelPath)
	turnHelperPath := strings.TrimSpace(cfg.TurnDetectionHelperPath)
	if cfg.InputModeOrDefault() == "stt" && (turnModelPath != "" || turnHelperPath != "") {
		turnDetector = NewHelperTurnDetector(turnModelPath, turnHelperPath)
		if turnModelPath == "" {
			turnModelPath = DefaultTurnDetectionModelPath()
		}
		if turnHelperPath == "" {
			turnHelperPath = DefaultTurnDetectionHelperPath()
		}
	}

	vad, err := NewAudioVAD(AudioVADConfig{
		SampleRate:        cfg.Audio.SampleRateOrDefault(),
		SilenceMs:         silenceMs,
		MinSpeechMs:       minSpeechMs,
		ModelPath:         cfg.VADModelPath,
		HelperPath:        cfg.VADHelperPath,
		SpeechThreshold:   cfg.VADSpeechThreshold,
		TurnDetector:      turnDetector,
		TurnModelPath:     turnModelPath,
		TurnHelperPath:    turnHelperPath,
		TurnThreshold:     cfg.TurnDetectionThresholdOrDefault(),
		AnalyzeSilenceMs:  cfg.TurnDetectionAnalyzeSilenceMsOrDefault(),
		FallbackSilenceMs: cfg.TurnDetectionSilenceFallbackMsOrDefault(),
	})
	if err != nil {
		if turnDetector != nil {
			_ = turnDetector.Close()
		}
		return nil, err
	}
	if local, ok := sttClient.(*tinyASRSTT); ok {
		// Explicit custom VAD executables own their own scoring semantics.
		// Keep those on the separate VAD + one-shot transcription path.
		scorer := vad.scorer.(*helperVADScorer)
		if scorer.helperPath == defaultVADHelperPath {
			scorer.helperPath = local.helper
			scorer.classic = &classicASR{}
		}
	}

	// Keep a warmer even when endpoints are initially empty: a model reload
	// can enable an endpoint without rebuilding the dialog.
	client := newProxyHTTPClient(ProxyConfigFromEnvironment())
	connWarmer := NewConnectionWarmer(client, collectWarmupEndpoints(cfg))

	dialog := &AudioDialog{
		config:             cfg,
		runtime:            runtime,
		audioClient:        audioClient,
		recordBackend:      recordBackend,
		sttClient:          sttClient,
		ttsManager:         ttsManager,
		ttsPlaybackBackend: newTTSPlaybackBackendFromConfig(cfg, audioClient, nil),
		vad:                vad,
		audioArchive:       NewAudioArchiveManager(cfg.AudioArchive),
		connWarmer:         connWarmer,
	}
	return dialog, nil
}

// SetStorageManager keeps new archived recordings on eMMC and makes older
// recordings eligible for watermark-driven migration to SD.
func (d *AudioDialog) SetStorageManager(sm *StorageManager) {
	if d.audioArchive != nil {
		d.audioArchive.SetStorageManager(sm)
	}
}

func (d *AudioDialog) SetStorageMonitor(monitor *StorageMonitor) {
	if d.audioArchive != nil {
		d.audioArchive.SetStorageMonitor(monitor)
	}
}

// PrepareInput initializes the staged VAD helper with silence without opening
// the microphone. A bad backend/model path must fail reload before publication.
func (d *AudioDialog) PrepareInput() error {
	if d == nil || d.vad == nil {
		return nil
	}
	if _, err := d.vad.scorer.Score(make([]int16, d.vad.FrameSamples())); err != nil {
		return fmt.Errorf("prepare VAD: %w", err)
	}
	return d.vad.Reset()
}

// WarmInput starts the active dialog's VAD first, then Smart Turn. Staged
// dialogs wait until commit so they cannot start a redundant Smart Turn helper.
func (d *AudioDialog) WarmInput() {
	if d == nil || d.vad == nil {
		return
	}
	scorer, _ := d.vad.scorer.(*helperVADScorer)
	turn, _ := d.vad.turnDetector.(*helperTurnDetector)
	go func() {
		if scorer != nil {
			if err := scorer.warm(); err != nil && !errors.Is(err, context.Canceled) {
				logging.Warnf("agent", "vad", "preload VAD: %v", err)
			}
		}
		turn.WarmAsync()
	}()
}

// PrepareInputReplacement stages a new VAD when its helper or model changed
// or the old helper exited. Otherwise the old dialog owns it until commit.
func (d *AudioDialog) PrepareInputReplacement(previous *AudioDialog) (func(), error) {
	if d == nil || d.vad == nil || previous == nil || previous == d || previous.vad == nil {
		return nil, d.PrepareInput()
	}
	nextScorer, _ := d.vad.scorer.(*helperVADScorer)
	oldScorer, _ := previous.vad.scorer.(*helperVADScorer)
	reuseScorer := nextScorer.sameModel(oldScorer) && !oldScorer.hasExited()
	nextTurn, _ := d.vad.turnDetector.(*helperTurnDetector)
	oldTurn, _ := previous.vad.turnDetector.(*helperTurnDetector)
	reuseTurn := nextTurn != nil && oldTurn != nil &&
		nextTurn.modelPath == oldTurn.modelPath && nextTurn.helperPath == oldTurn.helperPath
	if !reuseScorer {
		if d.classicScorer() != nil && previous.classicScorer() != nil {
			// The voice loop has drained. Do not stage two resident models
			// in CMA. Keep the old scorer restartable for reload rollback.
			oldScorer.mu.Lock()
			// A worker already reaped by Wait has released its slot.
			// Only failures stopping a live worker block replacement.
			var err error
			if !oldScorer.clearExitedLocked() {
				err = oldScorer.closeLocked()
			}
			oldScorer.mu.Unlock()
			if err != nil {
				return nil, fmt.Errorf("release previous Classic worker: %w", err)
			}
		}
		if err := d.PrepareInput(); err != nil {
			return nil, err
		}
	}
	return func() {
		if reuseScorer {
			d.vad.scorer, previous.vad.scorer = previous.vad.scorer, nil
		}
		if reuseTurn {
			_ = nextTurn.Close()
			d.vad.turnDetector, previous.vad.turnDetector = previous.vad.turnDetector, nil
		}
	}, nil
}

// Close releases resources owned by the dialog. The TTS provider manager is
// borrowed from Runtime and must remain available until Runtime.Close.
func (d *AudioDialog) Close() error {
	if d == nil {
		return nil
	}

	d.InterruptOutput()
	stopErr := d.StopRecording()
	var vadErr error
	if d.vad != nil {
		vadErr = d.vad.Close()
	}
	return errors.Join(stopErr, vadErr)
}

// StartRecording starts an audio recording session
func (d *AudioDialog) StartRecording() error {
	d.recordReadMu.Lock()
	defer d.recordReadMu.Unlock()
	d.recordMu.Lock()
	defer d.recordMu.Unlock()

	if d.recordActive {
		return nil
	}

	// Reset VAD up front so a failed helper aborts before any audio/STT
	// resources are allocated. Otherwise a successful start_recording plus
	// streaming STT session would leak when the VAD helper has crashed.
	if d.vad != nil {
		if err := d.vad.Reset(); err != nil {
			return fmt.Errorf("reset vad: %w", err)
		}
	}

	recordStartedAt := time.Now().UTC()
	logging.Infof("agent", "audio", "Opening record session...")
	format := AudioFormat{
		SampleRate: uint32(d.config.Audio.SampleRateOrDefault()),
		Channels:   uint32(d.config.Audio.ChannelsOrDefault()),
		BitWidth:   uint32(d.config.Audio.BitWidthOrDefault()),
	}

	backend := d.recordingBackend()
	result, err := startRecordingWithRetry(backend, format, recordingStartRetryTimeout, recordingStartRetryInterval)
	if err != nil {
		return fmt.Errorf("start recording: %w", err)
	}
	d.sessionID = result.SessionID
	d.activeRecordBackend = backend
	if service, ok := backend.(*AudioServiceClient); ok && service != nil {
		if reader, err := service.OpenRecordChunkReader(result.SessionID); err == nil {
			d.recordReader = reader
		} else {
			logging.Warnf("agent", "audio", "Persistent record reader unavailable, using per-request reads: %v", err)
		}
	}
	d.recordText = ""
	d.recordTail = nil
	d.recordSTTRotateGen++
	rotateGen := d.recordSTTRotateGen
	d.recordSTTMu.Lock()
	d.recordSTT = nil
	d.recordSTTSessionID = result.SessionID
	if d.sttClient != nil && d.sttClient.Capabilities().SupportsStreamingUpload {
		d.recordSTTPreReady = newSTTPCMPreReadyBuffer(
			d.config.Audio.SampleRateOrDefault(),
			d.config.Audio.ChannelsOrDefault(),
			d.config.Audio.BitWidthOrDefault(),
		)
	} else {
		d.recordSTTPreReady = nil
	}
	preReady := d.recordSTTPreReady
	d.recordSTTMu.Unlock()
	d.recordSTTTelemetry = newSTTTurnTelemetry(d.config, d.sttClient, recordStartedAt)
	d.recordActive = true

	// Play the cue tone immediately so the user gets fast feedback.
	d.playPromptSoundAsync(promptSoundSessionReady, "recording")

	// Warmup connections in the background during the recording gap
	// This saves TLS handshake time for the upcoming LLM/STT/TTS requests
	if d.connWarmer != nil {
		cfg := d.config
		if d.runtime != nil {
			// Model settings reload independently; STT still belongs to this dialog.
			cfg.Model = d.runtime.ConfigSnapshot().Model
		}
		d.connWarmer.SetEndpoints(collectWarmupEndpoints(cfg))
		d.connWarmer.WarmupAsync(context.Background())
	}

	// Start STT streaming session asynchronously — the network handshake
	// (WebSocket dial + session setup) can take 1-3s and should not delay
	// the audible cue. Chunks are buffered by uploadRecordChunkToStreamingSTT
	// which buffers a bounded prefix until the provider is ready.
	sttSessionID := result.SessionID
	go func() {
		recordSTT, err := beginStreamingSTTSession(context.Background(), d.sttClient, STTStreamConfig{
			SampleRate: d.config.Audio.SampleRateOrDefault(),
			Channels:   d.config.Audio.ChannelsOrDefault(),
			BitWidth:   d.config.Audio.BitWidthOrDefault(),
		})
		if err != nil {
			d.updateRecordSTTTelemetry(sttSessionID, func(meta *sttTurnTelemetry) {
				meta.streamingUnavailableError = err.Error()
			})
			logging.Warnf("agent", "stt", "streaming upload unavailable, falling back to one-shot STT: %v", err)
			return
		}
		if recordSTT == nil {
			return
		}
		// Guard: discard if recording stopped/rotated before STT connected.
		d.recordMu.Lock()
		stillActive := d.recordActive && d.sessionID == sttSessionID && d.recordSTTRotateGen == rotateGen
		d.recordMu.Unlock()
		if !stillActive {
			_ = recordSTT.Close()
			return
		}
		logging.Infof("agent", "stt", "streaming upload enabled for realtime transcription")
		streamReadyAt := time.Now().UTC()
		d.updateRecordSTTTelemetry(sttSessionID, func(meta *sttTurnTelemetry) {
			meta.streamingReady = true
			meta.streamingReadyMS = streamReadyAt.Sub(meta.startedAt).Milliseconds()
		})
		overflow, installed, err := d.installRecordSTT(sttSessionID, recordSTT, preReady)
		if overflow {
			d.updateRecordSTTTelemetry(sttSessionID, func(meta *sttTurnTelemetry) {
				meta.streamingPreReadyOverflow = true
				meta.streamingUnavailableError = "streaming STT readiness exceeded the 2s pre-ready buffer"
			})
		}
		if err != nil {
			d.markRecordSTTUploadError(sttSessionID, err)
			logging.Warnf("agent", "stt", "streaming upload failed, falling back to one-shot STT: %v", err)
		}
		if !installed {
			_ = recordSTT.Close()
			return
		}
		go d.forwardRecordSTTEvents(sttSessionID, recordSTT)
	}()

	return nil
}

// SetSTTTranscriptObserver installs an optional observer for revisioned
// streaming transcript updates. The observer is presentation-only: events
// are still folded into the final transcript by the provider/session path, and
// updates from a stopped or superseded recording are discarded.
func (d *AudioDialog) SetSTTTranscriptObserver(observer func(uint64, stream.TranscriptEvent)) {
	if d == nil {
		return
	}
	d.recordSTTMu.Lock()
	d.transcriptObserver = observer
	d.recordSTTMu.Unlock()
}

func (d *AudioDialog) forwardRecordSTTEvents(sessionID uint64, session *streamingSTTSession) {
	if d == nil || session == nil {
		return
	}
	events := session.TranscriptEvents()
	if events == nil {
		return
	}
	for {
		var event stream.TranscriptEvent
		select {
		case <-session.eventsDone:
			return
		case next, ok := <-events:
			if !ok {
				return
			}
			event = next
		}
		d.recordSTTMu.Lock()
		current := d.recordSTT == session
		observer := d.transcriptObserver
		d.recordSTTMu.Unlock()
		if !current || observer == nil {
			continue
		}
		// A buffered event and the close signal can both be ready in the
		// select above. Do not deliver the buffered event after closure.
		select {
		case <-session.eventsDone:
			return
		default:
		}
		observer(sessionID, event)
	}
}

// FinalizeAndRotateSTT finalizes the current streaming STT turn without closing
// the microphone, then starts a fresh streaming session for the next turn.
// Used by the Classic continuous-mic session so ASR matches turn boundaries.
func (d *AudioDialog) FinalizeAndRotateSTT() error {
	return d.rotateStreamingSTT(true)
}

// DiscardAndRotateSTT drops the current streaming STT turn without keeping its
// transcript, then starts a fresh streaming session. Used when the Classic
// speaker gate rejects an utterance so rejected speech cannot leak into the
// next admitted turn.
func (d *AudioDialog) DiscardAndRotateSTT() error {
	return d.rotateStreamingSTT(false)
}

func (d *AudioDialog) rotateStreamingSTT(keepTranscript bool) error {
	d.recordReadMu.Lock()
	defer d.recordReadMu.Unlock()
	d.recordMu.Lock()
	if !d.recordActive {
		d.recordMu.Unlock()
		return fmt.Errorf("recording is not active")
	}
	sessionID := d.sessionID
	sttTelemetry := d.recordSTTTelemetry
	d.recordSTTRotateGen++
	rotateGen := d.recordSTTRotateGen
	d.recordSTTMu.Lock()
	recordSTT := d.recordSTT
	d.recordSTT = nil
	d.recordSTTSessionID = sessionID
	var preReady *sttPCMPreReadyBuffer
	if d.sttClient != nil && d.sttClient.Capabilities().SupportsStreamingUpload {
		preReady = newSTTPCMPreReadyBuffer(
			d.config.Audio.SampleRateOrDefault(),
			d.config.Audio.ChannelsOrDefault(),
			d.config.Audio.BitWidthOrDefault(),
		)
	}
	d.recordSTTPreReady = preReady
	d.recordSTTMu.Unlock()
	d.recordSTTTelemetry = newSTTTurnTelemetry(d.config, d.sttClient, time.Now().UTC())
	d.recordMu.Unlock()

	if recordSTT != nil {
		finalizeStart := time.Now()
		transcript, err := recordSTT.FinalizeWithTimeout(audioDialogStreamingSTTFinalizeTimeout)
		_ = recordSTT.Close()
		finalizeDurationMs := time.Since(finalizeStart).Milliseconds()
		if keepTranscript {
			if sttTelemetry == nil {
				sttTelemetry = newSTTTurnTelemetry(d.config, d.sttClient, finalizeStart)
			}
			sttTelemetry.streamingFinalizeMS = finalizeDurationMs
			if err != nil {
				sttTelemetry.streamingFinalizeError = err.Error()
				logging.Warnf("agent", "stt", "finalize streaming transcript failed, falling back to one-shot STT: %v", err)
			} else {
				sttTelemetry.transcript = transcript
				sttTelemetry.usedStreamingTranscript = strings.TrimSpace(transcript) != ""
			}
		} else if err != nil {
			logging.Warnf("agent", "stt", "discard streaming transcript failed while rotating: %v", err)
		}
	}

	d.recordMu.Lock()
	stillActive := d.recordActive && d.sessionID == sessionID && d.recordSTTRotateGen == rotateGen
	if stillActive {
		if keepTranscript {
			if sttTelemetry != nil {
				d.pendingSTTTelemetry = sttTelemetry
				if sttTelemetry.streamingFinalizeError == "" {
					d.recordText = sttTelemetry.transcript
				}
			}
		} else {
			d.pendingSTTTelemetry = nil
			d.recordText = ""
		}
	}
	d.recordMu.Unlock()
	if !stillActive || preReady == nil {
		return nil
	}

	go func() {
		nextSTT, err := beginStreamingSTTSession(context.Background(), d.sttClient, STTStreamConfig{
			SampleRate: d.config.Audio.SampleRateOrDefault(),
			Channels:   d.config.Audio.ChannelsOrDefault(),
			BitWidth:   d.config.Audio.BitWidthOrDefault(),
		})
		if err != nil {
			d.updateRecordSTTTelemetry(sessionID, func(meta *sttTurnTelemetry) {
				meta.streamingUnavailableError = err.Error()
			})
			logging.Warnf("agent", "stt", "streaming upload unavailable for next turn, falling back to one-shot STT: %v", err)
			return
		}
		if nextSTT == nil {
			return
		}
		d.recordMu.Lock()
		stillActive := d.recordActive && d.sessionID == sessionID && d.recordSTTRotateGen == rotateGen
		d.recordMu.Unlock()
		if !stillActive {
			_ = nextSTT.Close()
			return
		}
		logging.Infof("agent", "stt", "streaming upload rotated for next turn")
		overflow, installed, err := d.installRecordSTT(sessionID, nextSTT, preReady)
		if overflow {
			d.updateRecordSTTTelemetry(sessionID, func(meta *sttTurnTelemetry) {
				meta.streamingPreReadyOverflow = true
				meta.streamingUnavailableError = "streaming STT readiness exceeded the 2s pre-ready buffer"
			})
		}
		if err != nil {
			d.markRecordSTTUploadError(sessionID, err)
			logging.Warnf("agent", "stt", "streaming upload failed, falling back to one-shot STT: %v", err)
		}
		if !installed {
			_ = nextSTT.Close()
			return
		}
		go d.forwardRecordSTTEvents(sessionID, nextSTT)
	}()
	return nil
}

// StopRecording stops the current recording session
func (d *AudioDialog) StopRecording() error {
	d.recordReadMu.Lock()
	defer d.recordReadMu.Unlock()
	d.recordMu.Lock()
	if !d.recordActive {
		d.recordMu.Unlock()
		return nil
	}

	sessionID := d.sessionID
	reader := d.recordReader
	takenRecordSTT := d.takeRecordSTT()
	recordSTT := takenRecordSTT
	sttTelemetry := d.recordSTTTelemetry
	d.recordSTTTelemetry = nil
	d.recordActive = false
	d.sessionID = 0
	d.recordReader = nil
	backend := d.activeRecordBackend
	d.activeRecordBackend = nil
	d.recordMu.Unlock()
	if takenRecordSTT != nil {
		defer func() {
			_ = takenRecordSTT.Close()
		}()
	}

	if reader != nil {
		defer reader.Close()
	}

	if backend == nil {
		backend = recordingBackendOrService(d.recordBackend, d.audioClient)
	}
	if err := backend.StopRecording(sessionID); err != nil {
		return fmt.Errorf("stop recording: %w", err)
	}
	_, serviceBackend := backend.(*AudioServiceClient)
	if serviceBackend {
		tail, err := drainRecordChunks(backend, reader, sessionID)
		if len(tail) > 0 && d.voiceSession().Muted() {
			tail = make([]byte, len(tail))
		}
		d.recordMu.Lock()
		d.recordTail = tail
		d.recordMu.Unlock()
		if err != nil {
			d.stashPendingSTTTelemetry(sttTelemetry)
			return fmt.Errorf("drain recording: %w", err)
		}
		if recordSTT != nil && len(tail) > 0 {
			if err := recordSTT.UploadPCM(tail); err != nil {
				if sttTelemetry != nil {
					sttTelemetry.streamingUploadError = err.Error()
				}
				logging.Warnf("agent", "stt", "streaming tail upload failed, falling back to one-shot STT: %v", err)
				recordSTT = nil
			}
		}
	}
	if recordSTT != nil {
		finalizeStart := time.Now()
		transcript, err := recordSTT.FinalizeWithTimeout(audioDialogStreamingSTTFinalizeTimeout)
		finalizeDurationMs := time.Since(finalizeStart).Milliseconds()
		if sttTelemetry == nil {
			sttTelemetry = newSTTTurnTelemetry(d.config, d.sttClient, finalizeStart)
		}
		sttTelemetry.streamingFinalizeMS = finalizeDurationMs
		if err != nil {
			sttTelemetry.streamingFinalizeError = err.Error()
			logging.Warnf("agent", "stt", "finalize streaming transcript failed, falling back to one-shot STT: %v", err)
		} else {
			sttTelemetry.transcript = transcript
			sttTelemetry.usedStreamingTranscript = strings.TrimSpace(transcript) != ""
			d.recordMu.Lock()
			d.recordText = transcript
			d.recordMu.Unlock()
		}
	}
	d.stashPendingSTTTelemetry(sttTelemetry)

	logging.Infof("agent", "audio", "Record session closed")
	return nil
}

// drainRecordChunks retains all remaining PCM, including payload on the EOF
// response. Each socket read also has a transport deadline; the overall budget
// prevents a responsive service that never reports EOF from hanging shutdown.
func drainRecordChunks(backend audioRecordingBackend, reader *AudioRecordChunkReader, sessionID uint64) ([]byte, error) {
	deadline := time.Now().Add(audioDialogRecordDrainTimeout)
	var pcm []byte
	for time.Now().Before(deadline) {
		var chunk *AudioChunkResult
		var err error
		if reader != nil {
			chunk, err = reader.readUntil(100, deadline)
			if err != nil {
				_ = reader.Close()
				reader = nil
			}
		}
		if reader == nil {
			if !time.Now().Before(deadline) {
				return pcm, fmt.Errorf("timed out waiting for recording EOF")
			}
			if service, ok := backend.(*AudioServiceClient); ok {
				chunk, err = service.readRecordChunkUntil(sessionID, 100, deadline)
			} else {
				chunk, err = backend.ReadRecordChunk(sessionID, 100)
			}
		}
		if err != nil {
			return pcm, err
		}
		if chunk != nil {
			pcm = append(pcm, chunk.PCM...)
			if chunk.EndOfStream {
				return pcm, nil
			}
		}
	}
	return pcm, fmt.Errorf("timed out waiting for recording EOF")
}

func (d *AudioDialog) RecordingActive() bool {
	d.recordMu.Lock()
	defer d.recordMu.Unlock()
	return d.recordActive
}

// ReadRecordChunk reads a PCM chunk from the recording session and uploads it
// to the active streaming STT session when one is open.
func (d *AudioDialog) ReadRecordChunk(timeoutMs uint32) (*AudioChunkResult, error) {
	return d.readRecordChunk(timeoutMs, true)
}

// ReadRecordChunkMonitor reads mic PCM for barge-in / VAD monitoring without
// uploading to streaming STT. Used while TTS is playing so playback echo does
// not pollute the next turn's transcript.
func (d *AudioDialog) ReadRecordChunkMonitor(timeoutMs uint32) (*AudioChunkResult, error) {
	return d.readRecordChunk(timeoutMs, false)
}

func (d *AudioDialog) readRecordChunk(timeoutMs uint32, uploadSTT bool) (*AudioChunkResult, error) {
	d.recordReadMu.Lock()
	defer d.recordReadMu.Unlock()
	d.recordMu.Lock()
	if !d.recordActive || d.sessionID == 0 {
		d.recordMu.Unlock()
		return nil, fmt.Errorf("recording is not active")
	}
	if d.voiceSession().Stopped() {
		// The conversation was ended (End in the Web UI, or its browser
		// left): the listener sees the end of the stream and closes it.
		d.recordMu.Unlock()
		return &AudioChunkResult{EndOfStream: true}, nil
	}
	reader := d.recordReader
	sessionID := d.sessionID
	backend := d.activeRecordBackend
	d.recordMu.Unlock()
	if backend == nil {
		backend = recordingBackendOrService(d.recordBackend, d.audioClient)
	}

	var chunk *AudioChunkResult
	var err error
	if reader != nil {
		chunk, err = reader.Read(timeoutMs)
		if err != nil {
			logging.Warnf("agent", "audio", "Persistent record reader failed, falling back to per-request reads: %v", err)
			d.recordMu.Lock()
			if d.recordReader == reader {
				_ = d.recordReader.Close()
				d.recordReader = nil
			}
			d.recordMu.Unlock()
			reader = nil
		}
	}
	if reader == nil {
		chunk, err = backend.ReadRecordChunk(sessionID, timeoutMs)
	}
	if err != nil {
		return chunk, err
	}
	if chunk != nil && len(chunk.PCM) > 0 && d.voiceSession().Muted() {
		// A muted microphone hears silence: VAD and STT keep their timing,
		// but nothing the user says reaches either.
		chunk = &AudioChunkResult{PCM: make([]byte, len(chunk.PCM)), EndOfStream: chunk.EndOfStream}
	}
	if uploadSTT {
		d.uploadRecordChunkToStreamingSTT(sessionID, chunk)
	}
	return chunk, nil
}

// SetVoiceSession attaches the voice conversation the dialog serves, or
// detaches it with nil. While a browser conversation is attached, recordings
// started afterwards and all playback use the browser; a recording already
// open keeps the endpoint it started on.
func (d *AudioDialog) SetVoiceSession(voice *RealtimeVoiceSession) {
	if d != nil {
		d.voice.Store(voice)
	}
}

// SetVoiceActivitySink installs the sink that receives voice activity
// transitions. Call it before the voice loop starts.
func (d *AudioDialog) SetVoiceActivitySink(sink stream.EventSink) {
	if d != nil {
		d.activitySink = sink
	}
}

// ReportVoiceActivity publishes a listening, thinking or speaking transition
// of the attached voice conversation, so the Web UI voice mode can follow it.
// It does nothing outside a conversation.
func (d *AudioDialog) ReportVoiceActivity(kind stream.EventKind) {
	if d == nil || d.activitySink == nil || d.voiceSession() == nil {
		return
	}
	event := stream.NewEvent(stream.EventIdentity{}, kind, nil)
	event.Origin = "classic"
	event.Visibility = stream.VisibilityInternal
	_ = d.activitySink.Emit(context.Background(), event)
}

// VoiceSession returns the attached conversation, or nil outside one. Its
// methods are safe to call on nil.
func (d *AudioDialog) VoiceSession() *RealtimeVoiceSession {
	return d.voiceSession()
}

func (d *AudioDialog) voiceSession() *RealtimeVoiceSession {
	if d == nil {
		return nil
	}
	return d.voice.Load()
}

// recordingBackend is the backend a new recording opens on: the browser of
// an attached browser conversation, otherwise the configured device backend.
func (d *AudioDialog) recordingBackend() audioRecordingBackend {
	if voice := d.voiceSession(); voice != nil && voice.Route() == RealtimeAudioRouteWeb {
		return voice.Audio().Recording()
	}
	return recordingBackendOrService(d.recordBackend, d.audioClient)
}

func (d *AudioDialog) uploadRecordChunkToStreamingSTT(sessionID uint64, chunk *AudioChunkResult) {
	if d == nil || chunk == nil || len(chunk.PCM) == 0 {
		return
	}
	d.recordSTTMu.Lock()
	recordSTT := d.recordSTT
	if recordSTT == nil {
		preReady := d.recordSTTPreReady
		isCurrent := d.recordSTTSessionID == sessionID
		overflow := isCurrent && preReady != nil && !preReady.append(chunk.PCM)
		d.recordSTTMu.Unlock()
		if overflow {
			d.updateRecordSTTTelemetry(sessionID, func(meta *sttTurnTelemetry) {
				meta.streamingPreReadyOverflow = true
			})
		}
		return
	}
	d.recordSTTMu.Unlock()
	if err := recordSTT.UploadPCM(chunk.PCM); err != nil {
		d.markRecordSTTUploadError(sessionID, err)
		logging.Warnf("agent", "stt", "streaming upload failed, falling back to one-shot STT: %v", err)
		// Only clear if this is still the active session; StopRecording may have
		// already swapped it out from another goroutine.
		if d.clearRecordSTT(recordSTT) {
			_ = recordSTT.Close()
		}
	}
}

// installRecordSTT replays buffered PCM before publishing the session. Live
// chunks continue to enter the buffer during replay, so they cannot overtake
// earlier chunks or be omitted by StopRecording's finalization.
func (d *AudioDialog) installRecordSTT(sessionID uint64, session *streamingSTTSession, preReady *sttPCMPreReadyBuffer) (overflow, installed bool, err error) {
	for {
		d.recordSTTMu.Lock()
		if preReady == nil || d.recordSTTSessionID != sessionID || d.recordSTTPreReady != preReady || d.recordSTT != nil {
			d.recordSTTMu.Unlock()
			return false, false, nil
		}
		queued, overflow := preReady.drain()
		if overflow {
			d.recordSTTMu.Unlock()
			return true, false, nil
		}
		if len(queued) == 0 {
			d.recordSTTPreReady = nil
			d.recordSTTSessionID = 0
			d.recordSTT = session
			d.recordSTTMu.Unlock()
			return false, true, nil
		}
		d.recordSTTMu.Unlock()

		for _, pcm := range queued {
			if err := session.UploadPCM(pcm); err != nil {
				return false, false, err
			}
		}
	}
}

// currentRecordSTT returns the active streaming STT session, if any.
func (d *AudioDialog) currentRecordSTT() *streamingSTTSession {
	d.recordSTTMu.Lock()
	defer d.recordSTTMu.Unlock()
	return d.recordSTT
}

// takeRecordSTT clears and returns the active streaming STT session, giving the
// caller sole ownership so it can be closed without racing other goroutines.
func (d *AudioDialog) takeRecordSTT() *streamingSTTSession {
	d.recordSTTMu.Lock()
	defer d.recordSTTMu.Unlock()
	session := d.recordSTT
	d.recordSTT = nil
	d.recordSTTSessionID = 0
	d.recordSTTPreReady = nil
	return session
}

// clearRecordSTT clears the active session only if it still matches the given
// one, returning whether the caller now owns it. This prevents clobbering a
// session started concurrently by a new recording.
func (d *AudioDialog) clearRecordSTT(session *streamingSTTSession) bool {
	d.recordSTTMu.Lock()
	defer d.recordSTTMu.Unlock()
	if d.recordSTT != session {
		return false
	}
	d.recordSTT = nil
	d.recordSTTSessionID = 0
	d.recordSTTPreReady = nil
	return true
}

// ProcessVADFrame processes an audio frame through VAD.
func (d *AudioDialog) ProcessVADFrame(samples []int16) ([]int16, error) {
	// Monitoring needs only Silero. A confirmed interruption continues
	// through ProcessVADBatch, including these samples in its first prefix.
	return d.vad.Process(samples)
}

// FlushVAD flushes any buffered audio from VAD
func (d *AudioDialog) FlushVAD() []int16 {
	return d.vad.Flush()
}

// FinishPendingUtterance flushes VAD state and appends samples that were not
// yet aligned to a full VAD frame when a wakeup press stops recording.
func (d *AudioDialog) FinishPendingUtterance(pending []int16) []int16 {
	frameSamples := d.VADFrameSamples()
	consumed := 0
	for consumed+frameSamples <= len(pending) {
		completed, err := d.ProcessVADFrame(pending[consumed : consumed+frameSamples])
		if err != nil {
			logging.Warnf("agent", "vad", "finish pending utterance failed: %v", err)
			break
		}
		consumed += frameSamples
		if len(completed) > 0 {
			return append(completed, pending[consumed:]...)
		}
	}
	tail := pending[consumed:]
	var utterance []int16
	if d.classicScorer() != nil {
		// Manual stop: retain the decoder prefix through speaker admission.
		// The next explicit ResetVAD discards it if the turn is rejected.
		utterance = d.vad.finishUtterance()
	} else {
		utterance = d.FlushVAD()
	}
	if len(tail) == 0 {
		return utterance
	}
	if len(utterance) == 0 {
		return append([]int16(nil), tail...)
	}
	return append(utterance, tail...)
}

// ResetVAD resets the VAD state
func (d *AudioDialog) ResetVAD() {
	if err := d.vad.Reset(); err != nil {
		logging.Warnf("agent", "vad", "reset failed: %v", err)
	}
}

// VADSpeaking reports whether Silero currently marks the user as speaking.
func (d *AudioDialog) VADSpeaking() bool {
	if d == nil || d.vad == nil {
		return false
	}
	return d.vad.Speaking()
}

// VADLastFrameSpeech reports whether the most recent VAD frame scored as speech.
// Prefer this over VADSpeaking() for barge-in sustain counting; Speaking() latches.
func (d *AudioDialog) VADLastFrameSpeech() bool {
	if d == nil || d.vad == nil {
		return false
	}
	return d.vad.LastFrameSpeech()
}

// VADFrameSamples returns the number of samples to feed into each VAD frame.
func (d *AudioDialog) VADFrameSamples() int {
	return d.vad.FrameSamples()
}

func (d *AudioDialog) VADDebugState() VADDebugState {
	return d.vad.DebugState()
}

func (d *AudioDialog) registerActiveOutput(output *activeTTSOutput) func() {
	if output == nil {
		return func() {}
	}
	d.outputMu.Lock()
	if d.activeOutputs == nil {
		d.activeOutputs = make(map[*activeTTSOutput]struct{})
	}
	d.activeOutputs[output] = struct{}{}
	d.outputMu.Unlock()

	var once sync.Once
	return func() {
		once.Do(func() {
			d.outputMu.Lock()
			delete(d.activeOutputs, output)
			d.outputMu.Unlock()
			output.finish()
		})
	}
}

func (d *AudioDialog) snapshotActiveOutputs() []*activeTTSOutput {
	d.outputMu.Lock()
	defer d.outputMu.Unlock()
	if len(d.activeOutputs) == 0 {
		return nil
	}
	outputs := make([]*activeTTSOutput, 0, len(d.activeOutputs))
	for output := range d.activeOutputs {
		outputs = append(outputs, output)
	}
	return outputs
}

// TTSOutputActive reports whether dialog TTS audio is actually reaching the
// speaker. Registration alone (OnRunActive) is not enough: that becomes true
// before any PCM plays and would wrongly apply TTS barge-in gates during the
// silent LLM wait, then fail to interrupt once real speech starts.
func (d *AudioDialog) TTSOutputActive() bool {
	if d == nil {
		return false
	}
	d.outputMu.Lock()
	outputs := make([]*activeTTSOutput, 0, len(d.activeOutputs))
	for output := range d.activeOutputs {
		outputs = append(outputs, output)
	}
	d.outputMu.Unlock()
	for _, output := range outputs {
		if output == nil {
			continue
		}
		output.mu.Lock()
		stream := output.stream
		output.mu.Unlock()
		if stream != nil && stream.startedPlayback() {
			return true
		}
	}
	return false
}

// PlaySessionEndPrompt uses the same route as the Classic ready cue, even
// when the device is running without a Web UI controller.
func (d *AudioDialog) PlaySessionEndPrompt() error {
	return d.voiceSession().playSessionEndPrompt(d.devicePlaybackBackend())
}

// PlayListenReadyCue is a no-op for continuous follow-up turns. The mic is
// already open; a post-TTS tip forced users to wait for the agent to finish
// speaking before they felt allowed to talk.
func (d *AudioDialog) PlayListenReadyCue() {
}

func (d *AudioDialog) beginManagedTTSStreamForRun(ctx context.Context) (*ttsBlockStream, func(), func(), error) {
	if ctx == nil {
		ctx = context.Background()
	}
	streamCtx, streamCancel := context.WithCancel(ctx)
	manager := d.currentTTSManager()
	if manager == nil {
		streamCancel()
		return nil, nil, nil, errTTSNotConfigured
	}
	stream, err := beginManagedTTSBlockStream(streamCtx, manager, d.currentTTSPlaybackBackend(), d.config, &d.latestSpeech)
	if err != nil {
		streamCancel()
		return nil, nil, nil, err
	}
	output := newActiveTTSOutput(streamCancel)
	output.setStream(stream)

	var lifecycleMu sync.Mutex
	var unregister func()
	activated := false
	cleaned := false
	activate := func() {
		lifecycleMu.Lock()
		defer lifecycleMu.Unlock()
		if activated || cleaned {
			return
		}
		activated = true
		unregister = d.registerActiveOutput(output)
	}
	cleanup := func() {
		lifecycleMu.Lock()
		if cleaned {
			lifecycleMu.Unlock()
			return
		}
		cleaned = true
		unregisterOutput := unregister
		lifecycleMu.Unlock()
		if unregisterOutput != nil {
			unregisterOutput()
		}
		streamCancel()
	}
	return stream, activate, cleanup, nil
}

// InterruptOutput immediately stops any TTS output owned by this dialog.
func (d *AudioDialog) InterruptOutput() {
	if d == nil {
		return
	}

	outputs := d.snapshotActiveOutputs()
	for _, output := range outputs {
		output.interrupt()
	}
	waitForActiveOutputs(outputs, outputInterruptWaitTimeout)
}

func waitForActiveOutputs(outputs []*activeTTSOutput, timeout time.Duration) {
	if len(outputs) == 0 || timeout <= 0 {
		return
	}
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	for _, output := range outputs {
		select {
		case <-output.done:
		case <-timer.C:
			return
		}
	}
}

// ProcessUtterance processes a detected utterance
func (d *AudioDialog) ProcessUtterance(ctx context.Context, utterance []int16, runtime *Runtime) error {
	generation := d.latestSpeech.snapshotGeneration()
	input, err := d.PrepareTurnInput(utterance)
	if err != nil {
		prepared := runtime.PrepareSTTFailureSpeech(ctx, err)
		if _, speakErr := d.speakFinalIfCurrent(ctx, prepared.Text, nil, generation); speakErr != nil {
			logging.Errorf("agent", "audio_dialog", "STT failure replacement TTS failed: %v", speakErr)
		}
		return err
	}
	result, err := d.RunVoiceTurn(ctx, input, utterance, runtime)
	if err != nil {
		if !result.SpeechStreamed {
			prepared := runtime.PrepareSpokenText(ctx, SpokenTextInput{TurnFailure: result.TurnFailure})
			if prepared.Text != "" {
				if _, speakErr := d.speakFinalIfCurrent(ctx, prepared.Text, nil, result.speechGeneration); speakErr != nil {
					logging.Errorf("agent", "audio_dialog", "failure replacement TTS failed: %v", speakErr)
				}
			}
		}
		return err
	}
	if result.SpeechStreamed {
		return nil
	}
	// Like the other final-speech exits, speak only when playback is available;
	// otherwise an untagged reply's spoken fallback would fail the turn.
	canSpeak := d.CanSpeakFinalText()
	responseText := ""
	if canSpeak {
		responseText = result.SpokenTextForConfig(d.config)
	}
	prepared := runtime.PrepareSpokenText(ctx, SpokenTextInput{
		ResponseText:   responseText,
		TailAppendable: canSpeak,
	})
	started, speakErr := d.speakFinalIfCurrent(ctx, prepared.Text, nil, result.speechGeneration)
	if !started {
		runtime.ReportSpokenTextDelivery(prepared.DeliveryToken, context.Canceled)
		return nil
	}
	err = speakErr
	runtime.ReportSpokenTextDelivery(prepared.DeliveryToken, speakErr)
	return err
}

// SetMessagePublisher sends complete voice messages to the server's raw
// conversation journal and the compatibility public event stream.
func (d *AudioDialog) SetMessagePublisher(publish func(Message)) {
	d.messagePublish = publish
}

type classicConversationSink struct{ sink stream.EventSink }

func (s classicConversationSink) Emit(ctx context.Context, event stream.Event) error {
	if s.sink == nil {
		return nil
	}
	event.Origin = "classic"
	return s.sink.Emit(ctx, event)
}

func (d *AudioDialog) publishVoiceUserInput(input TurnInput, utterance []int16, episodeID, requestID string) {
	if d.messagePublish == nil {
		return
	}
	input = d.ensureVoiceInputAudioArtifact(input, utterance, nil)
	content := strings.TrimSpace(input.InputText)
	if content == "" {
		content = strings.TrimSpace(input.Transcript)
	}
	if content == "" {
		return
	}
	message := messageFromTurnInput(input, episodeID, requestID, nil, time.Now())
	message.Content = content
	message.Source = "voice"
	d.publishVoiceMessage(message, requestID)
}

func (d *AudioDialog) publishVoiceRunEvent(event RunEvent, requestID string) {
	if d.messagePublish == nil || !d.runControl.isActiveRequest(requestID) {
		return
	}
	var message Message
	if event.Type == runEventReasoningDelta || event.Type == runEventReasoningReset {
		message = messageFromReasoningEvent(event, event.EpisodeID, requestID)
	} else {
		message = messageFromRunEvent(event, event.EpisodeID, requestID)
	}
	if message.Type == "" {
		return
	}
	message.Source = "voice"
	d.publishVoiceMessage(message, requestID)
}

func (d *AudioDialog) publishVoiceMessage(message Message, requestID string) {
	if requestID != "" && !d.runControl.isActiveRequest(requestID) {
		return
	}
	message, ok := normalizePublicMessage(message)
	if !ok {
		return
	}
	d.messagePublish(message)
}

func (d *AudioDialog) PrepareTurnInput(utterance []int16) (TurnInput, error) {
	d.recordMu.Lock()
	tail := d.recordTail
	d.recordTail = nil
	d.recordMu.Unlock()
	scorer := d.classicScorer()
	if scorer != nil {
		// The recorder can drain more PCM16 than fits after a capped
		// utterance. Preserve the admitted speech and only trim the drain.
		remaining := max(0, classicMaxSamples-len(utterance))
		tail = tail[:min(len(tail), 2*remaining)]
	}
	if len(tail) > 0 {
		utterance = append([]int16(nil), utterance...)
		var pending byte
		hasPending := false
		AppendPCM16Samples(tail, &utterance, &hasPending, &pending)
	}
	duration := float64(len(utterance)) / float64(d.config.Audio.SampleRateOrDefault())
	logging.Infof("agent", "utterance", "%.1fs of speech", duration)

	transcriptHint, sttTelemetry := d.consumeRecordingTranscriptAndTelemetry()
	inputMode := d.config.InputModeOrDefault()
	if inputMode == TurnModalitySTT && sttTelemetry == nil {
		sttTelemetry = newSTTTurnTelemetry(d.config, d.sttClient, time.Now().UTC())
	}
	if sttTelemetry != nil {
		sttTelemetry.audioDurationMS = int64(duration * 1000)
	}
	transcribeStart := time.Now()
	var wavData []byte
	if scorer == nil || (d.audioArchive != nil && d.audioArchive.config.Enabled) {
		wavData = pcm16MonoToWAV(utterance, d.config.Audio.SampleRateOrDefault())
	}
	if scorer != nil {
		text, err := scorer.finishASR(utterance)
		if err != nil {
			return TurnInput{}, fmt.Errorf("%w: %w", errSTTUnavailable, err)
		}
		if text == "" {
			return TurnInput{}, fmt.Errorf("STT returned %w", errEmptyTranscript)
		}
		transcriptHint = text
		if sttTelemetry != nil {
			sttTelemetry.streamingSupported = true
			sttTelemetry.streamingReady = true
			sttTelemetry.usedStreamingTranscript = true
			sttTelemetry.streamingFinalizeMS = time.Since(transcribeStart).Milliseconds()
		}
	}
	audioInput, err := PrepareAudioInput(inputMode, d.sttClient, wavData, transcriptHint, "", nil)
	transcribeDurationMs := time.Since(transcribeStart).Milliseconds()
	if err != nil {
		return TurnInput{}, err
	}
	if sttTelemetry != nil && inputMode == TurnModalitySTT {
		if strings.TrimSpace(transcriptHint) == "" {
			sttTelemetry.fallbackOneShot = true
			sttTelemetry.oneShotMS = transcribeDurationMs
		} else {
			sttTelemetry.usedStreamingTranscript = true
		}
		sttTelemetry.transcript = audioInput.Transcript
		audioInput.TelemetryEvents = append(audioInput.TelemetryEvents, sttTelemetry.event(time.Now().UTC()))
	}
	audioInput = d.ensureVoiceInputAudioArtifact(audioInput, utterance, wavData)
	if audioInput.Transcript != "" {
		logging.Infof("agent", "stt", "Transcript: %s", audioInput.Transcript)
	}
	return audioInput, nil
}

func (d *AudioDialog) ensureVoiceInputAudioArtifact(input TurnInput, utterance []int16, wavData []byte) TurnInput {
	input = normalizeTurnInput(input)
	if artifact, ok := firstAudioArtifact(input); ok {
		if artifact.Path != "" {
			return input
		}
		if d.audioArchive == nil || !d.audioArchive.config.Enabled {
			if artifact.DurationMS > 0 || artifact.Size > 0 {
				return input
			}
		}
	}
	if d.audioArchive == nil {
		return input
	}

	audioPath, audioDuration, err := d.audioArchive.SaveAudio(utterance, d.config.Audio.SampleRateOrDefault())
	if err != nil {
		logging.Warnf("agent", "audio_archive", "save failed: %v", err)
		return input
	}
	size := int64(0)
	if audioPath != "" {
		if info, statErr := os.Stat(audioPath); statErr == nil {
			size = info.Size()
		}
	}
	if size == 0 && len(wavData) > 0 {
		size = int64(len(wavData))
	}
	if audioDuration == 0 && len(wavData) > 0 {
		audioDuration = int(wavDurationMS(wavData))
	}
	if audioPath == "" {
		return input
	}
	return withAudioArtifactPath(input, audioPath, int64(audioDuration), size)
}

func (d *AudioDialog) RunAgentTurn(ctx context.Context, input TurnInput, runtime *Runtime) (RunResult, error) {
	episodeID := ""
	if runtime != nil {
		episodeID = runtime.NewEpisodeID()
	}
	requestID := createVoiceRequestID()
	if !d.beginVoiceRunControl(requestID) {
		return RunResult{}, fmt.Errorf("voice run already active")
	}
	defer d.endVoiceRunControl(requestID)
	return d.runAgentTurnWithActiveRequest(ctx, input, runtime, episodeID, requestID, VoiceTurnContext{})
}

func (d *AudioDialog) RunVoiceTurn(ctx context.Context, input TurnInput, utterance []int16, runtime *Runtime) (RunResult, error) {
	return d.RunVoiceTurnWithContext(ctx, input, utterance, runtime, VoiceTurnContext{})
}

func (d *AudioDialog) RunVoiceTurnWithContext(ctx context.Context, input TurnInput, utterance []int16, runtime *Runtime, turnContext VoiceTurnContext) (RunResult, error) {
	episodeID := ""
	if runtime != nil {
		episodeID = runtime.NewEpisodeID()
	}
	requestID := createVoiceRequestID()
	if !d.beginVoiceRunControl(requestID) {
		return RunResult{}, fmt.Errorf("voice run already active")
	}
	defer d.endVoiceRunControl(requestID)
	d.publishVoiceUserInput(input, utterance, episodeID, requestID)
	result, err := d.runAgentTurnWithActiveRequest(ctx, input, runtime, episodeID, requestID, turnContext)
	if err != nil {
		return result, err
	}
	return result, nil
}

func (d *AudioDialog) runAgentTurnWithActiveRequest(ctx context.Context, input TurnInput, runtime *Runtime, episodeID, requestID string, turnContext VoiceTurnContext) (RunResult, error) {
	turnContext = normalizeVoiceTurnContext(turnContext)

	promptStartedAt := time.Now().UTC()
	promptDispatchStartedAt := time.Now()
	// Continuous Classic sessions keep the mic open across turns and already
	// play a listen-ready cue before the user speaks. The agent-send tip after
	// VAD end-of-speech then sounds like a late "start recording" beep.
	playAgentSendPrompt := !d.RecordingActive()
	if playAgentSendPrompt {
		d.playPromptSoundAsyncWithWait(promptSoundAgentSend, "agent send", false)
	}
	promptDispatchDuration := time.Since(promptDispatchStartedAt)
	promptCueDuration := time.Duration(promptSoundDurationMS(promptSoundAgentSend)) * time.Millisecond
	if playAgentSendPrompt {
		input.TelemetryEvents = append(input.TelemetryEvents, voicePreRunTelemetryEvent(
			runEventVoicePromptSound,
			"agent send",
			promptStartedAt,
			promptCueDuration,
			map[string]interface{}{
				"prompt":                "agent_send",
				"wait":                  false,
				"async":                 true,
				"cue_audio_duration_ms": int64(promptCueDuration / time.Millisecond),
				"dispatch_duration_ms":  promptDispatchDuration.Milliseconds(),
			},
			nil,
		))
	}
	var finalAssistantEvent *RunEvent
	var speechGeneration ttsRunGeneration
	speechGeneration.advance(d.latestSpeech.snapshotGeneration())

	var speechWriter *speech.StreamWriter
	req := RunRequest{
		Input:          input.InputText,
		Attachments:    input.Attachments,
		Turn:           input,
		RequestID:      requestID,
		RuntimeContext: turnContext.RuntimeContext,
		StreamSink:     classicConversationSink{sink: d.activitySink},
		StreamScope:    stream.EventScope{ConversationID: "agent", SessionEpoch: 1, TurnID: requestID, RunID: requestID},
		EventHandler: func(event RunEvent) {
			if event.Type == "assistant_output" {
				captured := event
				finalAssistantEvent = &captured
				return
			}
			toolSpeechStreamed := event.Type == runEventToolCall && speechWriter.FinalizeResponse()
			d.publishVoiceRunEvent(event, requestID)
			if toolSpeechStreamed {
				logging.Infof("agent", "tts", "Tool content already streamed: tool=%s", event.ToolName)
			} else {
				speechGeneration.advance(d.HandleRunEvent(ctx, event))
			}
		},
		SteerProvider: func(ctx context.Context) (RunSteerMessage, bool) {
			return d.consumePendingSteer(requestID)
		},
		FinalSteerProvider: func(ctx context.Context) (RunSteerMessage, bool) {
			return d.consumeFinalPendingSteer(requestID)
		},
		SteerInterrupt: func() <-chan struct{} {
			return d.steerInterruptChannel(requestID)
		},
		SteerWaiter: func(ctx context.Context) (RunSteerMessage, bool, error) {
			return d.waitForSteerInterrupt(ctx, requestID)
		},
	}
	req.EpisodeID = strings.TrimSpace(episodeID)

	var newStream *ttsBlockStream
	if manager := d.currentTTSManager(); d.config.VoiceStreamingTTSEnabledOrDefault() && manager != nil {
		preopenStartedAt := time.Now().UTC()
		stream, activate, cleanup, err := d.beginManagedTTSStreamForRun(ctx)
		metadata := map[string]interface{}{
			"provider": manager.Current(),
		}
		input.TelemetryEvents = append(input.TelemetryEvents, voicePreRunTelemetryEvent(
			runEventTTSStreamPreopen,
			"preopen TTS stream",
			preopenStartedAt,
			time.Since(preopenStartedAt),
			metadata,
			err,
		))
		if err != nil {
			logging.Errorf("agent", "audio_dialog", "TTS BeginStream failed: %v", err)
		} else {
			newStream = stream
			defer cleanup()
			req.OnRunActive = func(context.Context) {
				activate()
			}
			speechWriter = speech.NewStreamWriter(newStream)
			req.StreamWriter = speechWriter
		}
	}
	req.Turn = input

	result, err := runtime.Run(ctx, req)
	d.stopAcceptingSteer(requestID)
	if newStream != nil {
		finalSpeechStreamed := speechWriter.FinalizeResponse()
		closeErr := newStream.closeAndWait()
		if closeErr != nil {
			logging.Errorf("agent", "audio_dialog", "new TTS stream failed: %v", closeErr)
		}
		result.SpeechStreamed = newStream.wasSuperseded() || finalSpeechStreamed && newStream.emittedSpeech(closeErr)
		speechGeneration.advance(newStream.generation())
	}
	result.speechGeneration = speechGeneration.current()
	if err != nil {
		return result, fmt.Errorf("LLM request failed: %w", err)
	}
	if finalAssistantEvent != nil {
		d.publishVoiceRunEvent(*finalAssistantEvent, requestID)
	}
	logging.Infof("agent", "llm", "Response received")
	return result, nil
}

func (d *AudioDialog) beginVoiceRunControl(requestID string) bool {
	if d == nil {
		return false
	}
	return d.runControl.begin(requestID)
}

func (d *AudioDialog) endVoiceRunControl(requestID string) {
	if d == nil {
		return
	}
	d.runControl.end(requestID)
}

func (d *AudioDialog) WaitForVoiceRunIdle(ctx context.Context) bool {
	if d == nil {
		return true
	}
	return d.runControl.waitUntilInactive(ctx)
}

func (d *AudioDialog) ForceResetVoiceRun() {
	if d == nil {
		return
	}
	d.runControl.forceReset()
}

func (d *AudioDialog) QueueSteer(input TurnInput) bool {
	content := steerContentFromTurnInput(input)
	if content == "" {
		return false
	}
	queued, ok := d.runControl.queueSteer(content)
	if !ok {
		return false
	}
	if queued.interrupted {
		logging.Infof("agent", "steer", "Queued interrupted voice steer: request_id=%s len=%d", queued.requestID, queued.contentLength)
		return true
	}
	logging.Infof("agent", "steer", "Queued voice steer: request_id=%s len=%d", queued.requestID, queued.contentLength)
	return true
}

func (d *AudioDialog) BeginSteerInterrupt() bool {
	if d == nil {
		return false
	}
	requestID, started, ok := d.runControl.beginInterrupt()
	if !ok {
		return false
	}
	if started {
		logging.Infof("agent", "steer", "Voice run interrupted, waiting for steering input: request_id=%s", requestID)
	}
	return true
}

func (d *AudioDialog) ResumeSteerInterrupt() bool {
	if d == nil {
		return false
	}
	requestID, ok := d.runControl.resumeInterrupt()
	if !ok {
		return false
	}
	logging.Infof("agent", "steer", "Voice steer interruption resumed without input: request_id=%s", requestID)
	return true
}

func (d *AudioDialog) consumePendingSteer(requestID string) (RunSteerMessage, bool) {
	if d == nil {
		return RunSteerMessage{}, false
	}
	return d.runControl.consumePending(requestID)
}

func (d *AudioDialog) consumeFinalPendingSteer(requestID string) (RunSteerMessage, bool) {
	if d == nil {
		return RunSteerMessage{}, false
	}
	return d.runControl.consumeFinalPending(requestID)
}

func (d *AudioDialog) stopAcceptingSteer(requestID string) {
	if d == nil {
		return
	}
	d.runControl.stopAccepting(requestID)
}

func (d *AudioDialog) steerInterruptChannel(requestID string) <-chan struct{} {
	if d == nil {
		return nil
	}
	return d.runControl.interruptChannel(requestID)
}

func (d *AudioDialog) waitForSteerInterrupt(ctx context.Context, requestID string) (RunSteerMessage, bool, error) {
	if d == nil {
		return RunSteerMessage{}, false, nil
	}
	return d.runControl.waitForInterrupt(ctx, requestID)
}

func (d *AudioDialog) HandleRunEvent(ctx context.Context, event RunEvent) uint64 {
	if event.Type != runEventToolCall || !d.config.VoiceToolCallSpeechOrDefault() || event.ToolName == toolWaitForWakeup {
		return 0
	}
	if text := speech.BuildText(event.Content); text != "" {
		speechCtx, output, cleanup := d.latestSpeech.begin(ctx)
		go func() {
			defer cleanup()
			if err := d.speak(speechCtx, text, nil, toolContentSpeechTimeout, false); err != nil {
				logging.Errorf("agent", "audio_dialog", "Tool content TTS failed: %v", err)
			}
		}()
		return output.generation
	}
	return 0
}

func (d *AudioDialog) SpeakToolContent(content string) {
	content = strings.TrimSpace(content)
	if content == "" {
		return
	}
	// Detached from the agent turn context so tool TTS is not cut off when
	// runtime.Run returns or the parent context is cancelled.
	if err := d.speak(context.Background(), content, nil, toolContentSpeechTimeout, false); err != nil {
		logging.Errorf("agent", "audio_dialog", "Tool content TTS failed: %v", err)
	}
}

func (d *AudioDialog) Speak(ctx context.Context, text string, interrupt <-chan struct{}) error {
	return d.speak(ctx, text, interrupt, 0, false)
}

func (d *AudioDialog) SpeakFinal(ctx context.Context, text string, interrupt <-chan struct{}) error {
	return d.speak(ctx, text, interrupt, 0, true)
}

func (d *AudioDialog) speakFinalIfCurrent(ctx context.Context, text string, interrupt <-chan struct{}, generation uint64) (bool, error) {
	if strings.TrimSpace(text) == "" {
		return true, nil
	}
	speechCtx, cleanup, ok := d.latestSpeech.claim(ctx, generation)
	if !ok {
		return false, nil
	}
	defer cleanup()
	return true, d.SpeakFinal(speechCtx, text, interrupt)
}

// CanSpeakReport reports whether SpeakReport can play text: it needs a
// configured TTS provider and a playback route, because the unavailable clip
// does not carry the text of a report.
func (d *AudioDialog) CanSpeakReport() bool {
	return d != nil && d.currentTTSManager() != nil && d.currentTTSPlaybackBackend() != nil
}

// SpeakReport plays a background result outside a conversation. Unlike
// SpeakFinal it never substitutes the TTS-unavailable clip, and it returns an
// error unless speech actually played, so the caller can keep the result
// queued instead of counting it as heard.
func (d *AudioDialog) SpeakReport(ctx context.Context, text string) error {
	if !d.CanSpeakReport() {
		return errTTSNotConfigured
	}
	// A report never cuts off a reply that is already playing: the newest
	// speech supersedes older output.
	if len(d.snapshotActiveOutputs()) != 0 {
		return ErrSpeakerBusy
	}
	return d.speakText(ctx, text, nil, 0, false, true)
}

// ErrSpeakerBusy is returned by SpeakReport while other speech is playing.
// Nothing was played, and the report should simply be offered again.
var ErrSpeakerBusy = errors.New("speaker is busy")

func (d *AudioDialog) CanSpeakFinalText() bool {
	return d != nil && d.currentTTSPlaybackBackend() != nil && (d.currentTTSManager() != nil || canPlayTTSUnavailableFallback(d.config, ""))
}

func (d *AudioDialog) currentTTSManager() *tts.ProviderManager {
	if d == nil || d.ttsManager == nil || d.ttsManager.Current() == "" {
		return nil
	}
	return d.ttsManager
}

func (d *AudioDialog) currentTTSPlaybackBackend() tts.AudioServiceBackend {
	if d == nil {
		return nil
	}
	return voicePlayback(d.voiceSession(), d.devicePlaybackBackend())
}

func (d *AudioDialog) devicePlaybackBackend() tts.AudioServiceBackend {
	if d.ttsPlaybackBackend != nil {
		if backend, ok := d.ttsPlaybackBackend.(*audioBackend); ok && d.audioClient != nil && backend.c != d.audioClient {
			return newAudioBackend(d.audioClient)
		}
		return d.ttsPlaybackBackend
	}
	if d.audioClient == nil {
		return nil
	}
	return newAudioBackend(d.audioClient)
}

func (d *AudioDialog) speak(ctx context.Context, text string, interrupt <-chan struct{}, timeoutAfterLock time.Duration, allowFallback bool) error {
	return d.speakText(ctx, text, interrupt, timeoutAfterLock, allowFallback, allowFallback)
}

// speakText plays text. allowFallback lets the TTS-unavailable clip stand in
// for a failed provider; requireAudio turns a provider that played nothing
// into an error.
func (d *AudioDialog) speakText(ctx context.Context, text string, interrupt <-chan struct{}, timeoutAfterLock time.Duration, allowFallback, requireAudio bool) error {
	if ctx == nil {
		ctx = context.Background()
	}
	baseCtx := ctx
	cancelInterrupt := func() {}
	if interrupt != nil {
		interruptCtx, cancel := context.WithCancel(ctx)
		baseCtx = interruptCtx
		cancelInterrupt = cancel
		defer cancelInterrupt()
		go func() {
			select {
			case <-interrupt:
				cancelInterrupt()
			case <-interruptCtx.Done():
			}
		}()
	}
	text = strings.TrimSpace(text)
	if text == "" {
		return nil
	}
	_ = logging.LogEvent(logging.Info, "agent", "reply", "assistant_output",
		logging.Field{Key: "message", Value: text})
	if d.currentTTSManager() == nil && !allowFallback {
		if requireAudio {
			return errTTSNotConfigured
		}
		return nil
	}
	if d.currentTTSPlaybackBackend() == nil {
		if allowFallback || requireAudio {
			return fmt.Errorf("tts playback backend is not configured")
		}
		return nil
	}
	if err := baseCtx.Err(); err != nil {
		return err
	}
	baseCtx, latestOutput, releaseLatest := d.latestSpeech.acquire(baseCtx)
	defer releaseLatest()
	outputCtx, cancelOutput := context.WithCancel(baseCtx)
	output := newActiveTTSOutput(cancelOutput)
	unregisterOutput := d.registerActiveOutput(output)
	defer func() {
		unregisterOutput()
		cancelOutput()
	}()
	d.speechMu.Lock()
	defer d.speechMu.Unlock()
	if err := outputCtx.Err(); err != nil {
		return err
	}
	speakCtx := outputCtx
	cancelTimeout := func() {}
	if timeoutAfterLock > 0 {
		speakCtx, cancelTimeout = context.WithTimeout(outputCtx, timeoutAfterLock)
		defer cancelTimeout()
	}
	if err := speakCtx.Err(); err != nil {
		return err
	}

	speechStarted := false
	ttsErr := errTTSNotConfigured
	if manager := d.currentTTSManager(); manager != nil {
		logging.Infof("agent", "tts", "Starting streaming playback...")
		speechStarted, ttsErr = speakWithTTSManagerObserved(speakCtx, manager, d.currentTTSPlaybackBackend(), d.config, text, func(stream *streamSessionWriter) func() {
			stream.setCancel(cancelOutput)
			output.setStream(stream)
			latestOutput.setStream(stream)
			return func() {
				output.clearStream(stream)
				latestOutput.clearStream(stream)
			}
		})
		if ttsErr == nil && !speechStarted && requireAudio {
			ttsErr = errTTSNoAudio
		}
		if ttsErr == nil {
			logging.Infof("agent", "tts", "Streaming playback complete")
			return nil
		}
		logging.Errorf("agent", "audio_dialog", "TTS streaming failed: %v", ttsErr)
	}
	if !allowFallback {
		return ttsErr
	}
	fallbackPlayed, resultErr := attemptTTSUnavailableFallback(speakCtx, d.currentTTSPlaybackBackend(), d.config, "", speechStarted, ttsErr, output.setCancel)
	if fallbackPlayed {
		logging.Warnf("agent", "tts", "Local unavailable fallback played: %s", ttsUnavailableFallbackPath(d.config, ""))
	}
	return resultErr
}

func (d *AudioDialog) playPromptSoundAsync(kind promptSoundKind, label string) {
	d.playPromptSoundAsyncWithWait(kind, label, true)
}

func (d *AudioDialog) playPromptSoundAsyncWithWait(kind promptSoundKind, label string, wait bool) {
	go func() {
		_ = d.playPromptSound(kind, label, wait)
	}()
}

func (d *AudioDialog) playPromptSound(kind promptSoundKind, label string, wait bool) error {
	if kind == promptSoundSessionReady {
		d.playPromptSoundUninterruptible(kind, label, wait)
		return nil
	}

	outputCtx, cancelOutput := context.WithCancel(context.Background())
	output := newActiveTTSOutput(cancelOutput)
	unregisterOutput := d.registerActiveOutput(output)
	defer func() {
		unregisterOutput()
		cancelOutput()
	}()

	d.speechMu.Lock()
	defer d.speechMu.Unlock()
	if err := playPromptSound(outputCtx, d.currentTTSPlaybackBackend(), kind, wait); err != nil {
		logging.Warnf("agent", "audio", "%s prompt sound failed: %v", label, err)
		return err
	}
	return nil
}

func (d *AudioDialog) playPromptSoundUninterruptible(kind promptSoundKind, label string, wait bool) {
	startedAt := time.Now()
	logging.Infof("agent", "audio", "%s prompt sound requested (uninterruptible)", label)
	d.speechMu.Lock()
	defer d.speechMu.Unlock()
	if err := playPromptSound(context.Background(), d.currentTTSPlaybackBackend(), kind, wait); err != nil {
		logging.Warnf("agent", "audio", "%s prompt sound failed after %s: %v", label, time.Since(startedAt).Round(time.Millisecond), err)
		return
	}
	logging.Infof("agent", "audio", "%s prompt sound completed in %s", label, time.Since(startedAt).Round(time.Millisecond))
}

// ProcessTextInput processes text input and speaks the response
func (d *AudioDialog) ProcessTextInput(ctx context.Context, text string, runtime *Runtime) error {
	_ = logging.LogEvent(logging.Info, "agent", "text", "user_input",
		logging.Field{Key: "message", Value: text})
	d.playPromptSoundAsyncWithWait(promptSoundAgentSend, "agent send", false)

	var speechWriter *speech.StreamWriter
	var speechGeneration ttsRunGeneration
	speechGeneration.advance(d.latestSpeech.snapshotGeneration())

	req := RunRequest{
		Input: text,
		Turn:  NewTextTurnInput(text, nil),
		EventHandler: func(event RunEvent) {
			if event.Type == "assistant_output" {
				return
			}
			toolSpeechStreamed := event.Type == runEventToolCall && speechWriter.FinalizeResponse()
			if toolSpeechStreamed {
				logging.Infof("agent", "tts", "Tool content already streamed: tool=%s", event.ToolName)
			} else {
				speechGeneration.advance(d.HandleRunEvent(ctx, event))
			}
		},
	}
	var newStream *ttsBlockStream
	if d.config.VoiceStreamingTTSEnabledOrDefault() && d.currentTTSManager() != nil {
		stream, activate, cleanup, err := d.beginManagedTTSStreamForRun(ctx)
		if err != nil {
			logging.Errorf("agent", "audio_dialog", "TTS BeginStream failed: %v", err)
		} else {
			newStream = stream
			defer cleanup()
			req.OnRunActive = func(context.Context) {
				activate()
			}
			speechWriter = speech.NewStreamWriter(newStream)
			req.StreamWriter = speechWriter
		}
	}

	result, err := runtime.Run(ctx, req)
	if newStream != nil {
		finalSpeechStreamed := speechWriter.FinalizeResponse()
		closeErr := newStream.closeAndWait()
		if closeErr != nil {
			logging.Errorf("agent", "audio_dialog", "new TTS stream failed: %v", closeErr)
		}
		result.SpeechStreamed = newStream.wasSuperseded() || finalSpeechStreamed && newStream.emittedSpeech(closeErr)
		speechGeneration.advance(newStream.generation())
	}
	if err != nil {
		if d.CanSpeakFinalText() && !result.SpeechStreamed {
			prepared := runtime.PrepareSpokenText(ctx, SpokenTextInput{TurnFailure: result.TurnFailure})
			if prepared.Text != "" {
				if _, speakErr := d.speakFinalIfCurrent(ctx, prepared.Text, nil, speechGeneration.current()); speakErr != nil {
					logging.Errorf("agent", "audio_dialog", "failure replacement TTS failed: %v", speakErr)
				}
			}
		}
		return fmt.Errorf("LLM request failed: %w", err)
	}
	logging.Infof("agent", "llm", "Response received")

	// Speak response if TTS is available
	speechText := result.SpokenTextForConfig(d.config)
	if d.CanSpeakFinalText() && speechText != "" && !result.SpeechStreamed {
		prepared := runtime.PrepareSpokenText(ctx, SpokenTextInput{ResponseText: speechText, TailAppendable: true})
		started, err := d.speakFinalIfCurrent(ctx, prepared.Text, nil, speechGeneration.current())
		if !started {
			runtime.ReportSpokenTextDelivery(prepared.DeliveryToken, context.Canceled)
		} else if err != nil {
			runtime.ReportSpokenTextDelivery(prepared.DeliveryToken, err)
			logging.Errorf("agent", "audio_dialog", "TTS streaming failed: %v", err)
		} else {
			runtime.ReportSpokenTextDelivery(prepared.DeliveryToken, nil)
		}
	} else if result.Output != "" {
		_ = logging.LogEvent(logging.Info, "agent", "reply", "assistant_output",
			logging.Field{Key: "message", Value: result.Output})
	}

	return nil
}

const pcmWAVHeaderSize = 44

// pcm16MonoToWAV converts PCM16 mono samples to WAV format.
func pcm16MonoToWAV(samples []int16, sampleRate int) []byte {
	wav := make([]byte, pcmWAVHeaderSize+len(samples)*2)
	writePCM16MonoWAVHeader(wav, sampleRate)
	for i, sample := range samples {
		binary.LittleEndian.PutUint16(wav[pcmWAVHeaderSize+i*2:], uint16(sample))
	}
	return wav
}

func writePCM16MonoWAVHeader(wav []byte, sampleRate int) {
	dataSize := len(wav) - pcmWAVHeaderSize
	fileSize := 36 + dataSize

	// RIFF header
	copy(wav[0:4], "RIFF")
	binary.LittleEndian.PutUint32(wav[4:8], uint32(fileSize))
	copy(wav[8:12], "WAVE")

	// fmt chunk
	copy(wav[12:16], "fmt ")
	binary.LittleEndian.PutUint32(wav[16:20], 16)                   // chunk size
	binary.LittleEndian.PutUint16(wav[20:22], 1)                    // PCM
	binary.LittleEndian.PutUint16(wav[22:24], 1)                    // mono
	binary.LittleEndian.PutUint32(wav[24:28], uint32(sampleRate))   // sample rate
	binary.LittleEndian.PutUint32(wav[28:32], uint32(sampleRate*2)) // byte rate
	binary.LittleEndian.PutUint16(wav[32:34], 2)                    // block align
	binary.LittleEndian.PutUint16(wav[34:36], 16)                   // bits per sample

	// data chunk
	copy(wav[36:40], "data")
	binary.LittleEndian.PutUint32(wav[40:44], uint32(dataSize))
}

// AppendPCM16Samples converts PCM bytes to int16 samples
func AppendPCM16Samples(pcmBytes []byte, samples *[]int16, hasPending *bool, pending *byte) {
	if len(pcmBytes) == 0 {
		return
	}

	i := 0
	dst := *samples

	// Handle pending byte from previous chunk
	if *hasPending {
		word := uint16(*pending) | (uint16(pcmBytes[0]) << 8)
		dst = append(dst, int16(word))
		*hasPending = false
		i = 1
	}

	pairCount := (len(pcmBytes) - i) / 2
	if pairCount > 0 {
		oldLen := len(dst)
		needed := oldLen + pairCount
		if needed > cap(dst) {
			newCap := cap(dst) * 2
			if newCap < needed {
				newCap = needed
			}
			if newCap == 0 {
				newCap = pairCount
			}
			grown := make([]int16, oldLen, newCap)
			copy(grown, dst)
			dst = grown
		}
		dst = dst[:needed]
		for j := 0; j < pairCount; j++ {
			offset := i + j*2
			dst[oldLen+j] = int16(binary.LittleEndian.Uint16(pcmBytes[offset : offset+2]))
		}
		i += pairCount * 2
	}

	// Save odd byte for next chunk
	if i < len(pcmBytes) {
		*pending = pcmBytes[i]
		*hasPending = true
	}
	*samples = dst
}
