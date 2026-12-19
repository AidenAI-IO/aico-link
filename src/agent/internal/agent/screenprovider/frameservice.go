package screenprovider

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"strconv"
	"syscall"
	"time"
)

const frameServiceReadyPollInterval = 100 * time.Millisecond
const frameServiceReadyProbeTimeout = 500 * time.Millisecond

// frameServiceCaptureTimeout bounds one latest_frame round trip: connect,
// request, the service's own capture wait, JPEG encode and payload transfer.
// It has to outlast the service-side bound (request_timeout_ms, 4s by default)
// by enough to cover encode and transfer, or a capture that the service
// completes normally still surfaces to the caller as
// "read prefix: ... i/o timeout". The first capture after a board boot was
// measured at 5.2s on a loaded RV1106, against captures that settle near 1s
// once the system is idle, so the previous 5s deadline failed exactly one
// request per boot.
const frameServiceCaptureTimeout = 15 * time.Second

// FrameService communicates with the frame_service via Unix domain socket.
type FrameService struct {
	socketPath string
}

func NewFrameService(socketPath string) *FrameService {
	if socketPath == "" {
		socketPath = DefaultFrameSocket
	}
	return &FrameService{socketPath: socketPath}
}

// MaintainCapture keeps the camera running without subscribing to video.
// Losing the socket releases the session on the server. Reconnect after a
// service restart; ordinary screenshots and ADB fallback work independently.
func (c *FrameService) MaintainCapture(ctx context.Context) {
	for ctx.Err() == nil {
		c.holdCapture(ctx)
		select {
		case <-ctx.Done():
			return
		case <-time.After(time.Second):
		}
	}
}

func (c *FrameService) holdCapture(ctx context.Context) {
	dialer := net.Dialer{Timeout: time.Second}
	conn, err := dialer.DialContext(ctx, "unix", c.socketPath)
	if err != nil {
		return
	}
	defer conn.Close()
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stop()
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
	if WriteUDSMessage(conn, []byte(`{"type":"request","method":"capture_session"}`), nil) != nil {
		return
	}
	header, _, err := ReadUDSMessage(conn)
	var reply struct{ Status string }
	if err != nil || json.Unmarshal(header, &reply) != nil || reply.Status != "OK" {
		return
	}
	_ = conn.SetDeadline(time.Time{})
	// No data follows the acknowledgement. EOF means the service went away.
	var buf [1]byte
	_, _ = conn.Read(buf[:])
}

