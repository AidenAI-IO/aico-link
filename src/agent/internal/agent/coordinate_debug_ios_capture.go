package agent

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"aico-agent/internal/agent/screenprovider"
	"nhooyr.io/websocket"
)

func (s *Server) serveIOSPage(w http.ResponseWriter, preview bool) {
	page := "debug"
	html := debugHTML
	if s.wdaControl() != nil {
		html = strings.Replace(html, `data-page="debug"`, `data-wda="true" data-page="debug"`, 1)
	}
	if preview {
		page = "ios-preview"
		html = strings.Replace(html, "<title>Debug", "<title>Video Preview", 1)
	}
	w.Header().Set("Cache-Control", "no-store")
	io.WriteString(w, strings.Replace(html, `data-page="debug"`, `data-page="`+page+`" data-ios-capture="true"`, 1))
}

func iosCaptureReadOnly(w http.ResponseWriter, _ *http.Request) {
	writeCoordinateDebugTapError(w, http.StatusForbidden, "Use phone BLE control for shared screens.")
}

func (s *Server) captureIOSDebug(ctx context.Context, options coordinateDebugScreenshotOptions) (*coordinateDebugScreenshotResult, error) {
	client := s.link()
	meta, data, info, err := client.LatestFrameWithFormat("jpeg", 0, false, screenprovider.CropHint{})
	if err != nil {
		return nil, fmt.Errorf("start screen sharing in Aico App: %w", err)
	}
	if meta == nil || meta.Stale || meta.PixelFormat != "jpeg" || len(data) == 0 || meta.Width == 0 || meta.Height == 0 {
		return nil, fmt.Errorf("invalid phone frame")
	}
	display := coordinateDebugDisplayScreenshot(data, int(meta.Width), int(meta.Height))
	applyScreenCaptureInfo(&display, info)
	if options.Grounding {
		NewScreenshotTool(client, nil).groundCapture(options.groundingContext(ctx), &display, meta, data, nil, true)
	}
	return &coordinateDebugScreenshotResult{screenshotResult: display, FrameSeq: meta.Seq, SourceWidth: int(meta.Width), SourceHeight: int(meta.Height), Confidence: options.previewConfidence()}, nil
}

// Use a same-origin socket. The viewer initially requests two frames and
// replenishes one per render, bounding outstanding data on slow connections.
func (s *Server) handleIOSFrame(w http.ResponseWriter, r *http.Request) {
	if s.videoPreviewSessions.Add(1) > 2 {
		s.videoPreviewSessions.Add(-1)
		http.Error(w, "Too many video previews", http.StatusTooManyRequests)
		return
	}
	defer s.videoPreviewSessions.Add(-1)
	conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{CompressionMode: websocket.CompressionDisabled})
	if err != nil {
		return
	}
	defer conn.Close(websocket.StatusNormalClosure, "")
	conn.SetReadLimit(8)
	var seq uint64
	for {
		ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
		kind, msg, err := conn.Read(ctx)
		cancel()
		if err != nil || kind != websocket.MessageText || string(msg) != "next" {
			return
		}
		ctx, cancel = context.WithTimeout(r.Context(), 5*time.Second)
		next, backend, jpeg, err := s.nextIOSFrame(ctx, seq)
		if err == nil {
			err = conn.Write(ctx, websocket.MessageText, []byte(backend+":"+strconv.FormatUint(next, 10)))
		}
		if err == nil {
			err = conn.Write(ctx, websocket.MessageBinary, jpeg)
		}
		cancel()
		if err != nil {
			return
		}
		seq = next
	}
}

func (s *Server) nextIOSFrame(ctx context.Context, after uint64) (uint64, string, []byte, error) {
	return s.link().next(ctx, after)
}
