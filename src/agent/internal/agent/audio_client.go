package agent

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"strings"
	"time"
)

const (
	audioStartPlaybackRetryDelay    = 200 * time.Millisecond
	audioStartPlaybackRetryAttempts = 12
	audioStartPlaybackBusyTimeout   = 5 * time.Second
)

// AudioFormat specifies audio stream parameters
type AudioFormat struct {
	SampleRate uint32 `json:"sample_rate"`
	Channels   uint32 `json:"channels"`
	BitWidth   uint32 `json:"bit_width"`
}

// RecordStartResult contains the session ID for a recording session
type RecordStartResult struct {
	SessionID uint64 `json:"session_id"`
	// Preroll is audio already captured while the browser was connecting.
	Preroll time.Duration `json:"-"`
}

// AudioChunkResult contains PCM data from a recording session
type AudioChunkResult struct {
	PCM         []byte `json:"pcm"`
	EndOfStream bool   `json:"end_of_stream"`
}

// PlaybackStartResult contains the session ID for a playback session
type PlaybackStartResult struct {
	SessionID uint64 `json:"session_id"`
}

type audioStatusError struct {
	op     string
	status string
}

func (e *audioStatusError) Error() string {
	return fmt.Sprintf("%s failed: %s", e.op, e.status)
}

func isRetryableAudioStartPlaybackError(err error) bool {
	if err == nil {
		return false
	}
	var statusErr *audioStatusError
	return errors.As(err, &statusErr) && statusErr.op == "start_playback" && statusErr.status == "SERVICE_RECOVERING"
}

func (c *AudioServiceClient) startPlaybackOnce(format AudioFormat) (*PlaybackStartResult, error) {
	req := audioRequest{
		Op:         "start_playback",
		SampleRate: format.SampleRate,
		Channels:   format.Channels,
		BitWidth:   format.BitWidth,
	}

	resp, _, err := c.sendRequest(req, 5*time.Second)
	if err != nil {
		return nil, err
	}

	if resp.Status != "OK" {
		return nil, &audioStatusError{op: "start_playback", status: resp.Status}
	}

	return &PlaybackStartResult{SessionID: uint64(resp.SessionID)}, nil
}

// AudioHealthResult contains audio service health status
type AudioHealthResult struct {
	RecordingActive  bool   `json:"recording_active"`
	PlaybackActive   bool   `json:"playback_active"`
	RecordSessions   uint32 `json:"record_sessions"`
	PlaybackSessions uint32 `json:"playback_sessions"`
}

// AudioServiceClient is a client for the audio_service Unix socket
type AudioServiceClient struct {
	socketPath     string
	micSensitivity string
}

// NewAudioServiceClient creates a new audio service client
func NewAudioServiceClient(socketPath string) *AudioServiceClient {
	return &AudioServiceClient{socketPath: socketPath, micSensitivity: micSensitivityLow}
}

// AudioRecordChunkReader reuses one Unix socket for a recording session's
// sequential long-poll chunk reads.
type AudioRecordChunkReader struct {
	conn      net.Conn
	sessionID uint64

	requestTimeoutMs uint32
	requestFrame     []byte

	// Reuse small header storage and remember the last successful header.
	// Larger headers still use the normal decoder but are not retained.
	responseScratch  [128]byte
	cachedOKHeader   []byte
	cachedOKResponse audioResponse
}

func (c *AudioServiceClient) OpenRecordChunkReader(sessionID uint64) (*AudioRecordChunkReader, error) {
	conn, err := net.DialTimeout("unix", c.socketPath, 5*time.Second)
	if err != nil {
		return nil, fmt.Errorf("dial: %w", err)
	}
	return &AudioRecordChunkReader{conn: conn, sessionID: sessionID}, nil
}

func (r *AudioRecordChunkReader) Read(timeoutMs uint32) (*AudioChunkResult, error) {
	return r.readUntil(timeoutMs, time.Time{})
}

