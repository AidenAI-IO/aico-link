package screenprovider

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"time"
)

// ErrInvalidVideoFrame marks a terminal protocol or frame-validation failure.
var ErrInvalidVideoFrame = errors.New("invalid video frame")

// StreamJPEG retains one subscription until cancellation, a transport error or
// a consumer error. A slow consumer applies backpressure only to its own socket.
func (c *FrameService) StreamJPEG(ctx context.Context, fps, quality int, consume func(*FrameMetadata, []byte) error) error {
	if fps < 1 || fps > 60 || quality < 1 || quality > 100 || consume == nil {
		return fmt.Errorf("invalid video stream options")
	}
	return c.streamVideo(ctx, "jpeg", fps, quality, 4000000, consume)
}

// StreamH264 emits complete Annex B access units from the hardware encoder.
func (c *FrameService) StreamH264(ctx context.Context, fps, bitrate int, consume func(*FrameMetadata, []byte) error) error {
	return c.streamEncodedVideo(ctx, "h264", fps, bitrate, consume)
}

// StreamH265 emits complete Annex B HEVC Main access units from the hardware encoder.
func (c *FrameService) StreamH265(ctx context.Context, fps, bitrate int, consume func(*FrameMetadata, []byte) error) error {
	return c.streamEncodedVideo(ctx, "h265", fps, bitrate, consume)
}

func (c *FrameService) streamEncodedVideo(ctx context.Context, codec string, fps, bitrate int, consume func(*FrameMetadata, []byte) error) error {
	if fps < 1 || fps > 30 || bitrate < 128000 || bitrate > 20000000 || consume == nil {
		return fmt.Errorf("invalid %s stream options", codec)
	}
	return c.streamVideo(ctx, codec, fps, 80, bitrate, consume)
}

func (c *FrameService) streamVideo(ctx context.Context, format string, fps, quality, bitrate int, consume func(*FrameMetadata, []byte) error) error {
	dialer := net.Dialer{Timeout: 5 * time.Second}
	conn, err := dialer.DialContext(ctx, "unix", c.socketPath)
	if err != nil {
		return fmt.Errorf("connect frame service: %w", err)
	}
	defer conn.Close()
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stop()
	request, err := json.Marshal(map[string]any{
		"type": "request", "method": "video_stream", "format": format,
		"fps": fps, "quality": quality, "bitrate": bitrate, "timeout_ms": 10000,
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
		if errors.Is(err, errInvalidUDSLength) {
			return fmt.Errorf("%w: %v", ErrInvalidVideoFrame, err)
		}
		if err != nil {
			return err
		}
		var response struct {
			Method string `json:"method"`
			frameResponse
		}
		if err := json.Unmarshal(header, &response); err != nil {
			return fmt.Errorf("%w: parse video frame: %v", ErrInvalidVideoFrame, err)
		}
		if response.Method != "video_stream" {
			return fmt.Errorf("%w: unexpected method %q", ErrInvalidVideoFrame, response.Method)
		}
		if response.Status != "OK" {
			return fmt.Errorf("frame service video: %s", response.Status)
		}
		meta := &response.Frame
		validPayload := len(jpeg) >= 4
		if format == "jpeg" {
			validPayload = validPayload && jpeg[0] == 0xff && jpeg[1] == 0xd8 && jpeg[len(jpeg)-2] == 0xff && jpeg[len(jpeg)-1] == 0xd9
		} else {
			validPayload = validPayload && meta.CaptureTSNS > 0 && validAnnexBAccessUnit(jpeg, format == "h265")
		}
		if meta.PixelFormat != format || meta.Width == 0 || meta.Height == 0 || meta.Width > 4096 || meta.Height > 4096 ||
			meta.Stale || meta.Bytes != uint64(len(jpeg)) || !validPayload {
			return ErrInvalidVideoFrame
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := consume(meta, jpeg); err != nil {
			return err
		}
	}
}

// Require Annex B framing and a video slice; parameter sets alone are not frames.
func validH264AccessUnit(data []byte) bool {
	return validAnnexBAccessUnit(data, false)
}

func validAnnexBAccessUnit(data []byte, hevc bool) bool {
	slice := false
	for len(data) > 0 {
		prefix := 0
		if len(data) >= 4 && data[0] == 0 && data[1] == 0 && data[2] == 0 && data[3] == 1 {
			prefix = 4
		} else if len(data) >= 3 && data[0] == 0 && data[1] == 0 && data[2] == 1 {
			prefix = 3
		}
		if prefix == 0 || len(data) <= prefix || data[prefix]&0x80 != 0 {
			return false
		}
		next := len(data)
		for i := prefix + 1; i+2 < len(data); i++ {
			if data[i] == 0 && data[i+1] == 0 && (data[i+2] == 1 || (i+3 < len(data) && data[i+2] == 0 && data[i+3] == 1)) {
				next = i
				break
			}
		}
		if hevc {
			// HEVC has a two-byte header; temporal_id_plus1 must be nonzero.
			if next <= prefix+2 || data[prefix+1]&7 == 0 {
				return false
			}
			kind := (data[prefix] >> 1) & 63
			if kind > 40 {
				return false
			}
			slice = slice || kind <= 31
		} else {
			kind := data[prefix] & 31
			if kind < 1 || kind > 12 {
				return false
			}
			slice = slice || kind == 1 || kind == 5
		}
		data = data[next:]
	}
	return slice
}
