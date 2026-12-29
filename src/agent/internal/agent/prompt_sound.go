package agent

import (
	"context"
	_ "embed"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"slices"
	"time"

	"aico-agent/internal/agent/tts"
)

type promptSoundKind int

const (
	promptSoundSessionReady promptSoundKind = iota
	promptSoundAgentSend
	promptSoundConnecting
	promptSoundSessionEnd

	promptSoundSampleRate = 16000
	promptSoundChannels   = 1
	promptSoundBitWidth   = 16

	promptSoundDrainTimeout = 2 * time.Second
	promptSoundSettleDelay  = 450 * time.Millisecond
	promptSoundRetryDelay   = 150 * time.Millisecond

	connectingPromptDelay    = 500 * time.Millisecond
	connectingPromptInterval = 1330 * time.Millisecond // 630 ms pulse + 700 ms pause
	connectingPromptLimit    = 15 * time.Second
)

// FunnyDude, blipUI5.wav (CC0), filtered and pitched down with a soft
// attack and a short reverb tail. Converted to 16 kHz mono s16le.
// https://opengameart.org/content/5-blip-ui-sound-effects
//
//go:embed prompt_sounds/connecting.pcm
var connectingPromptPCM []byte

// Kenney Interface Sounds (CC0), converted to 16 kHz mono s16le.
// https://opengameart.org/content/interface-sounds
//
// Audio/maximize_006.ogg, pitched up and trimmed.
//
//go:embed prompt_sounds/session_ready.pcm
var sessionReadyPromptPCM []byte

// Audio/minimize_006.ogg, trimmed.
//
//go:embed prompt_sounds/session_end.pcm
var sessionEndPromptPCM []byte

// playConnectingPrompt keeps one stream open until cancellation. The local
// player only plays finalized WAV files, so it still needs one file per pulse.
func playConnectingPrompt(ctx context.Context, audio tts.AudioServiceBackend) error {
	if err := sleepWithContext(ctx, connectingPromptDelay); err != nil {
		return err
	}
	_, local := unwrapVoiceSessionPlayback(audio).(*localAudioPlaybackBackend)
	var id uint64
	if !local {
		var err error
		id, err = openPromptPlayback(ctx, audio, promptSoundConnecting)
		if err != nil {
			return err
		}
		defer audio.StopPlayback(id)
	}
	for ctx.Err() == nil {
		next := time.Now().Add(connectingPromptInterval)
		if local {
			if err := playPromptSound(ctx, audio, promptSoundConnecting, true); err != nil {
				return err
			}
		} else if err := writePromptPCM(ctx, audio, id, promptSoundPCM(promptSoundConnecting)); err != nil {
			return err
		}
		if err := sleepWithContext(ctx, time.Until(next)); err != nil {
			return err
		}
	}
	return ctx.Err()
}