func (r *AudioRecordChunkReader) readUntil(timeoutMs uint32, deadline time.Time) (*AudioChunkResult, error) {
	if r == nil || r.conn == nil {
		return nil, fmt.Errorf("record chunk reader is closed")
	}
	timeout := time.Duration(timeoutMs)*time.Millisecond + 5*time.Second
	if !deadline.IsZero() {
		remaining := time.Until(deadline)
		if remaining <= 0 {
			return nil, fmt.Errorf("record chunk read deadline exceeded")
		}
		if timeout > remaining {
			timeout = remaining
		}
	}
	_ = r.conn.SetDeadline(time.Now().Add(timeout))
	if err := r.writeReadRequest(timeoutMs); err != nil {
		return nil, err
	}
	return recordChunkResult(r.readResponse())
}

func (r *AudioRecordChunkReader) writeReadRequest(timeoutMs uint32) error {
	// The session ID is fixed for the life of the reader, so only a timeout
	// change invalidates the frame.
	if r.requestFrame == nil || r.requestTimeoutMs != timeoutMs {
		req := audioRequest{Op: "read_record_chunk", SessionID: r.sessionID, TimeoutMs: timeoutMs}
		header, err := json.Marshal(req)
		if err != nil {
			return fmt.Errorf("marshal request: %w", err)
		}
		frame := make([]byte, udsPrefixSize+len(header))
		putUdsPrefix(frame, len(header), 0)
		copy(frame[udsPrefixSize:], header)
		r.requestFrame = frame
		r.requestTimeoutMs = timeoutMs
	}

	n, err := r.conn.Write(r.requestFrame)
	if err == nil && n < len(r.requestFrame) {
		err = io.ErrShortWrite
	}
	if err != nil {
		if n < udsPrefixSize {
			return fmt.Errorf("write request: write prefix: %w", err)
		}
		return fmt.Errorf("write request: write header: %w", err)
	}
	return nil
}

func (r *AudioRecordChunkReader) readResponse() (*audioResponse, []byte, error) {
	header, payload, err := readUdsFrame(r.conn, r.responseScratch[:])
	if err != nil {
		return nil, nil, fmt.Errorf("read response: %w", err)
	}
	if r.cachedOKHeader != nil && bytes.Equal(header, r.cachedOKHeader) {
		return &r.cachedOKResponse, payload, nil
	}

	var resp audioResponse
	if err := json.Unmarshal(header, &resp); err != nil {
		return nil, nil, fmt.Errorf("unmarshal response: %w", err)
	}
	if resp.Status == "OK" && len(header) <= len(r.responseScratch) {
		r.cachedOKHeader = append(r.cachedOKHeader[:0], header...)
		r.cachedOKResponse = resp
	}
	return &resp, payload, nil
}

func (r *AudioRecordChunkReader) Close() error {
	if r == nil || r.conn == nil {
		return nil
	}
	err := r.conn.Close()
	r.conn = nil
	return err
}

// RecordChunkStream reads a recording session for a long-running consumer that
// must not fail on a dropped connection, such as a realtime voice session.
//
// It reads through one persistent connection while that works. audio_service
// closes client connections that stay idle for a few seconds, so after the
// first persistent read error the stream closes that connection and retries the
// read through the per-request path, which dials for each read and cannot hold
// a dropped connection. It stays on that path for the rest of the session. This
// is the same fallback AudioDialog applies to its persistent reader. The
// recording session lives in audio_service by session ID, so either path reads
// the same session.
type RecordChunkStream struct {
	client    *AudioServiceClient
	reader    *AudioRecordChunkReader
	sessionID uint64
}

// OpenRecordChunkStream opens a stream for sessionID. When the persistent
// connection cannot be opened, the stream starts on the per-request path.
func (c *AudioServiceClient) OpenRecordChunkStream(sessionID uint64) *RecordChunkStream {
	stream := &RecordChunkStream{client: c, sessionID: sessionID}
	if reader, err := c.OpenRecordChunkReader(sessionID); err == nil {
		stream.reader = reader
	}
	return stream
}

// Read returns the next chunk. A persistent-connection error moves the stream to
// per-request reads and retries this read there; an error on that path means the
// service itself is unavailable and is returned.
func (s *RecordChunkStream) Read(timeoutMs uint32) (*AudioChunkResult, error) {
	if s.reader != nil {
		chunk, err := s.reader.Read(timeoutMs)
		if err == nil {
			return chunk, nil
		}
		_ = s.reader.Close()
		s.reader = nil
	}
	return s.client.ReadRecordChunk(s.sessionID, timeoutMs)
}

