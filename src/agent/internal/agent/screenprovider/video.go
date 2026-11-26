package screenprovider

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"time"
)

// StreamJPEG retains one subscription until cancellation, a transport error or
// a consumer error. A slow consumer applies backpressure only to its own socket.
func (c *FrameService) StreamJPEG(ctx context.Context, fps, quality int, consume func(*FrameMetadata, []byte) error) error {
	if fps < 1 || fps > 60 || quality < 1 || quality > 100 || consume == nil {
		return fmt.Errorf("invalid video stream options")
	}
	dialer := net.Dialer{Timeout: 5 * time.Second}
	conn, err := dialer.DialContext(ctx, "unix", c.socketPath)
	if err != nil {
		return fmt.Errorf("connect frame service: %w", err)
	}
	defer conn.Close()
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stop()
	request, err := json.Marshal(map[string]any{
		"type": "request", "method": "video_stream", "format": "jpeg",
		"fps": fps, "quality": quality, "timeout_ms": 10000,
	})
	if err != nil {
		return err
	}
	_ = conn.SetWriteDeadline(time.Now().Add(5 * time.Second))
	if err := WriteUDSMessage(conn, request, nil); err != nil {
		return err
	}
	for {
		_ = conn.SetReadDeadline(time.Now().Add(frameServiceCaptureTimeout))
		header, jpeg, err := ReadUDSMessage(conn)
		if err != nil {
			return err
		}
		var response struct {
			Method string `json:"method"`
			frameResponse
		}
		if err := json.Unmarshal(header, &response); err != nil {
			return fmt.Errorf("parse video frame: %w", err)
		}
		if response.Method != "video_stream" || response.Status != "OK" {
			return fmt.Errorf("frame service video: %s", response.Status)
		}
		meta := &response.Frame
		if meta.PixelFormat != "jpeg" || meta.Width == 0 || meta.Height == 0 ||
			meta.Stale || meta.Bytes != uint64(len(jpeg)) || len(jpeg) < 4 ||
			jpeg[0] != 0xff || jpeg[1] != 0xd8 || jpeg[len(jpeg)-2] != 0xff || jpeg[len(jpeg)-1] != 0xd9 {
			return fmt.Errorf("invalid JPEG video frame")
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := consume(meta, jpeg); err != nil {
			return err
		}
	}
}
