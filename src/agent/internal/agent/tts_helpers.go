package agent

import (
	"context"
	"errors"
	"strings"
	"sync"

	"aico-agent/internal/agent/tts"
)

func newTTSProviderManagerFromConfig(cfg Config, logger *Logger) (*tts.ProviderManager, error) {
	if strings.TrimSpace(cfg.TTS.Provider) == "" {
		return nil, nil
	}
	provider, err := tts.New(buildTTSProviderConfig(cfg))
	if err != nil {
		return nil, err
	}
	return tts.NewProviderManager(provider, &ttsLoggerAdapter{logger: logger}), nil
}

// buildTTSProviderConfig converts the agent-level Config into a tts.ProviderConfig.
// The active record name survives runtime resolution even if another record
// is named after the provider type.
func buildTTSProviderConfig(cfg Config) tts.ProviderConfig {
	ref := cfg.TTS.Provider
	name := cfg.TTS.ActiveProviderRecord
	if record, ok := cfg.TTSProviders[name]; ok && normalizeTTSProvider(record.Type) == ref {
		ref = name
	}
	return buildTTSProviderConfigFor(cfg, ref)
}

// buildTTSProviderConfigFor resolves the config for a specific provider, which
// may be a [tts_providers] record name or a bare provider type -- the config
// page switches by name, the phone switches by type. Per-provider values are
// merged over the top-level [tts] fallbacks.
func buildTTSProviderConfigFor(cfg Config, providerRef string) tts.ProviderConfig {
	// Resolve the record before normalizing: normalizing lowercases, and a
	// record name from the config page may carry capitals.
	record, hasRecord := lookupTTSProviderRecord(cfg, providerRef)

	provider := normalizeTTSProvider(providerRef)
	if hasRecord && strings.TrimSpace(record.Type) != "" {
		provider = normalizeTTSProvider(record.Type)
	}

	// Defaults from the top-level [tts] section. A blank per-provider field
	// falling back to these is the documented contract for [tts] api_key
	// ("used as fallback for any provider"), so it is preserved as-is.
	apiKey := cfg.TTS.APIKey
	voice := cfg.TTS.VoiceID
	emotion := cfg.TTS.Emotion
	model := cfg.TTS.Model
	speed := cfg.TTS.Speed
	referenceID := cfg.TTS.ReferenceID
	var endpoint string
	if provider == "openrouter" {
		endpoint = strings.TrimSpace(record.BaseURL)
		if active, ok := cfg.TTSProviders[cfg.TTS.ActiveProviderRecord]; ok &&
			(normalizeTTSProvider(active.Type) != provider ||
				strings.TrimRight(strings.TrimSpace(active.BaseURL), "/") != strings.TrimRight(endpoint, "/")) {
			// These values may have been resolved from the active record. Use
			// the target's settings and defaults when the provider or URL changes.
			apiKey, model, voice = "", "", ""
		}
	}

	// A [tts_providers] record wins. Without this, migration -- which clears the
	// legacy Credentials map -- would make every switch fall back to the ACTIVE
	// provider's key and authenticate against the wrong service.
	//
	// speed is deliberately not per-provider: it stays global on [tts] so
	// changing voice never changes playback speed.
	if hasRecord {
		if strings.TrimSpace(record.APIKey) != "" {
			apiKey = resolveProviderAPIKey(record.APIKey)
		}
		if record.VoiceID != "" {
			voice = record.VoiceID
		}
		if record.Emotion != "" {
			emotion = record.Emotion
		}
		if record.Model != "" {
			model = record.Model
		}
		if record.ReferenceID != "" {
			referenceID = record.ReferenceID
		}
	}

	extra := map[string]any{}
	if emotion != "" {
		extra["emotion"] = emotion
	}
	if model != "" {
		extra["model"] = model
	}
	if referenceID != "" {
		extra["reference_id"] = referenceID
	}

	// Provider-specific parameter cleanup to avoid cross-provider pollution.
	// Each provider should only receive parameters it actually uses.
	switch provider {
	case "ekho":
		// The local bilingual voice uses a fixed Mandarin preset. Do not pass
		// credentials or voice settings inherited from a cloud provider.
		apiKey, voice = "", ""
		extra = map[string]any{"pace_audio": cfg.AudioBackendOrDefault() == AudioBackendAudioService}

	case "fish-audio":
		// Fish Audio uses reference_id exclusively; clear voice to prevent
		// inheriting voice_id from other providers (e.g., Minimax, OpenRouter).
		voice = ""
		// Fish Audio doesn't use emotion
		delete(extra, "emotion")

	case "minimax", "minimax-cn":
		// Minimax uses voice_id and emotion; clear Fish Audio's reference_id
		delete(extra, "reference_id")

	case "volcengine":
		// Volcengine uses voice_id (as speaker) and emotion; clear Fish Audio's reference_id
		delete(extra, "reference_id")

	case "openrouter":
		// OpenRouter uses voice_id; clear Fish Audio's reference_id and provider-specific emotion
		delete(extra, "reference_id")
		delete(extra, "emotion")

	case "alicloud":
		// Alicloud uses voice_id; clear Fish Audio's reference_id and Minimax's emotion
		delete(extra, "reference_id")
		delete(extra, "emotion")

	case "google-cloud":
		// Google Cloud uses voice_id; clear Fish Audio's reference_id and Minimax's emotion
		delete(extra, "reference_id")
		delete(extra, "emotion")
	}

	return tts.ProviderConfig{
		Provider:   provider,
		APIKey:     apiKey,
		Endpoint:   endpoint,
		Voice:      voice,
		SampleRate: cfg.Audio.SampleRateOrDefault(),
		SpeedRatio: speed,
		Proxy:      ProxyConfigFromEnvironment(),
		Extra:      extra,
	}
}