// Close releases the persistent connection, if one is still open.
func (s *RecordChunkStream) Close() error {
	if s.reader == nil {
		return nil
	}
	err := s.reader.Close()
	s.reader = nil
	return err
}

func isTransientAudioServiceError(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	for _, fragment := range []string{
		"connection refused",
		"connection reset by peer",
		"broken pipe",
		"no such file or directory",
		"temporary failure",
		"temporarily unavailable",
		"i/o timeout",
		"eof",
		"use of closed network connection",
	} {
		if strings.Contains(msg, fragment) {
			return true
		}
	}
	return false
}

// audioRequest is the wire format for requests
type audioRequest struct {
	Mode           string `json:"mode,omitempty"`
	MicSensitivity string `json:"mic_sensitivity,omitempty"`
	Op             string `json:"op"`
	SampleRate     uint32 `json:"sample_rate,omitempty"`
	Channels       uint32 `json:"channels,omitempty"`
	BitWidth       uint32 `json:"bit_width,omitempty"`
	Volume         uint32 `json:"volume,omitempty"`
	SessionID      uint64 `json:"session_id,omitempty"`
	TimeoutMs      uint32 `json:"timeout_ms,omitempty"`
	IsFinal        bool   `json:"is_final,omitempty"`
	payload        []byte // sent as binary payload, not in JSON
}

// audioResponse is the wire format for responses
type audioResponse struct {
	Status           string       `json:"status"`
	SessionID        stringUint64 `json:"session_id,omitempty"`
	EndOfStream      bool         `json:"end_of_stream,omitempty"`
	RecordingActive  bool         `json:"recording_active,omitempty"`
	PlaybackActive   bool         `json:"playback_active,omitempty"`
	RecordSessions   uint32       `json:"record_sessions,omitempty"`
	PlaybackSessions uint32       `json:"playback_sessions,omitempty"`
	Volume           uint32       `json:"volume,omitempty"`
}

// stringUint64 handles JSON values that may be either a string or number
type stringUint64 uint64

func (s *stringUint64) UnmarshalJSON(data []byte) error {
	// Try as number first
	var n uint64
	if err := json.Unmarshal(data, &n); err == nil {
		*s = stringUint64(n)
		return nil
	}
	// Try as string
	var str string
	if err := json.Unmarshal(data, &str); err != nil {
		return err
	}
	var parsed uint64
	_, err := fmt.Sscanf(str, "%d", &parsed)
	if err != nil {
		return fmt.Errorf("parse session_id %q: %w", str, err)
	}
	*s = stringUint64(parsed)
	return nil
}

// udsMessage represents the wire format: [4B header_len LE][8B payload_len LE][header JSON][payload]
type udsMessage struct {
	HeaderJSON string
	Payload    []byte
}

const udsPrefixSize = 12

func putUdsPrefix(prefix []byte, headerLen, payloadLen int) {
	binary.LittleEndian.PutUint32(prefix[0:4], uint32(headerLen))
	binary.LittleEndian.PutUint64(prefix[4:12], uint64(payloadLen))
}

// writeUdsMessage writes a message in the wire protocol format
func writeUdsMessage(conn io.Writer, msg udsMessage) error {
	var prefix [udsPrefixSize]byte
	putUdsPrefix(prefix[:], len(msg.HeaderJSON), len(msg.Payload))

	if _, err := conn.Write(prefix[:]); err != nil {
		return fmt.Errorf("write prefix: %w", err)
	}
	if len(msg.HeaderJSON) > 0 {
		if _, err := io.WriteString(conn, msg.HeaderJSON); err != nil {
			return fmt.Errorf("write header: %w", err)
		}
	}
	if len(msg.Payload) > 0 {
		if _, err := conn.Write(msg.Payload); err != nil {
			return fmt.Errorf("write payload: %w", err)
		}
	}
	return nil
}

// readUdsMessage reads a message in the wire protocol format
func readUdsMessage(conn io.Reader) (*udsMessage, error) {
	var scratch [udsPrefixSize]byte
	header, payload, err := readUdsFrame(conn, scratch[:])
	if err != nil {
		return nil, err
	}
	return &udsMessage{HeaderJSON: string(header), Payload: payload}, nil
}