func (m *FrameMetadata) UnmarshalJSON(data []byte) error {
	var raw struct {
		ActiveX      json.RawMessage `json:"active_x"`
		ActiveY      json.RawMessage `json:"active_y"`
		ActiveWidth  json.RawMessage `json:"active_width"`
		ActiveHeight json.RawMessage `json:"active_height"`
		CaptureTSNS  json.RawMessage `json:"capture_ts_ns"`
		Seq          json.RawMessage `json:"seq"`
		Width        json.RawMessage `json:"width"`
		Height       json.RawMessage `json:"height"`
		SourceWidth  json.RawMessage `json:"source_width"`
		SourceHeight json.RawMessage `json:"source_height"`
		CropX        json.RawMessage `json:"crop_x"`
		CropY        json.RawMessage `json:"crop_y"`
		CropWidth    json.RawMessage `json:"crop_width"`
		CropHeight   json.RawMessage `json:"crop_height"`
		PixelFormat  string          `json:"pixel_format"`
		Stride       json.RawMessage `json:"stride"`
		Bytes        json.RawMessage `json:"bytes"`
		Stale        json.RawMessage `json:"stale"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}

	seq, err := parseFlexibleUint64(raw.Seq)
	if err != nil {
		return fmt.Errorf("seq: %w", err)
	}
	width, err := parseFlexibleUint32(raw.Width)
	if err != nil {
		return fmt.Errorf("width: %w", err)
	}
	height, err := parseFlexibleUint32(raw.Height)
	if err != nil {
		return fmt.Errorf("height: %w", err)
	}
	sourceWidth, err := parseFlexibleUint32(raw.SourceWidth)
	if err != nil {
		return fmt.Errorf("source_width: %w", err)
	}
	sourceHeight, err := parseFlexibleUint32(raw.SourceHeight)
	if err != nil {
		return fmt.Errorf("source_height: %w", err)
	}
	cropX, err := parseFlexibleUint32(raw.CropX)
	if err != nil {
		return fmt.Errorf("crop_x: %w", err)
	}
	cropY, err := parseFlexibleUint32(raw.CropY)
	if err != nil {
		return fmt.Errorf("crop_y: %w", err)
	}
	cropWidth, err := parseFlexibleUint32(raw.CropWidth)
	if err != nil {
		return fmt.Errorf("crop_width: %w", err)
	}
	cropHeight, err := parseFlexibleUint32(raw.CropHeight)
	if err != nil {
		return fmt.Errorf("crop_height: %w", err)
	}
	stride, err := parseFlexibleUint32(raw.Stride)
	if err != nil {
		return fmt.Errorf("stride: %w", err)
	}
	sizeBytes, err := parseFlexibleUint64(raw.Bytes)
	if err != nil {
		return fmt.Errorf("bytes: %w", err)
	}
	stale, err := parseFlexibleBool(raw.Stale)
	if err != nil {
		return fmt.Errorf("stale: %w", err)
	}

	captureTS, err := parseFlexibleUint64(raw.CaptureTSNS)
	if err != nil {
		return fmt.Errorf("capture_ts_ns: %w", err)
	}
	m.CaptureTSNS = captureTS
	for _, field := range []struct {
		raw json.RawMessage
		out *uint32
	}{{raw.ActiveX, &m.ActiveX}, {raw.ActiveY, &m.ActiveY}, {raw.ActiveWidth, &m.ActiveWidth}, {raw.ActiveHeight, &m.ActiveHeight}} {
		value, err := parseFlexibleUint32(field.raw)
		if err != nil {
			return fmt.Errorf("active area: %w", err)
		}
		*field.out = value
	}
	m.Seq = seq
	m.Grounding = nil
	m.Progress = nil
	m.Width = width
	m.Height = height
	m.SourceWidth = sourceWidth
	m.SourceHeight = sourceHeight
	m.CropX = cropX
	m.CropY = cropY
	m.CropWidth = cropWidth
	m.CropHeight = cropHeight
	m.PixelFormat = raw.PixelFormat
	m.Stride = stride
	m.Bytes = sizeBytes
	m.Stale = stale
	return nil
}

type frameResponse struct {
	Status        string         `json:"status"`
	Frame         FrameMetadata  `json:"frame"`
	Grounding     *GroundedFrame `json:"grounding,omitempty"`
	ProgressBytes uint64         `json:"progress_v1_bytes,omitempty"`
}

type frameHealthResponse struct {
	Status                  string  `json:"status"`
	State                   string  `json:"state"`
	CaptureMode             string  `json:"capture_mode"`
	ActiveCaptureSessions   uint32  `json:"active_capture_sessions"`
	LatestSeq               uint64  `json:"latest_seq"`
	FrameAgeMs              uint64  `json:"frame_age_ms"`
	RingBufferSize          uint32  `json:"ring_buffer_size"`
	RingBufferUsed          uint32  `json:"ring_buffer_used"`
	ConsecutiveFailures     uint32  `json:"consecutive_failures"`
	LastError               string  `json:"last_error"`
	LastRecoveryTs          uint64  `json:"last_recovery_ts"`
	AvgFrameServeLatencyMs  float64 `json:"avg_frame_serve_latency_ms"`
	AvgCaptureCopyLatencyMs float64 `json:"avg_capture_copy_latency_ms"`
}

func (r *frameHealthResponse) UnmarshalJSON(data []byte) error {
	var raw struct {
		Status                  string          `json:"status"`
		State                   string          `json:"state"`
		CaptureMode             string          `json:"capture_mode"`
		ActiveCaptureSessions   uint32          `json:"active_capture_sessions"`
		LatestSeq               json.RawMessage `json:"latest_seq"`
		FrameAgeMs              json.RawMessage `json:"frame_age_ms"`
		RingBufferSize          uint32          `json:"ring_buffer_size"`
		RingBufferUsed          uint32          `json:"ring_buffer_used"`
		ConsecutiveFailures     uint32          `json:"consecutive_failures"`
		LastError               string          `json:"last_error"`
		LastRecoveryTs          json.RawMessage `json:"last_recovery_ts"`
		AvgFrameServeLatencyMs  float64         `json:"avg_frame_serve_latency_ms"`
		AvgCaptureCopyLatencyMs float64         `json:"avg_capture_copy_latency_ms"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	latestSeq, err := parseFlexibleUint64(raw.LatestSeq)
	if err != nil {
		return fmt.Errorf("latest_seq: %w", err)
	}
	frameAgeMs, err := parseFlexibleUint64(raw.FrameAgeMs)
	if err != nil {
		return fmt.Errorf("frame_age_ms: %w", err)
	}
	lastRecoveryTs, err := parseFlexibleUint64(raw.LastRecoveryTs)
	if err != nil {
		return fmt.Errorf("last_recovery_ts: %w", err)
	}
	*r = frameHealthResponse{
		Status:                  raw.Status,
		State:                   raw.State,
		CaptureMode:             raw.CaptureMode,
		ActiveCaptureSessions:   raw.ActiveCaptureSessions,
		LatestSeq:               latestSeq,
		FrameAgeMs:              frameAgeMs,
		RingBufferSize:          raw.RingBufferSize,
		RingBufferUsed:          raw.RingBufferUsed,
		ConsecutiveFailures:     raw.ConsecutiveFailures,
		LastError:               raw.LastError,
		LastRecoveryTs:          lastRecoveryTs,
		AvgFrameServeLatencyMs:  raw.AvgFrameServeLatencyMs,
		AvgCaptureCopyLatencyMs: raw.AvgCaptureCopyLatencyMs,
	}
	return nil
}

// LatestFrame fetches the most recent frame from the service.
func (c *FrameService) LatestFrame() (*FrameMetadata, []byte, error) {
	return c.LatestFrameWithFormat("raw", 0, false, CropHint{})
}

// LatestFrameWithFormat fetches the most recent frame with specified format.
// format: "raw" (YUV) or "jpeg"
// quality: JPEG quality (1-100), ignored for raw format
// cropBlack: whether to crop centered black bars on either axis
// hint: optional current screen dimensions or legacy horizontal crop width
func (c *FrameService) LatestFrameWithFormat(format string, quality int, cropBlack bool, hint CropHint) (*FrameMetadata, []byte, error) {
	if format == "" {
		format = "raw"
	}
	if quality <= 0 {
		quality = DefaultJPEGQuality
	}
	hint = normalizeCropHint(hint)

	request, err := latestFrameRequestJSON(format, quality, cropBlack, hint)
	if err != nil {
		return nil, nil, fmt.Errorf("marshal latest_frame request: %w", err)
	}
	return c.readFrame(request)
}

// LumaGrid requests sampled sums and counts over the current active area.
// Without a matching source size Frame Service samples the full frame.
type LumaGrid struct {
	Columns          int `json:"columns"`
	Rows             int `json:"rows"`
	Step             int `json:"step"`
	IgnoreTopPercent int `json:"ignore_top_percent"`
	SourceWidth      int `json:"source_width,omitempty"`
	SourceHeight     int `json:"source_height,omitempty"`
	X                int `json:"x,omitempty"`
	Y                int `json:"y,omitempty"`
	Width            int `json:"width,omitempty"`
	Height           int `json:"height,omitempty"`
}

func (c *FrameService) stabilityFrame(ctx context.Context, grid LumaGrid) (*FrameMetadata, []byte, error) {
	var timeoutMS int64
	if deadline, ok := ctx.Deadline(); ok {
		timeoutMS = max(1, time.Until(deadline).Milliseconds()+1)
	}
	request, err := json.Marshal(map[string]any{
		"type": "request", "method": "latest_frame", "format": "raw", "fresh": true, "luma_grid": grid,
		"timeout_ms": timeoutMS,
	})
	if err != nil {
		return nil, nil, err
	}
	return c.readFrameContext(ctx, string(request), ObservationOptions{})
}

func (c *FrameService) readFrame(request string) (*FrameMetadata, []byte, error) {
	return c.readFrameContext(context.Background(), request, ObservationOptions{})
}

func (c *FrameService) readFrameContext(ctx context.Context, request string, options ObservationOptions) (*FrameMetadata, []byte, error) {
	headerJSON, payload, err := c.doRequestContext(ctx, request, nil, frameServiceCaptureTimeout)
	if err != nil {
		return nil, nil, err
	}

	var resp frameResponse
	if err := json.Unmarshal(headerJSON, &resp); err != nil {
		return nil, nil, fmt.Errorf("parse response: %w", err)
	}
	if resp.Status != "OK" {
		return nil, nil, fmt.Errorf("frame service: %s", resp.Status)
	}
	if n := resp.ProgressBytes; n != 0 {
		if options.Progress == nil || resp.Frame.PixelFormat != "jpeg" || n > uint64(len(payload)) || n > 96<<10 {
			return nil, nil, fmt.Errorf("invalid progress suffix")
		}
		end := len(payload) - int(n)
		resp.Frame.Progress = payload[end:]
		payload = payload[:end:end]
	}
	if g := resp.Grounding; g != nil {
		n := resp.Frame.Bytes
		if !options.Grounding || resp.Frame.PixelFormat != "jpeg" || n == 0 || n > uint64(len(payload)) ||
			!validJPEGSize(payload[:n], int(resp.Frame.Width), int(resp.Frame.Height)) ||
			!g.valid(payload[n:], resp.Frame.Width, resp.Frame.Height) {
			return nil, nil, fmt.Errorf("invalid grounded frame response")
		}
		g.JPEG = payload[n:]
		resp.Frame.Grounding = g
		payload = payload[:n:n]
	}
	if uint64(len(payload)) != resp.Frame.Bytes {
		return nil, nil, fmt.Errorf("payload size mismatch: got %d, expected %d", len(payload), resp.Frame.Bytes)
	}
	// Return stale frame but let caller check meta.Stale flag
	return &resp.Frame, payload, nil
}

// Health queries the frame service health snapshot.
func (c *FrameService) Health() (*HealthResult, error) {
	return c.healthWithTimeout(5 * time.Second)
}

func (c *FrameService) healthWithTimeout(timeout time.Duration) (*HealthResult, error) {
	return c.healthContext(context.Background(), timeout)
}

func (c *FrameService) healthContext(ctx context.Context, timeout time.Duration) (*HealthResult, error) {
	headerJSON, _, err := c.doRequestContext(ctx, `{"type":"request","method":"health"}`, nil, timeout)
	if err != nil {
		return nil, err
	}

	var resp frameHealthResponse
	if err := json.Unmarshal(headerJSON, &resp); err != nil {
		return nil, fmt.Errorf("parse response: %w", err)
	}
	if resp.Status != "OK" {
		return nil, fmt.Errorf("frame service health failed: %s", resp.Status)
	}

	return &HealthResult{
		State:                   resp.State,
		CaptureMode:             resp.CaptureMode,
		ActiveCaptureSessions:   resp.ActiveCaptureSessions,
		LatestSeq:               resp.LatestSeq,
		FrameAgeMs:              resp.FrameAgeMs,
		RingBufferSize:          resp.RingBufferSize,
		RingBufferUsed:          resp.RingBufferUsed,
		ConsecutiveFailures:     resp.ConsecutiveFailures,
		LastError:               resp.LastError,
		LastRecoveryTs:          resp.LastRecoveryTs,
		AvgFrameServeLatencyMs:  resp.AvgFrameServeLatencyMs,
		AvgCaptureCopyLatencyMs: resp.AvgCaptureCopyLatencyMs,
	}, nil
}

// WaitUntilReady covers the short service-restart window where the Unix
// socket may not exist yet. Buffered capture also waits for a fresh frame;
// on-demand capture cannot do that because the screenshot request creates it.
func (c *FrameService) WaitUntilReady(timeout time.Duration) (*HealthResult, error) {
	return c.waitUntilReady(context.Background(), timeout)
}

func (c *FrameService) waitUntilReady(ctx context.Context, timeout time.Duration) (*HealthResult, error) {
	if timeout <= 0 {
		return c.healthContext(ctx, 5*time.Second)
	}

	deadline := time.Now().Add(timeout)
	var lastHealth *HealthResult
	var lastErr error
	for {
		remaining := time.Until(deadline)
		if remaining <= 0 {
			return nil, frameServiceReadyTimeoutError(timeout, lastHealth, lastErr)
		}

		probeTimeout := remaining
		if probeTimeout > frameServiceReadyProbeTimeout {
			probeTimeout = frameServiceReadyProbeTimeout
		}
		health, err := c.healthContext(ctx, probeTimeout)
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if err == nil {
			lastHealth = health
			lastErr = nil
			if frameServiceHealthReady(health) {
				return health, nil
			}
		} else {
			lastErr = err
			if !isTransientFrameServiceStartupError(err) {
				return nil, err
			}
		}

		remaining = time.Until(deadline)
		if remaining <= 0 {
			return nil, frameServiceReadyTimeoutError(timeout, lastHealth, lastErr)
		}
		wait := frameServiceReadyPollInterval
		if wait > remaining {
			wait = remaining
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(wait):
		}
	}
}

func frameServiceHealthReady(health *HealthResult) bool {
	if health == nil || health.State == "" {
		return false
	}
	if health.CaptureMode == "on_demand" {
		return true
	}
	return health.State == "RUNNING" &&
		health.LatestSeq > 0 &&
		health.FrameAgeMs <= frameServiceFreshFrameMaxAgeMs
}

func isTransientFrameServiceStartupError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, os.ErrNotExist) ||
		errors.Is(err, io.EOF) ||
		errors.Is(err, io.ErrUnexpectedEOF) ||
		errors.Is(err, syscall.ECONNREFUSED) ||
		errors.Is(err, syscall.ECONNRESET) ||
		errors.Is(err, syscall.ENOTCONN) ||
		errors.Is(err, syscall.EPIPE) {
		return true
	}
	var netErr net.Error
	return errors.As(err, &netErr) && netErr.Timeout()
}