func ttsPlaybackFormat(cfg Config, caps tts.Capabilities) tts.AudioFormat {
	sampleRate := cfg.Audio.SampleRateOrDefault()
	if len(caps.SupportedSampleRates) == 1 {
		sampleRate = caps.SupportedSampleRates[0]
	} else if len(caps.SupportedSampleRates) > 1 && !containsInt(caps.SupportedSampleRates, sampleRate) {
		sampleRate = caps.SupportedSampleRates[0]
	}
	format := tts.AudioFormat{
		SampleRate: sampleRate,
		Channels:   cfg.Audio.ChannelsOrDefault(),
		BitWidth:   cfg.Audio.BitWidthOrDefault(),
	}
	if caps.OutputChannels > 0 {
		format.Channels = caps.OutputChannels
	}
	if caps.OutputBitWidth > 0 {
		format.BitWidth = caps.OutputBitWidth
	}
	return format
}

func ttsPlaybackTargetFormat(cfg Config, source tts.AudioFormat) tts.AudioFormat {
	target := source
	if configuredRate := cfg.Audio.SampleRateOrDefault(); configuredRate > 0 {
		target.SampleRate = configuredRate
	}
	return target
}

func newTTSPlaybackBackendFromConfig(cfg Config, audio *AudioServiceClient, logger *Logger) tts.AudioServiceBackend {
	switch cfg.AudioBackendOrDefault() {
	case AudioBackendLocal:
		return newLocalAudioPlaybackBackend(logger)
	default:
		if audio == nil {
			return nil
		}
		return newAudioBackend(audio)
	}
}

// NewConfiguredAudioPlaybackBackend selects the playback backend resolved from
// cfg for callers that manage their own audio stream lifecycle.
func NewConfiguredAudioPlaybackBackend(cfg Config, audio *AudioServiceClient, logger *Logger) tts.AudioServiceBackend {
	return newTTSPlaybackBackendFromConfig(cfg, audio, logger)
}

func containsInt(values []int, target int) bool {
	for _, value := range values {
		if value == target {
			return true
		}
	}
	return false
}

func beginManagedTTSStream(ctx context.Context, manager *tts.ProviderManager, playback tts.AudioServiceBackend, cfg Config) (*streamSessionWriter, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if playback == nil {
		return nil, errors.New("tts playback backend is not configured")
	}
	holder := manager.Holder()
	var targetSink *tts.AudioServiceSink
	session, err := holder.BeginStreamWithCapabilities(ctx, func(caps tts.Capabilities) tts.AudioSink {
		sourceFormat := ttsPlaybackFormat(cfg, caps)
		targetSink = tts.NewAudioServiceSink(playback, ttsPlaybackTargetFormat(cfg, sourceFormat))
		return tts.NewResamplingSink(sourceFormat, targetSink)
	})
	if err != nil {
		return nil, err
	}
	return &streamSessionWriter{session: session, sink: targetSink, playback: playback}, nil
}

type ttsStreamObserver func(*streamSessionWriter) func()

func speakWithTTSManager(ctx context.Context, manager *tts.ProviderManager, playback tts.AudioServiceBackend, cfg Config, text string) (bool, error) {
	return speakWithTTSManagerObserved(ctx, manager, playback, cfg, text, nil)
}

