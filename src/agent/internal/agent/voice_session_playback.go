package agent

import (
	"strings"

	"aico-agent/internal/agent/tts"
)

// SetPlaybackPreview is optional presentation metadata for audio transports.
// It never changes synthesis, playback, or response admission.
func SetPlaybackPreview(audio tts.AudioServiceBackend, text string) {
	if target, ok := audio.(interface{ SetPlaybackPreview(string) }); ok {
		target.SetPlaybackPreview(playbackPreviewText(text))
	}
}

// ClearPlaybackPreview removes text, a preview whose speech never played,
// unless a newer reply has already replaced it.
func ClearPlaybackPreview(audio tts.AudioServiceBackend, text string) {
	if target, ok := audio.(interface{ ClearPlaybackPreview(string) }); ok {
		if text = playbackPreviewText(text); text != "" {
			target.ClearPlaybackPreview(text)
		}
	}
}

func playbackPreviewText(text string) string {
	text = strings.TrimSpace(text)
	if runes := []rune(text); len(runes) > 160 {
		text = string(runes[:160])
	}
	return text
}

// voiceSessionPlayback plays replies for a voice conversation. A muted
// speaker plays silence in place of the reply, so playback timing and
// barge-in behave as if it were audible.
type voiceSessionPlayback struct {
	tts.AudioServiceBackend
	voice *RealtimeVoiceSession
}

func (p voiceSessionPlayback) SetPlaybackPreview(text string) {
	SetPlaybackPreview(p.AudioServiceBackend, text)
}

func (p voiceSessionPlayback) ClearPlaybackPreview(text string) {
	ClearPlaybackPreview(p.AudioServiceBackend, text)
}

func (p voiceSessionPlayback) WritePlayChunk(sessionID uint64, data []byte, isFinal bool) error {
	if len(data) > 0 && p.voice.SpeakerMuted() {
		data = make([]byte, len(data))
	}
	return p.AudioServiceBackend.WritePlayChunk(sessionID, data, isFinal)
}

// voicePlayback returns where a reply plays: device outside a conversation,
// otherwise the conversation's route (the browser that started it, or
// device) with its speaker mute applied.
func voicePlayback(voice *RealtimeVoiceSession, device tts.AudioServiceBackend) tts.AudioServiceBackend {
	if voice == nil {
		return device
	}
	if voice.Route() == RealtimeAudioRouteWeb {
		device = voice.Audio().Playback()
	}
	if device == nil {
		return nil
	}
	return voiceSessionPlayback{AudioServiceBackend: device, voice: voice}
}

// unwrapVoiceSessionPlayback returns the backend under a voice conversation
// wrapper, for callers that use audio_service directly.
func unwrapVoiceSessionPlayback(audio tts.AudioServiceBackend) tts.AudioServiceBackend {
	if wrapped, ok := audio.(voiceSessionPlayback); ok {
		return wrapped.AudioServiceBackend
	}
	return audio
}