func frameServiceReadyTimeoutError(timeout time.Duration, health *HealthResult, lastErr error) error {
	// Report the last state the service actually reported whenever there is
	// one. The probe budget shrinks to whatever is left before the deadline,
	// so the final probe is the most likely to fail, and letting its error
	// replace the state would discard the one thing that explains why the
	// wait timed out.
	if health != nil {
		if lastErr != nil {
			return fmt.Errorf(
				"wait for frame service ready timed out after %s (state=%s capture_mode=%s latest_seq=%d frame_age_ms=%d); last probe failed: %w",
				timeout, health.State, health.CaptureMode, health.LatestSeq, health.FrameAgeMs, lastErr,
			)
		}
		return fmt.Errorf(
			"wait for frame service ready timed out after %s (state=%s capture_mode=%s latest_seq=%d frame_age_ms=%d)",
			timeout, health.State, health.CaptureMode, health.LatestSeq, health.FrameAgeMs,
		)
	}
	if lastErr != nil {
		return fmt.Errorf("wait for frame service ready timed out after %s: %w", timeout, lastErr)
	}
	return fmt.Errorf("wait for frame service ready timed out after %s", timeout)
}

func (c *FrameService) doRequestContext(ctx context.Context, requestJSON string, requestPayload []byte, timeout time.Duration) ([]byte, []byte, error) {
	dialer := net.Dialer{Timeout: timeout}
	conn, err := dialer.DialContext(ctx, "unix", c.socketPath)
	if err != nil {
		return nil, nil, fmt.Errorf("connect %s: %w", c.socketPath, err)
	}
	defer conn.Close()
	conn.SetDeadline(time.Now().Add(timeout))
	if ctx.Done() != nil {
		stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
		defer stop()
	}

	if err := WriteUDSMessage(conn, []byte(requestJSON), requestPayload); err != nil {
		return nil, nil, err
	}

	return ReadUDSMessage(conn)
}