// readUdsFrame uses scratch for the prefix and, when it fits, the header.
// Scratch must have room for the prefix. Only the header may alias scratch;
// PCM and other payloads are allocated per frame and owned by the caller.
func readUdsFrame(conn io.Reader, scratch []byte) (header, payload []byte, err error) {
	prefix := scratch[:udsPrefixSize]
	if _, err := io.ReadFull(conn, prefix); err != nil {
		return nil, nil, fmt.Errorf("read prefix: %w", err)
	}
	headerLen := binary.LittleEndian.Uint32(prefix[0:4])
	payloadLen := binary.LittleEndian.Uint64(prefix[4:12])

	if headerLen > 0 {
		if uint64(headerLen) <= uint64(len(scratch)) {
			header = scratch[:headerLen]
		} else {
			header = make([]byte, headerLen)
		}
		if _, err := io.ReadFull(conn, header); err != nil {
			return nil, nil, fmt.Errorf("read header: %w", err)
		}
	}

	if payloadLen > 0 {
		payload = make([]byte, payloadLen)
		if _, err := io.ReadFull(conn, payload); err != nil {
			return nil, nil, fmt.Errorf("read payload: %w", err)
		}
	}
	return header, payload, nil
}

// sendRequest sends a request and receives a response using the UDS wire protocol
func (c *AudioServiceClient) sendRequest(req audioRequest, timeout time.Duration) (*audioResponse, []byte, error) {
	conn, err := net.DialTimeout("unix", c.socketPath, 5*time.Second)
	if err != nil {
		return nil, nil, fmt.Errorf("dial: %w", err)
	}
	defer conn.Close()

	if timeout > 0 {
		conn.SetDeadline(time.Now().Add(timeout))
	}
	return exchangeAudioRequest(conn, req)
}

// exchangeAudioRequest uses the caller's connection and deadline for one request.
func exchangeAudioRequest(conn net.Conn, req audioRequest) (*audioResponse, []byte, error) {
	// Marshal request header JSON
	headerJSON, err := json.Marshal(req)
	if err != nil {
		return nil, nil, fmt.Errorf("marshal request: %w", err)
	}

	// Send request (header JSON + optional binary payload)
	if err := writeUdsMessage(conn, udsMessage{HeaderJSON: string(headerJSON), Payload: req.payload}); err != nil {
		return nil, nil, fmt.Errorf("write request: %w", err)
	}

	// Read response
	respMsg, err := readUdsMessage(conn)
	if err != nil {
		return nil, nil, fmt.Errorf("read response: %w", err)
	}

	var resp audioResponse
	if err := json.Unmarshal([]byte(respMsg.HeaderJSON), &resp); err != nil {
		return nil, nil, fmt.Errorf("unmarshal response: %w", err)
	}

	return &resp, respMsg.Payload, nil
}

// StartRecording starts a new recording session
func (c *AudioServiceClient) StartRecording(format AudioFormat) (*RecordStartResult, error) {
	req := audioRequest{
		Op:             "start_recording",
		MicSensitivity: c.micSensitivity,
		SampleRate:     format.SampleRate,
		Channels:       format.Channels,
		BitWidth:       format.BitWidth,
	}

	resp, _, err := c.sendRequest(req, 5*time.Second)
	if err != nil {
		return nil, err
	}

	if resp.Status != "OK" {
		return nil, fmt.Errorf("start_recording failed: %s", resp.Status)
	}

	return &RecordStartResult{SessionID: uint64(resp.SessionID)}, nil
}

// ReadRecordChunk reads a PCM chunk from a recording session (long-poll)
func (c *AudioServiceClient) ReadRecordChunk(sessionID uint64, timeoutMs uint32) (*AudioChunkResult, error) {
	return c.readRecordChunkUntil(sessionID, timeoutMs, time.Time{})
}

func (c *AudioServiceClient) readRecordChunkUntil(sessionID uint64, timeoutMs uint32, deadline time.Time) (*AudioChunkResult, error) {
	req := audioRequest{Op: "read_record_chunk", SessionID: sessionID, TimeoutMs: timeoutMs}
	timeout := time.Duration(timeoutMs+5000) * time.Millisecond
	if !deadline.IsZero() {
		remaining := time.Until(deadline)
		if remaining <= 0 {
			return nil, fmt.Errorf("record chunk read deadline exceeded")
		}
		if timeout > remaining {
			timeout = remaining
		}
	}
	return recordChunkResult(c.sendRequest(req, timeout))
}