func playPromptSound(ctx context.Context, audio tts.AudioServiceBackend, kind promptSoundKind, wait bool) error {
	if audio == nil {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	playbackID, err := openPromptPlayback(ctx, audio, kind)
	if err != nil {
		return err
	}

	stopPlayback := true
	defer func() {
		if stopPlayback {
			_ = audio.StopPlayback(playbackID)
		}
	}()

	if err := writePromptPCM(ctx, audio, playbackID, promptSoundPCM(kind)); err != nil {
		return err
	}
	if err := audio.WritePlayChunk(playbackID, nil, true); err != nil {
		return fmt.Errorf("finish prompt playback: %w", err)
	}

	if wait {
		if err := waitPromptPlayback(ctx, audio, kind); err != nil {
			return err
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	stopPlayback = false
	return nil
}

func writePromptPCM(ctx context.Context, audio tts.AudioServiceBackend, id uint64, pcm []byte) error {
	for chunk := range slices.Chunk(pcm, playbackChunkBytes) {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := audio.WritePlayChunk(id, chunk, false); err != nil {
			return fmt.Errorf("write prompt playback: %w", err)
		}
	}
	return ctx.Err()
}

func openPromptPlayback(ctx context.Context, audio tts.AudioServiceBackend, kind promptSoundKind) (uint64, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	format := tts.AudioFormat{SampleRate: promptSoundSampleRate, Channels: promptSoundChannels, BitWidth: promptSoundBitWidth}
	id, err := startPromptPlayback(audio, format, true)
	if err != nil && retryablePromptStartPlaybackError(err) {
		if err := sleepWithContext(ctx, promptSoundRetryDelay); err != nil {
			return 0, err
		}
		// The ready cue waits for the connection loop to exit. Never put
		// that loop in audio_service's long, non-cancellable busy retry.
		id, err = startPromptPlayback(audio, format, kind == promptSoundConnecting)
	}
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return 0, ctxErr
		}
		return 0, fmt.Errorf("start prompt playback: %w", err)
	}
	return id, nil
}

func startPromptPlayback(audio tts.AudioServiceBackend, format tts.AudioFormat, once bool) (uint64, error) {
	if service, ok := unwrapVoiceSessionPlayback(audio).(*audioBackend); ok && service.c != nil {
		serviceFormat := AudioFormat{
			SampleRate: uint32(format.SampleRate),
			Channels:   uint32(format.Channels),
			BitWidth:   uint32(format.BitWidth),
		}
		if once {
			result, err := service.c.startPlaybackOnce(serviceFormat)
			if err != nil {
				return 0, err
			}
			return result.SessionID, nil
		}
		result, err := service.c.StartPlayback(serviceFormat)
		if err != nil {
			return 0, err
		}
		return result.SessionID, nil
	}
	return audio.StartPlayback(format)
}

func waitPromptPlayback(ctx context.Context, audio tts.AudioServiceBackend, kind promptSoundKind) error {
	if drainer, ok := unwrapVoiceSessionPlayback(audio).(interface{ WaitForPlaybackDrain(context.Context) error }); ok {
		waitCtx, cancel := context.WithTimeout(ctx, promptSoundDrainTimeout)
		defer cancel()
		if err := drainer.WaitForPlaybackDrain(waitCtx); err != nil {
			return err
		}
	}

	// No microphone follows an individual pulse or the end cue.
	if kind == promptSoundConnecting || kind == promptSoundSessionEnd {
		return nil
	}
	return sleepWithContext(ctx, promptSoundSettleDelay)
}

func retryablePromptStartPlaybackError(err error) bool {
	var statusErr *audioStatusError
	return errors.As(err, &statusErr) && statusErr.op == "start_playback" && statusErr.status == "SERVICE_RECOVERING"
}

func promptSoundPCM(kind promptSoundKind) []byte {
	switch kind {
	case promptSoundConnecting:
		return connectingPromptPCM
	case promptSoundSessionReady:
		return sessionReadyPromptPCM
	case promptSoundSessionEnd:
		return sessionEndPromptPCM
	case promptSoundAgentSend:
		return synthPromptPCM([]promptTone{
			{frequency: 740, duration: 55 * time.Millisecond},
			{frequency: 0, duration: 20 * time.Millisecond},
			{frequency: 980, duration: 70 * time.Millisecond},
		})
	default:
		return nil
	}
}

// WriteAgentSendCue queues the Classic submission sound on the open Realtime
// speaker. Leave the stream open for the provider's response.
func WriteAgentSendCue(audio tts.AudioServiceBackend, sessionID uint64, format AudioFormat) error {
	if format.SampleRate == 0 || format.Channels != promptSoundChannels || format.BitWidth != promptSoundBitWidth {
		return errors.New("unsupported agent cue playback format")
	}
	pcm := promptSoundPCM(promptSoundAgentSend)
	if format.SampleRate != promptSoundSampleRate {
		pcm = tts.NewPCM16MonoResampler(promptSoundSampleRate, int(format.SampleRate)).Write(pcm)
	}
	for chunk := range slices.Chunk(pcm, playbackChunkBytes) {
		if err := audio.WritePlayChunk(sessionID, chunk, false); err != nil {
			return err
		}
	}
	return nil
}

func promptSoundDurationMS(kind promptSoundKind) int64 {
	pcm := promptSoundPCM(kind)
	bytesPerSample := promptSoundBitWidth / 8
	frameBytes := promptSoundChannels * bytesPerSample
	if frameBytes <= 0 || promptSoundSampleRate <= 0 {
		return 0
	}
	frames := len(pcm) / frameBytes
	return int64(frames) * 1000 / promptSoundSampleRate
}

type promptTone struct {
	frequency float64
	duration  time.Duration
}

func synthPromptPCM(tones []promptTone) []byte {
	totalSamples := 0
	for _, tone := range tones {
		totalSamples += int(tone.duration * promptSoundSampleRate / time.Second)
	}
	pcm := make([]byte, totalSamples*2)

	offset := 0
	for _, tone := range tones {
		samples := int(tone.duration * promptSoundSampleRate / time.Second)
		for i := 0; i < samples; i++ {
			var sample int16
			if tone.frequency > 0 {
				phase := 2 * math.Pi * tone.frequency * float64(i) / promptSoundSampleRate
				envelope := promptEnvelope(i, samples)
				sample = int16(math.Sin(phase) * envelope * 9000)
			}
			binary.LittleEndian.PutUint16(pcm[offset:], uint16(sample))
			offset += 2
		}
	}
	return pcm
}

func promptEnvelope(i, samples int) float64 {
	const fadeSamples = promptSoundSampleRate / 200 // 5ms
	if samples <= fadeSamples*2 {
		return 1
	}
	if i < fadeSamples {
		return float64(i) / fadeSamples
	}
	if remaining := samples - i - 1; remaining < fadeSamples {
		return float64(remaining) / fadeSamples
	}
	return 1
}