func speakWithTTSManagerObserved(ctx context.Context, manager *tts.ProviderManager, playback tts.AudioServiceBackend, cfg Config, text string, observe ttsStreamObserver) (bool, error) {
	text = strings.TrimSpace(text)
	if text == "" || manager == nil || playback == nil {
		return false, nil
	}

	stream, err := beginManagedTTSStream(ctx, manager, playback, cfg)
	if err != nil {
		return false, err
	}
	unobserve := func() {}
	if observe != nil {
		if cleanup := observe(stream); cleanup != nil {
			unobserve = cleanup
		}
	}

	if _, err := stream.Write([]byte(text)); err != nil {
		speechStarted := stream.startedPlayback()
		var stopErr error
		if ctx.Err() != nil {
			stream.interrupt()
		}
		_ = stream.closeAndWait()
		speechStarted = speechStarted || stream.startedPlayback()
		if ctx.Err() == nil {
			stopErr = stream.stopPlayback()
		}
		unobserve()
		return speechStarted, errors.Join(err, stopErr)
	}

	if err := stream.closeAndWait(); err != nil {
		speechStarted := stream.startedPlayback()
		var stopErr error
		if ctx.Err() != nil {
			stream.interrupt()
		} else {
			stopErr = stream.stopPlayback()
		}
		unobserve()
		return speechStarted, errors.Join(err, stopErr)
	}
	unobserve()

	return stream.spokeSuccessfully(), nil
}

// isTransientTTSError checks if an error is transient and should be retried.
func isTransientTTSError(err error) bool {
	if err == nil {
		return false
	}
	if isRetryableAudioStartPlaybackError(err) {
		return true
	}
	msg := strings.ToLower(err.Error())
	for _, fragment := range []string{
		"connection refused",
		"connection reset by peer",
		"broken pipe",
		"temporary failure",
		"temporarily unavailable",
		"i/o timeout",
		"eof",
		"dial tcp",
		"context deadline exceeded",
	} {
		if strings.Contains(msg, fragment) {
			return true
		}
	}
	return false
}

// ttsLoggerAdapter bridges the agent Logger to tts.Logger.
type ttsLoggerAdapter struct{ logger *Logger }

func (a *ttsLoggerAdapter) Info(format string, args ...any) {
	if a.logger != nil {
		a.logger.Info(format, args...)
	}
}

func (a *ttsLoggerAdapter) Warn(format string, args ...any) {
	if a.logger != nil {
		a.logger.Warn(format, args...)
	}
}

// streamSessionWriter wraps a tts.StreamSession to satisfy io.Writer.
// LLM streaming output is written byte-slice by byte-slice; we forward each
// fragment to the TTS session immediately.
type streamSessionWriter struct {
	mu           sync.Mutex
	session      tts.StreamSession
	sink         *tts.AudioServiceSink
	playback     tts.AudioServiceBackend
	preview      string
	cancel       context.CancelFunc
	spoke        bool
	lastErr      error
	interrupted  bool
	textWritten  bool
	terminalOnce sync.Once
	terminalErr  error
}

func (w *streamSessionWriter) setCancel(cancel context.CancelFunc) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.cancel = cancel
}

// Write deliberately returns (0, nil) after interruption or a provider write
// failure so the tag parser can avoid marking speech as emitted without
// interrupting the LLM stream. Do not wrap streamSessionWriter with generic
// io.Writer helpers such as io.Copy or bufio.Writer, which assume short writes
// return a non-nil error.
func (w *streamSessionWriter) Write(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	w.mu.Lock()
	if w.interrupted {
		w.mu.Unlock()
		// Report zero accepted bytes to the tag parser while still suppressing an
		// error. The parser returns success to the LLM stream but will not mark
		// this speech as emitted, allowing the non-streaming fallback to run.
		return 0, nil
	}
	session := w.session
	w.textWritten = true
	// Keep only the preview prefix; it is not a second transcript archive.
	if len([]rune(w.preview)) < 160 {
		runes := []rune(w.preview + string(p))
		if len(runes) > 160 {
			runes = runes[:160]
		}
		w.preview = string(runes)
	}
	SetPlaybackPreview(w.playback, w.preview)
	w.mu.Unlock()

	if err := session.WriteText(string(p)); err != nil {
		w.mu.Lock()
		if w.lastErr == nil && !w.interrupted {
			w.lastErr = err
		}
		w.mu.Unlock()
		return 0, nil
	}
	// Always return success so the LLM stream is not interrupted by TTS errors.
	return len(p), nil
}

