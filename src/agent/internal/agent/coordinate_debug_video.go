package agent

import (
	"errors"
	"fmt"
	"mime/multipart"
	"net/http"
	"net/textproto"
	"strconv"
	"time"

	"aico-agent/internal/agent/screen"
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
	control := r.URL.Query().Get("control") == "1"
	if values, present := r.URL.Query()["control"]; present && (len(values) != 1 || (values[0] != "0" && values[0] != "1")) {
		http.Error(w, "Invalid control", http.StatusBadRequest)
		return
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
	var active screen.ScreenActiveArea
	var geometry screenprovider.FrameMetadata
	var analyzedAt time.Time
	err := screenprovider.NewFrameService(socket).StreamJPEG(r.Context(), fps, quality,
		func(meta *screenprovider.FrameMetadata, jpeg []byte) error {
			headers := videoFrameHeaders(meta, len(jpeg))
			if control {
				// Decode at most once a second, only for control subscriptions.
				// Full-rate previews retain the existing DMA/JPEG path unchanged.
				if time.Since(analyzedAt) >= time.Second || !sameVideoGeometry(geometry, *meta) {
					active = videoFrameActiveArea(meta, jpeg, s.coordinateDebugScreen())
					geometry = *meta
					analyzedAt = time.Now()
					// Video does not store screenshots, but a return to portrait
					// must clear the same landscape touchpad calibration.
					if tools := s.runtime.toolSnapshot(); active.Valid && tools != nil && tools.touchpadTurn != nil {
						tools.touchpadTurn.observeScreenshot(active.Width, active.Height)
					}
				}
				if active.Valid {
					headers.Set("X-Frame-Active-X", strconv.Itoa(active.X))
					headers.Set("X-Frame-Active-Y", strconv.Itoa(active.Y))
					headers.Set("X-Frame-Active-Width", strconv.Itoa(active.Width))
					headers.Set("X-Frame-Active-Height", strconv.Itoa(active.Height))
				}
				if provider, ok := videoControlTouchpad(mnkProviderFromRuntime(s.runtime)); ok {
					headers.Set("X-Frame-Touchpad-Turn", strconv.Itoa(int(provider.TouchpadTurn())))
				}
			}
			_ = controller.SetWriteDeadline(time.Now().Add(5 * time.Second))
			if !started {
				w.Header().Set("Content-Type", "multipart/x-mixed-replace; boundary="+writer.Boundary())
				w.Header().Set("Cache-Control", "no-store")
				w.Header().Set("X-Accel-Buffering", "no")
				w.Header().Set("X-Content-Type-Options", "nosniff")
				started = true
			}
			part, err := writer.CreatePart(headers)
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

func sameVideoGeometry(a, b screenprovider.FrameMetadata) bool {
	return a.Width == b.Width && a.Height == b.Height && a.SourceWidth == b.SourceWidth && a.SourceHeight == b.SourceHeight &&
		a.CropX == b.CropX && a.CropY == b.CropY && a.CropWidth == b.CropWidth && a.CropHeight == b.CropHeight
}

func videoFrameHeaders(meta *screenprovider.FrameMetadata, length int) textproto.MIMEHeader {
	headers := textproto.MIMEHeader{
		"Content-Type": {"image/jpeg"}, "Content-Length": {strconv.Itoa(length)},
		"X-Frame-Seq": {strconv.FormatUint(meta.Seq, 10)},
	}
	for name, value := range map[string]uint32{
		"Width": meta.Width, "Height": meta.Height, "Source-Width": meta.SourceWidth, "Source-Height": meta.SourceHeight,
		"Crop-X": meta.CropX, "Crop-Y": meta.CropY, "Crop-Width": meta.CropWidth, "Crop-Height": meta.CropHeight,
	} {
		headers.Set("X-Frame-"+name, strconv.FormatUint(uint64(value), 10))
	}
	return headers
}

func videoFrameActiveArea(meta *screenprovider.FrameMetadata, jpeg []byte, state *screen.ScreenState) screen.ScreenActiveArea {
	width, height, crop, ok := frameMetadataSourceActiveArea(meta)
	if !ok {
		return screen.ScreenActiveArea{}
	}
	// The JPEG detector needs source pixels. For an already cropped stream,
	// its explicit crop rectangle is the only available activity geometry.
	if crop.X != 0 || crop.Y != 0 || crop.Width != width || crop.Height != height {
		return crop
	}
	if active := detectScreenshotActiveAreaForScreen(state, jpeg, width, height); active.Valid {
		return active
	}
	return crop
}
