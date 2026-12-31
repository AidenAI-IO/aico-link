package agent

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"aico-agent/internal/providerretry"
)

const (
	defaultDashScopeEndpoint    = "wss://dashscope.aliyuncs.com/api-ws/v1/realtime"
	defaultDashScopeModel       = "qwen3-asr-flash-realtime"
	dashScopeConnTimeout        = 15 * time.Second
	dashScopePacketMillis       = 100
	dashScopeOneShotReadTimeout = 30 * time.Second
)

// DashScopeRealtimeSTT implements STT using Alibaba DashScope's real-time
// WebSocket API (qwen3-asr-flash-realtime). It supports both streaming upload
// and one-shot TranscribeWAV (which opens a WebSocket, sends all audio, then closes).
type DashScopeRealtimeSTT struct {
	apiKey   string
	model    string
	endpoint string
	language string
	proxy    ProxyConfig
}

// NewDashScopeRealtimeSTT creates a new DashScope real-time STT client.
func NewDashScopeRealtimeSTT(apiKey, model, endpoint, language string) *DashScopeRealtimeSTT {
	if model == "" || !isDashScopeModel(model) {
		model = defaultDashScopeModel
	}
	if endpoint == "" {
		endpoint = defaultDashScopeEndpoint
	}
	return &DashScopeRealtimeSTT{
		apiKey:   apiKey,
		model:    model,
		endpoint: endpoint,
		language: language,
	}
}

// Capabilities reports that this provider supports streaming upload.
func (s *DashScopeRealtimeSTT) Capabilities() STTCapabilities {
	return STTCapabilities{
		SupportsStreamingUpload:       true,
		SupportsInterimResults:        true,
		SupportsSegmentFinals:         true,
		SupportsProviderEndpointing:   true,
		SupportsStreamingCancellation: true,
	}
}

// TranscribeWAV performs one-shot transcription by opening a WebSocket session,
// sending all audio at once, and waiting for the final result.
func (s *DashScopeRealtimeSTT) TranscribeWAV(wavData []byte) (string, error) {
	return s.TranscribeWAVWithContext(context.Background(), wavData)
}

// TranscribeWAVWithContext performs one-shot transcription under the caller's
// cancellation scope. The provider-specific timeout is layered on top of it.
func (s *DashScopeRealtimeSTT) TranscribeWAVWithContext(ctx context.Context, wavData []byte) (string, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	return providerretry.Do(ctx, providerretry.VoicePolicy(), func(ctx context.Context) (string, error) { return s.transcribeWAVAttempt(ctx, wavData) })
}

func (s *DashScopeRealtimeSTT) transcribeWAVAttempt(ctx context.Context, wavData []byte) (string, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	pcm, sampleRate, err := extractPCMFromWAV(wavData)
	if err != nil {
		return "", fmt.Errorf("dashscope stt: %w", err)
	}

	ctx, cancel := context.WithTimeout(ctx, dashScopeOneShotReadTimeout)
	defer cancel()

	uploader, err := s.newUploader(ctx, STTStreamConfig{
		SampleRate: sampleRate,
		Channels:   1,
		BitWidth:   16,
	})
	if err != nil {
		return "", fmt.Errorf("dashscope stt one-shot: %w", err)
	}

	if err := uploader.UploadPCM(pcm); err != nil {
		_ = uploader.Close()
		return "", fmt.Errorf("dashscope stt one-shot upload: %w", err)
	}

	transcript, err := uploader.Finalize()
	_ = uploader.Close()
	if err != nil {
		return "", fmt.Errorf("dashscope stt one-shot finalize: %w", err)
	}
	return transcript, nil
}

// NewStreamingUploader creates a new streaming STT session over WebSocket.
func (s *DashScopeRealtimeSTT) NewStreamingUploader(ctx context.Context, cfg STTStreamConfig) (STTStreamUploader, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	policy := providerretry.VoicePolicy()
	policy.Timeout = 0 // Successful uploaders retain the caller's live context.
	return providerretry.Do(ctx, policy, func(ctx context.Context) (STTStreamUploader, error) { return s.newUploader(ctx, cfg) })
}

// isDashScopeModel returns true if the model name is a valid DashScope ASR model.
func isDashScopeModel(model string) bool {
	m := strings.ToLower(model)
	return strings.Contains(m, "qwen") || strings.Contains(m, "paraformer")
}

func (s *DashScopeRealtimeSTT) buildEndpointURL() string {
	base := strings.TrimRight(s.endpoint, "/")
	if strings.Contains(base, "?") {
		return base + "&model=" + s.model
	}
	return base + "?model=" + s.model
}