func latestFrameRequestJSON(format string, quality int, cropBlack bool, hint CropHint) (string, error) {
	return frameRequestJSON(format, quality, cropBlack, hint, ObservationOptions{})
}

func frameRequestJSON(format string, quality int, cropBlack bool, hint CropHint, options ObservationOptions) (string, error) {
	hint = normalizeCropHint(hint)
	payload := map[string]any{
		"type":       "request",
		"method":     "latest_frame",
		"fresh":      true,
		"since_seq":  "0",
		"timeout_ms": 0,
		"format":     format,
		"quality":    quality,
		"crop_black": cropBlack,
	}
	if options.Grounding {
		payload["grounding"] = true
	}
	if options.Progress != nil {
		payload["progress_v1"] = options.Progress
	}
	if hint.MinimalWidth > 0 {
		payload["minimal_width"] = hint.MinimalWidth
	}
	if hint.ScreenWidth > 0 && hint.ScreenHeight > 0 {
		payload["screen_width"] = hint.ScreenWidth
		payload["screen_height"] = hint.ScreenHeight
	}
	encoded, err := json.Marshal(payload)
	if err != nil {
		return "", err
	}
	return string(encoded), nil
}

func normalizeCropHint(hint CropHint) CropHint {
	if hint.MinimalWidth < 0 {
		hint.MinimalWidth = 0
	}
	if hint.ScreenWidth <= 0 || hint.ScreenHeight <= 0 {
		hint.ScreenWidth = 0
		hint.ScreenHeight = 0
	}
	return hint
}