// Flush asks the provider to synthesize any text it has buffered so a complete
// <tts> block can start playing before the rest of the assistant response has
// finished streaming. As with Write, provider errors are recorded without
// interrupting the LLM response stream.
func (w *streamSessionWriter) Flush() error {
	w.mu.Lock()
	if w.interrupted {
		w.mu.Unlock()
		return nil
	}
	session := w.session
	w.mu.Unlock()

	if err := session.Flush(); err != nil {
		w.mu.Lock()
		if w.lastErr == nil && !w.interrupted {
			w.lastErr = err
		}
		w.mu.Unlock()
	}
	// Keep TTS failures isolated from the LLM stream; closeAndWait reports the
	// recorded error after the model response has completed.
	return nil
}

// ttsBufferResetter is implemented by TTS sessions that buffer text internally
// (e.g. sentence-boundary buffering in non-incremental providers) and can drop
// that buffer on demand.
type ttsBufferResetter interface {
	ResetBuffer()
}

// ResetBuffer discards any text buffered by the underlying TTS session but not
// yet synthesized. Used to prevent residual content from a tool-call turn from
// leaking into a later streaming turn.
func (w *streamSessionWriter) ResetBuffer() {
	w.mu.Lock()
	session := w.session
	w.mu.Unlock()
	if resetter, ok := session.(ttsBufferResetter); ok {
		resetter.ResetBuffer()
	}
}

func (w *streamSessionWriter) interrupt() {
	w.mu.Lock()
	if w.interrupted {
		w.mu.Unlock()
		return
	}
	w.interrupted = true
	w.spoke = false
	sink := w.sink
	cancel := w.cancel
	w.mu.Unlock()

	if sink != nil {
		_ = sink.Stop()
	}
	w.clearUnplayedPreview()
	if cancel != nil {
		cancel()
	}
	_ = w.terminateSession(true)
}

// clearUnplayedPreview removes this stream's preview when none of its speech
// played; once audio has played, stopping playback clears it.
func (w *streamSessionWriter) clearUnplayedPreview() {
	w.mu.Lock()
	preview := w.preview
	played := w.sink != nil && w.sink.PCMBytes() > 0
	w.mu.Unlock()
	if !played {
		ClearPlaybackPreview(w.playback, preview)
	}
}

func (w *streamSessionWriter) spokeSuccessfully() bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.spoke && !w.interrupted
}

func (w *streamSessionWriter) startedPlayback() bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.sink != nil && w.sink.PCMBytes() > 0
}

func (w *streamSessionWriter) stopPlayback() error {
	w.mu.Lock()
	sink := w.sink
	w.mu.Unlock()
	if sink == nil {
		return nil
	}
	return sink.Stop()
}

// emittedSpeech reports whether callers must treat the response as already
// spoken. Once PCM reaches the playback sink, a later stream-close error must
// not cause the full response or a failure replacement to be played again.
func (w *streamSessionWriter) emittedSpeech(closeErr error) bool {
	return w.startedPlayback() || (closeErr == nil && w.spokeSuccessfully())
}

// closeAndWait flushes the session and waits for playback to drain.
func (w *streamSessionWriter) closeAndWait() error {
	w.mu.Lock()
	if w.interrupted {
		w.spoke = false
		w.mu.Unlock()
		_ = w.terminateSession(true)
		return nil
	}
	textWritten := w.textWritten
	w.mu.Unlock()

	var finishErr error
	if textWritten {
		finishErr = tts.FinishInput(w.session)
	}
	closeErr := w.terminateSession(!textWritten)

	w.mu.Lock()
	if w.interrupted {
		w.spoke = false
		w.mu.Unlock()
		return nil
	}
	err := firstError(w.lastErr, finishErr, closeErr)
	if err == nil && (w.sink == nil || w.sink.PCMBytes() > 0) {
		w.spoke = true
	}
	w.mu.Unlock()
	if err != nil {
		w.clearUnplayedPreview()
	}
	return err
}

func firstError(errs ...error) error {
	for _, err := range errs {
		if err != nil {
			return err
		}
	}
	return nil
}

func (w *streamSessionWriter) terminateSession(abort bool) error {
	w.terminalOnce.Do(func() {
		if abort {
			w.terminalErr = tts.CancelAndClose(w.session)
			return
		}
		w.terminalErr = w.session.Close()
	})
	return w.terminalErr
}