func recordChunkResult(resp *audioResponse, payload []byte, err error) (*AudioChunkResult, error) {
	if err != nil {
		return nil, err
	}
	if resp.Status == "TIMEOUT" {
		return &AudioChunkResult{}, nil
	}
	if resp.Status != "OK" {
		return nil, fmt.Errorf("read_record_chunk failed: %s", resp.Status)
	}
	return &AudioChunkResult{PCM: payload, EndOfStream: resp.EndOfStream}, nil
}

// sendCommand sends a request that only needs the service status.
func (c *AudioServiceClient) sendCommand(req audioRequest) error {
	resp, _, err := c.sendRequest(req, 5*time.Second)
	if err != nil {
		return err
	}
	if resp.Status != "OK" {
		return fmt.Errorf("%s failed: %s", req.Op, resp.Status)
	}
	return nil
}

// StopRecording stops a recording session
func (c *AudioServiceClient) StopRecording(sessionID uint64) error {
	return c.sendCommand(audioRequest{Op: "stop_recording", SessionID: sessionID})
}

// StartPlayback starts a new playback session
func (c *AudioServiceClient) StartPlayback(format AudioFormat) (*PlaybackStartResult, error) {
	var lastErr error
	for attempt := 0; attempt < audioStartPlaybackRetryAttempts; attempt++ {
		playback, err := c.startPlaybackOnce(format)
		if err == nil {
			return playback, nil
		}
		lastErr = err
		if !isRetryableAudioStartPlaybackError(lastErr) || attempt == audioStartPlaybackRetryAttempts-1 {
			break
		}
		if err := waitForPlaybackDrain(context.Background(), c, audioStartPlaybackBusyTimeout); err != nil {
			time.Sleep(audioStartPlaybackRetryDelay)
		}
	}

	return nil, lastErr
}

// WritePlayChunk writes a PCM chunk to a playback session
func (c *AudioServiceClient) WritePlayChunk(sessionID uint64, data []byte, isFinal bool) error {
	return c.sendCommand(audioRequest{
		Op:        "write_play_chunk",
		SessionID: sessionID,
		IsFinal:   isFinal,
		payload:   data,
	})
}

// StopPlayback stops a playback session
func (c *AudioServiceClient) StopPlayback(sessionID uint64) error {
	return c.sendCommand(audioRequest{Op: "stop_playback", SessionID: sessionID})
}

// SetPlaybackVolume sets the default playback volume and applies it to active sessions.
func (c *AudioServiceClient) SetPlaybackVolume(volume int) error {
	if volume < 0 || volume > 100 {
		return fmt.Errorf("volume must be in range 0..100, got %d", volume)
	}

	return c.sendCommand(audioRequest{Op: "set_playback_volume", Volume: uint32(volume)})
}

// GetPlaybackVolume returns the current playback volume in the range 0..100.
func (c *AudioServiceClient) GetPlaybackVolume() (int, error) {
	req := audioRequest{
		Op: "get_playback_volume",
	}

	resp, _, err := c.sendRequest(req, 5*time.Second)
	if err != nil {
		return 0, err
	}

	if resp.Status != "OK" {
		return 0, fmt.Errorf("get_playback_volume failed: %s", resp.Status)
	}

	return int(resp.Volume), nil
}

// Health checks the audio service health
func (c *AudioServiceClient) Health() (*AudioHealthResult, error) {
	req := audioRequest{
		Op: "health",
	}

	resp, _, err := c.sendRequest(req, 5*time.Second)
	if err != nil {
		return nil, err
	}

	if resp.Status != "OK" {
		return nil, fmt.Errorf("health check failed: %s", resp.Status)
	}

	return &AudioHealthResult{
		RecordingActive:  resp.RecordingActive,
		PlaybackActive:   resp.PlaybackActive,
		RecordSessions:   resp.RecordSessions,
		PlaybackSessions: resp.PlaybackSessions,
	}, nil
}