var errInvalidUDSLength = errors.New("invalid UDS envelope length")

// Wire protocol: [header_len LE32][payload_len LE64][header bytes][payload bytes]
func WriteUDSMessage(w io.Writer, header, payload []byte) error {
	prefix := make([]byte, 12)
	binary.LittleEndian.PutUint32(prefix[0:4], uint32(len(header)))
	binary.LittleEndian.PutUint64(prefix[4:12], uint64(len(payload)))

	if _, err := w.Write(prefix); err != nil {
		return fmt.Errorf("write prefix: %w", err)
	}
	if len(header) > 0 {
		if _, err := w.Write(header); err != nil {
			return fmt.Errorf("write header: %w", err)
		}
	}
	if len(payload) > 0 {
		if _, err := w.Write(payload); err != nil {
			return fmt.Errorf("write payload: %w", err)
		}
	}
	return nil
}

func ReadUDSMessage(r io.Reader) (header []byte, payload []byte, err error) {
	prefix := make([]byte, 12)
	if _, err := io.ReadFull(r, prefix); err != nil {
		return nil, nil, fmt.Errorf("read prefix: %w", err)
	}

	headerLen := binary.LittleEndian.Uint32(prefix[0:4])
	payloadLen := binary.LittleEndian.Uint64(prefix[4:12])

	const maxHeader = 1024 * 1024
	const maxPayload = 64 * 1024 * 1024
	if headerLen > maxHeader || payloadLen > maxPayload {
		return nil, nil, fmt.Errorf("%w: header=%d payload=%d", errInvalidUDSLength, headerLen, payloadLen)
	}

	header = make([]byte, headerLen)
	if headerLen > 0 {
		if _, err := io.ReadFull(r, header); err != nil {
			return nil, nil, fmt.Errorf("read header: %w", err)
		}
	}

	payload = make([]byte, payloadLen)
	if payloadLen > 0 {
		if _, err := io.ReadFull(r, payload); err != nil {
			return nil, nil, fmt.Errorf("read payload: %w", err)
		}
	}

	return header, payload, nil
}

