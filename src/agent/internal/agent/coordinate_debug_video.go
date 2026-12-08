package agent

import (
	"errors"
	"fmt"
	"mime/multipart"
	"net/http"
	"net/textproto"
	"strconv"
	"time"

	"aico-agent/internal/agent/screenprovider"
)

func (s *Server) handleVideoPreview(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_, _ = w.Write([]byte(videoPreviewHTML))
}

func (s *Server) handleCoordinateDebugVideo(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	fps, quality := 30, 80
	for _, option := range []struct {
		name string
		max  int
		out  *int
	}{{"fps", 60, &fps}, {"quality", 100, &quality}} {
		if value, present := r.URL.Query()[option.name]; present {
			if len(value) != 1 {
				http.Error(w, "Invalid "+option.name, http.StatusBadRequest)
				return
			}
			n, err := strconv.Atoi(value[0])
			if err != nil || n < 1 || n > option.max {
				http.Error(w, "Invalid "+option.name, http.StatusBadRequest)
				return
			}
			*option.out = n
		}
	}
	if s.runtime == nil {
		http.Error(w, "Frame Service is not configured", http.StatusServiceUnavailable)
		return
	}
	// Snapshot configuration once; a long preview must not block config reloads.
	socket := s.runtime.ConfigSnapshot().HID.FrameSocketOrDefault()
	writer := multipart.NewWriter(w)
	_ = writer.SetBoundary("aico-frame")
	controller := http.NewResponseController(w)
	started := false
	streamStarted := time.Now()
	var frames, lastSeq uint64
	err := screenprovider.NewFrameService(socket).StreamJPEG(r.Context(), fps, quality,
		func(meta *screenprovider.FrameMetadata, jpeg []byte) error {
			_ = controller.SetWriteDeadline(time.Now().Add(5 * time.Second))
			if !started {
				w.Header().Set("Content-Type", "multipart/x-mixed-replace; boundary="+writer.Boundary())
				w.Header().Set("Cache-Control", "no-store")
				w.Header().Set("X-Accel-Buffering", "no")
				w.Header().Set("X-Content-Type-Options", "nosniff")
				started = true
			}
			part, err := writer.CreatePart(textproto.MIMEHeader{
				"Content-Type":   {"image/jpeg"},
				"Content-Length": {strconv.Itoa(len(jpeg))},
				"X-Frame-Seq":    {strconv.FormatUint(meta.Seq, 10)},
				"X-Frame-Width":  {strconv.FormatUint(uint64(meta.Width), 10)},
				"X-Frame-Height": {strconv.FormatUint(uint64(meta.Height), 10)},
			})
			if err != nil {
				return err
			}
			if _, err := part.Write(jpeg); err != nil {
				return err
			}
			if err := controller.Flush(); err != nil {
				return err
			}
			frames++
			lastSeq = meta.Seq
			return nil
		})
	if s.logger != nil {
		if r.Context().Err() != nil {
			s.logger.Info("Video preview disconnected: fps=%d quality=%d frames=%d last_seq=%d elapsed_ms=%d", fps, quality, frames, lastSeq, time.Since(streamStarted).Milliseconds())
		} else {
			s.logger.Warn("Video preview interrupted: fps=%d quality=%d frames=%d last_seq=%d elapsed_ms=%d error=%v", fps, quality, frames, lastSeq, time.Since(streamStarted).Milliseconds(), err)
		}
	}
	if !started && r.Context().Err() == nil {
		status := http.StatusServiceUnavailable
		if errors.Is(err, screenprovider.ErrInvalidVideoFrame) {
			status = http.StatusUnprocessableEntity
		}
		http.Error(w, fmt.Sprintf("Video preview unavailable: %v", err), status)
	}
}