func (s *DashScopeRealtimeSTT) newUploader(ctx context.Context, cfg STTStreamConfig) (*dashScopeUploader, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if s.apiKey == "" {
		return nil, fmt.Errorf("dashscope STT: api_key is required")
	}
	if cfg.SampleRate <= 0 {
		return nil, fmt.Errorf("dashscope STT: sample_rate must be > 0")
	}
	if cfg.Channels != 1 {
		return nil, fmt.Errorf("dashscope STT: only mono audio supported, got %d channels", cfg.Channels)
	}
	if cfg.BitWidth != 16 {
		return nil, fmt.Errorf("dashscope STT: only 16-bit PCM supported, got %d", cfg.BitWidth)
	}

	dialer, err := newProxyWebSocketDialer(s.proxy, dashScopeConnTimeout)
	if err != nil {
		return nil, fmt.Errorf("dashscope STT: configure websocket proxy: %w", err)
	}

	header := http.Header{}
	header.Set("Authorization", "Bearer "+s.apiKey)

	endpoint := s.buildEndpointURL()
	conn, _, err := providerretry.Dial(ctx, &dialer, endpoint, header)
	if err != nil {
		return nil, fmt.Errorf("dashscope STT: dial websocket: %w", err)
	}

	packetBytes := cfg.SampleRate * cfg.Channels * (cfg.BitWidth / 8) * dashScopePacketMillis / 1000
	if packetBytes <= 0 {
		return nil, fmt.Errorf("dashscope STT: invalid sample rate %d produces zero-byte packets", cfg.SampleRate)
	}

	uploader := &dashScopeUploader{
		conn:    conn,
		packets: sttPCMPacketBuffer{packetBytes: packetBytes},
		done:    make(chan struct{}),
		ready:   make(chan struct{}),
		ctx:     ctx,
		events:  newTranscriptEventQueue(),
	}

	go uploader.readLoop()

	// Send session.update to configure the recognition session (manual turn detection).
	session := dashScopeSession{
		Modalities:       []string{"text"},
		InputAudioFormat: "pcm",
		SampleRate:       cfg.SampleRate,
		TurnDetection:    json.RawMessage("null"),
	}
	if s.language != "" {
		switch s.language {
		case "zh":
			session.Language = "zh-CN"
		case "en":
			session.Language = "en-US"
		default:
			session.Language = s.language
		}
	}

	sessionUpdate := dashScopeMessage{
		EventID: "evt_" + strconv.FormatInt(time.Now().UnixNano(), 36),
		Type:    "session.update",
		Session: &session,
	}

	if err := conn.WriteJSON(sessionUpdate); err != nil {
		_ = conn.Close()
		return nil, fmt.Errorf("dashscope STT: send session.update: %w", err)
	}

	// Wait for session.created or session.updated before sending audio.
	timer := time.NewTimer(dashScopeConnTimeout)
	defer timer.Stop()
	select {
	case <-uploader.ready:
	case <-uploader.done:
		return nil, fmt.Errorf("dashscope STT: session setup failed: %w", uploader.readErr())
	case <-ctx.Done():
		_ = conn.Close()
		return nil, fmt.Errorf("dashscope STT: context cancelled waiting for session ready: %w", ctx.Err())
	case <-timer.C:
		_ = conn.Close()
		return nil, fmt.Errorf("dashscope STT: session ready timeout: %w", context.DeadlineExceeded)
	}

	return uploader, nil
}

// extractPCMFromWAV strips the WAV header and returns raw PCM data and sample rate.
func extractPCMFromWAV(wavData []byte) ([]byte, int, error) {
	if len(wavData) < 44 {
		return nil, 0, fmt.Errorf("WAV data too short (%d bytes)", len(wavData))
	}
	if string(wavData[0:4]) != "RIFF" || string(wavData[8:12]) != "WAVE" {
		return nil, 0, fmt.Errorf("not a valid WAV file")
	}

	var pcm []byte
	var rate int
	for rest := wavData[12:]; len(rest) >= 8; {
		id := string(rest[:4])
		size := binary.LittleEndian.Uint32(rest[4:])
		rest = rest[8:]
		// Validate before converting to int on 32-bit ARM.
		if uint64(size) > uint64(len(rest)) {
			return nil, 0, fmt.Errorf("invalid wav chunk")
		}
		chunk := rest[:size]
		rest = rest[size:]
		if size%2 != 0 && len(rest) != 0 {
			rest = rest[1:]
		}
		switch id {
		case "fmt ":
			if len(chunk) < 16 {
				return nil, 0, fmt.Errorf("WAV fmt chunk too short")
			}
			audioFormat := binary.LittleEndian.Uint16(chunk)
			numChannels := binary.LittleEndian.Uint16(chunk[2:])
			rate = int(binary.LittleEndian.Uint32(chunk[4:]))
			bitsPerSample := binary.LittleEndian.Uint16(chunk[14:])
			if audioFormat != 1 {
				return nil, 0, fmt.Errorf("WAV must be PCM format (got format %d)", audioFormat)
			}
			if numChannels != 1 {
				return nil, 0, fmt.Errorf("WAV must be mono (got %d channels)", numChannels)
			}
			if bitsPerSample != 16 {
				return nil, 0, fmt.Errorf("WAV must be 16-bit (got %d bits)", bitsPerSample)
			}
		case "data":
			pcm = chunk
		}
		if pcm != nil && rate > 0 {
			return pcm, rate, nil
		}
	}
	return nil, 0, fmt.Errorf("WAV missing format or data")
}

// --- DashScope protocol message types ---

type dashScopeMessage struct {
	EventID string            `json:"event_id"`
	Type    string            `json:"type"`
	Session *dashScopeSession `json:"session,omitempty"`
	Audio   string            `json:"audio,omitempty"`
}

type dashScopeSession struct {
	Modalities       []string        `json:"modalities"`
	InputAudioFormat string          `json:"input_audio_format"`
	SampleRate       int             `json:"sample_rate"`
	Language         string          `json:"language,omitempty"`
	TurnDetection    json.RawMessage `json:"turn_detection,omitempty"`
}

type dashScopeServerEvent struct {
	EventID    string                 `json:"event_id"`
	Type       string                 `json:"type"`
	ItemID     string                 `json:"item_id,omitempty"`
	Transcript string                 `json:"transcript,omitempty"`
	Text       string                 `json:"text,omitempty"`
	Error      *dashScopeErrorPayload `json:"error,omitempty"`
}

type dashScopeErrorPayload struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}