func parseFlexibleUint64(data json.RawMessage) (uint64, error) {
	if len(data) == 0 || string(data) == "null" {
		return 0, nil
	}

	var asUint uint64
	if err := json.Unmarshal(data, &asUint); err == nil {
		return asUint, nil
	}

	var asString string
	if err := json.Unmarshal(data, &asString); err == nil {
		value, parseErr := strconv.ParseUint(asString, 10, 64)
		if parseErr != nil {
			return 0, parseErr
		}
		return value, nil
	}

	return 0, fmt.Errorf("unsupported value %s", string(data))
}

func parseFlexibleUint32(data json.RawMessage) (uint32, error) {
	value, err := parseFlexibleUint64(data)
	if err != nil {
		return 0, err
	}
	if value > uint64(^uint32(0)) {
		return 0, fmt.Errorf("value %d overflows uint32", value)
	}
	return uint32(value), nil
}

func parseFlexibleBool(data json.RawMessage) (bool, error) {
	if len(data) == 0 || string(data) == "null" {
		return false, nil
	}

	var asBool bool
	if err := json.Unmarshal(data, &asBool); err == nil {
		return asBool, nil
	}

	var asString string
	if err := json.Unmarshal(data, &asString); err == nil {
		value, parseErr := strconv.ParseBool(asString)
		if parseErr != nil {
			return false, parseErr
		}
		return value, nil
	}

	return false, fmt.Errorf("unsupported value %s", string(data))
}
