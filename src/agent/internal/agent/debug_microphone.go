package agent

import (
	"context"
	"errors"
	"net/http"
	"time"

	"aico-agent/internal/logging"
	"nhooyr.io/websocket"
)

const (
	debugMicRate     = 16000
	debugMicLimit    = 60 * time.Second
	debugMicMaxBytes = pcmWAVHeaderSize + 2*debugMicRate*int(debugMicLimit/time.Second)
	// A full uncompressed WAV takes about a minute at 32 KB/s.
	debugMicWriteTimeout = 75 * time.Second
	// Allow for the last chunk read including fallback, stop and drain.
	debugMicFinalizeTimeout = 40 * time.Second
)

// One same-origin socket owns one board recording. A text "stop" or the
// time limit finalizes it; disconnecting releases capture without saving it.
func (s *Server) handleDebugMicrophone(w http.ResponseWriter, r *http.Request) {
	mode := r.URL.Query().Get("mode")
	if mode != "processed" && mode != "raw" {
		http.Error(w, "Invalid recording mode", http.StatusBadRequest)
		return
	}
	_ = http.NewResponseController(w).SetReadDeadline(time.Time{})
	// Apple's WebSocket client can reject the compressed WAV as a protocol
	// error even though the short "recording" message succeeds.
	conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{
		CompressionMode: websocket.CompressionDisabled,
	})
	if err != nil {
		return
	}
	conn.SetReadLimit(16)
	// On automatic stop the pending socket read must outlive the WAV write.
	const sessionTimeout = 15*time.Second + debugMicLimit + debugMicFinalizeTimeout + debugMicWriteTimeout
	ctx, cancel := context.WithTimeout(r.Context(), sessionTimeout)
	defer cancel()
	defer conn.Close(websocket.StatusNormalClosure, "")
	wav, err := s.recordDebugMicrophone(ctx, conn, mode)
	if err != nil {
		_ = conn.Write(ctx, websocket.MessageText, []byte(err.Error()))
		return
	}
	writeCtx, cancelWrite := context.WithTimeout(ctx, debugMicWriteTimeout)
	defer cancelWrite()
	if err := conn.Write(writeCtx, websocket.MessageBinary, wav); err != nil {
		logging.Warnf("agent", "audio", "Failed to send debug microphone WAV: %v", err)
	}
}

func (s *Server) recordDebugMicrophone(ctx context.Context, conn *websocket.Conn, mode string) ([]byte, error) {
	cfg := s.runtime.ConfigSnapshot().Audio
	client := NewAudioServiceClient(cfg.SocketOrDefault())
	// A separate operation prevents older services from silently treating raw
	// as processed or replacing a voice session they already own.
	resp, _, err := client.sendRequest(audioRequest{
		Op: "start_debug_recording", Mode: mode, MicSensitivity: cfg.MicSensitivityOrDefault(),
		SampleRate: debugMicRate, Channels: 1, BitWidth: 16,
	}, 5*time.Second)
	if err != nil {
		return nil, errors.New("Board audio service unavailable.")
	}
	if resp.Status == "SERVICE_RECOVERING" {
		return nil, errors.New("Board microphone is busy. Finish the current recording and try again.")
	}
	if resp.Status != "OK" || resp.SessionID == 0 {
		return nil, errors.New("Could not start recording. Check that the board audio service is up to date.")
	}
	id := uint64(resp.SessionID)
	stream := client.OpenRecordChunkStream(id)
	defer stream.Close()
	wav, err := s.readDebugMicrophone(ctx, conn, stream)
	// Stop and drain even on disconnect. EOF releases the session and may
	// carry the final delayed denoiser samples.
	stopErr := client.StopRecording(id)
	if stopErr != nil {
		// Stop is idempotent. Retry once in case the request was lost, and
		// still drain if only the reply was lost. Never offer a suspect clip.
		_ = client.StopRecording(id)
	}
	tail, drainErr := drainRecordChunks(client, stream.reader, id)
	if stopErr != nil {
		return nil, errors.New("Board recording was interrupted.")
	}
	if err != nil {
		return nil, err
	}
	if drainErr != nil {
		return nil, errors.New("Could not finish the board recording.")
	}
	wav = append(wav, tail...)
	if len(wav) == pcmWAVHeaderSize || len(wav)%2 != 0 {
		return nil, errors.New("No valid audio received from the board microphone.")
	}
	wav = wav[:min(len(wav), debugMicMaxBytes)]
	writePCM16MonoWAVHeader(wav, debugMicRate)
	return wav, nil
}

func (s *Server) readDebugMicrophone(ctx context.Context, conn *websocket.Conn, stream *RecordChunkStream) ([]byte, error) {
	if err := conn.Write(ctx, websocket.MessageText, []byte("recording")); err != nil {
		return nil, err
	}
	stop := make(chan bool, 1)
	go func() {
		kind, data, err := conn.Read(ctx)
		stop <- err == nil && kind == websocket.MessageText && string(data) == "stop"
	}()
	deadline := time.Now().Add(debugMicLimit)
	wav := make([]byte, pcmWAVHeaderSize)
	for time.Now().Before(deadline) && len(wav) < debugMicMaxBytes {
		select {
		case ok := <-stop:
			if !ok {
				return nil, errors.New("Recording canceled.")
			}
			return wav, nil
		default:
		}
		if s.closing.Load() || ctx.Err() != nil {
			return nil, errors.New("Recording canceled.")
		}
		chunk, err := stream.Read(100)
		if err != nil || chunk.EndOfStream {
			return nil, errors.New("Board recording was interrupted.")
		}
		wav = append(wav, chunk.PCM...)
	}
	return wav, nil
}
