package screenprovider

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"image"
	"image/color"
	"image/jpeg"
	"net"
	"time"
)

// GroundedFrame describes the suffix of a latest_frame payload. All pixel
// coordinates are relative to the original, already cropped JPEG.
type GroundedFrame struct {
	Bytes       uint64            `json:"bytes"`
	Elements    []GroundedElement `json:"elements"`
	Error       string            `json:"error,omitempty"`
	InferenceUS uint32            `json:"inference_us"`
	JPEG        []byte            `json:"-"`
}

type GroundedElement struct {
	ID     int        `json:"id"`
	Center [2]float64 `json:"center"`
	Box    [4]float64 `json:"box"`
}

func (g *GroundedFrame) valid(marked []byte, width, height uint32) bool {
	if g.Bytes != uint64(len(marked)) || g.Elements == nil || len(g.Elements) > 50 {
		return false
	}
	if g.Error != "" {
		return len(marked) == 0 && len(g.Elements) == 0
	}
	if !validJPEGSize(marked, int(width), int(height)) {
		return false
	}
	for i, element := range g.Elements {
		b, c := element.Box, element.Center
		if element.ID != i+1 || b[0] < 0 || b[1] < 0 || b[2] > float64(width) || b[3] > float64(height) ||
			b[0] >= b[2] || b[1] >= b[3] || c[0] < b[0] || c[0] > b[2] || c[1] < b[1] || c[1] > b[3] {
			return false
		}
	}
	return true
}

func validJPEGSize(data []byte, width, height int) bool {
	cfg, err := jpeg.DecodeConfig(bytes.NewReader(data))
	return err == nil && cfg.Width == width && cfg.Height == height && bytes.HasSuffix(data, []byte{0xff, 0xd9})
}

// ObservationJPEG uses normal source selection. Older services ignore the
// options and ADB returns a plain screenshot for Agent-side processing.
func (c *Fallback) ObservationJPEG(ctx context.Context, waitForReady, cropBlack bool, hint CropHint, options ObservationOptions) (*FrameMetadata, []byte, CaptureInfo, error) {
	return c.captureWithFallbackContext(ctx, waitForReady, func(source Source) (*FrameMetadata, []byte, error) {
		if service, ok := source.(*FrameService); ok {
			request, err := frameRequestJSON("jpeg", DefaultJPEGQuality, cropBlack, hint, options)
			if err != nil {
				return nil, nil, err
			}
			return service.readFrameContext(ctx, request, options)
		}
		if adb, ok := source.(*ADB); ok {
			return adb.capture(ctx, "jpeg", DefaultJPEGQuality)
		}
		return source.LatestFrameWithFormat("jpeg", DefaultJPEGQuality, cropBlack, hint)
	})
}

// GroundingRect is a clipped, opaque fill. The Agent owns the label layout;
// an older Frame Service can fall back to the exact same display list locally.
type GroundingRect struct {
	Bounds image.Rectangle
	Color  color.RGBA
}

// RenderGrounding is a pure transformation, not a capture. Never route it
// through captureWithFallback: the marks belong to this specific input JPEG.
func (c *Fallback) RenderGrounding(ctx context.Context, plain []byte, width, height int, rects []GroundingRect) ([]byte, error) {
	service, ok := c.primary.(*FrameService)
	if !ok || len(rects) == 0 || len(rects) > 2048 || len(plain) > 4<<20 {
		return nil, fmt.Errorf("native grounding renderer unavailable")
	}
	header, err := json.Marshal(map[string]any{
		"type": "request", "method": "render_grounding",
		"width": width, "height": height, "rect_count": len(rects),
	})
	if err != nil {
		return nil, err
	}
	payload := make([]byte, 0, len(plain)+11*len(rects))
	for _, op := range rects {
		for _, v := range [...]int{op.Bounds.Min.X, op.Bounds.Min.Y, op.Bounds.Max.X, op.Bounds.Max.Y} {
			payload = binary.LittleEndian.AppendUint16(payload, uint16(v))
		}
		payload = append(payload, op.Color.R, op.Color.G, op.Color.B)
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	var dialer net.Dialer
	conn, err := dialer.DialContext(ctx, "unix", service.socketPath)
	if err != nil {
		return nil, err
	}
	defer conn.Close()
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stop()
	if err := WriteUDSMessage(conn, header, append(payload, plain...)); err != nil {
		return nil, err
	}
	reply, marked, err := ReadUDSMessage(conn)
	if err != nil {
		return nil, err
	}
	var result struct{ Method, Status string }
	if json.Unmarshal(reply, &result) != nil || result.Method != "render_grounding" || result.Status != "OK" {
		return nil, fmt.Errorf("render_grounding failed: %s", result.Status)
	}
	if !validJPEGSize(marked, width, height) {
		return nil, fmt.Errorf("invalid rendered JPEG")
	}
	return marked, nil
}
