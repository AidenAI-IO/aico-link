package agent

import (
	"bytes"
	"encoding/json"
	"net"
	"strings"
	"testing"
	"time"
)

func TestAudioRequestUsesTopLevelFormatFields(t *testing.T) {
	req := audioRequest{
		Op:         "start_playback",
		SampleRate: 32000,
		Channels:   1,
		BitWidth:   16,
	}

	data, err := json.Marshal(req)
	if err != nil {
		t.Fatalf("marshal request: %v", err)
	}

	var decoded map[string]any
	if err := json.Unmarshal(data, &decoded); err != nil {
		t.Fatalf("unmarshal request: %v", err)
	}

	if decoded["sample_rate"] != float64(32000) {
		t.Fatalf("sample_rate = %v, want 32000", decoded["sample_rate"])
	}
	if decoded["channels"] != float64(1) {
		t.Fatalf("channels = %v, want 1", decoded["channels"])
	}
	if decoded["bit_width"] != float64(16) {
		t.Fatalf("bit_width = %v, want 16", decoded["bit_width"])
	}
	if _, ok := decoded["format"]; ok {
		t.Fatalf("unexpected nested format field in request: %s", string(data))
	}
}

func TestAudioRequestVolumeField(t *testing.T) {
	req := audioRequest{
		Op:     "set_playback_volume",
		Volume: 65,
	}

	data, err := json.Marshal(req)
	if err != nil {
		t.Fatalf("marshal request: %v", err)
	}

	var decoded map[string]any
	if err := json.Unmarshal(data, &decoded); err != nil {
		t.Fatalf("unmarshal request: %v", err)
	}

	if decoded["volume"] != float64(65) {
		t.Fatalf("volume = %v, want 65", decoded["volume"])
	}
}

type recordChunkTestConn struct {
	net.Conn
	requests, responses bytes.Buffer
	writes              int
}

func (c *recordChunkTestConn) Read(dst []byte) (int, error) { return c.responses.Read(dst) }
func (c *recordChunkTestConn) SetDeadline(time.Time) error  { return nil }
func (c *recordChunkTestConn) Write(src []byte) (int, error) {
	c.writes++
	return c.requests.Write(src)
}

func TestAudioRecordChunkReaderFramesAndResponses(t *testing.T) {
	const (
		sessionID = uint64(1<<63 + 1)
		okHeader  = `{"status":"OK","end_of_stream":false}`
		eosHeader = `{"status":"OK","end_of_stream":true }` // Same length as okHeader.
	)
	tests := []struct {
		name      string
		timeoutMs uint32
		header    string
		payload   string
		wantPCM   string
		wantEOS   bool
		wantErr   string
	}{
		{name: "first", header: okHeader, payload: "first", wantPCM: "first"},
		{name: "repeat", header: okHeader, payload: "second chunk", wantPCM: "second chunk"},
		{name: "timeout change", timeoutMs: 200, header: okHeader},
		{name: "timeout status", timeoutMs: 200, header: `{"status":"TIMEOUT"}`, payload: "discard"},
		{name: "service error", timeoutMs: 200, header: `{"status":"NOT_FOUND"}`, wantErr: "read_record_chunk failed: NOT_FOUND"},
		{name: "malformed header", timeoutMs: 200, header: `{"status":"OK"`, payload: "discard", wantErr: "unmarshal response:"},
		{name: "empty header", timeoutMs: 200, wantErr: "unmarshal response:"},
		{name: "different header of same length", timeoutMs: 200, header: eosHeader, wantEOS: true},
		{name: "large header", timeoutMs: 200, header: strings.Repeat(" ", 256) + okHeader, payload: "large", wantPCM: "large"},
		{name: "back to default timeout", header: okHeader, payload: "last", wantPCM: "last"},
	}

	conn := &recordChunkTestConn{}
	reader := &AudioRecordChunkReader{conn: conn, sessionID: sessionID}
	for _, tt := range tests {
		if err := writeUdsMessage(&conn.responses, udsMessage{HeaderJSON: tt.header, Payload: []byte(tt.payload)}); err != nil {
			t.Fatal(err)
		}
	}

	// Retain chunks across later reads to verify their payloads are not reused.
	results := make([]*AudioChunkResult, len(tests))
	for i, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			conn.writes = 0
			chunk, err := reader.Read(tt.timeoutMs)
			if conn.writes != 1 {
				t.Fatalf("writes = %d, want 1", conn.writes)
			}
			msg, reqErr := readUdsMessage(&conn.requests)
			if reqErr != nil {
				t.Fatalf("read request frame: %v", reqErr)
			}
			var req audioRequest
			if err := json.Unmarshal([]byte(msg.HeaderJSON), &req); err != nil {
				t.Fatalf("decode request: %v", err)
			}
			if req.Op != "read_record_chunk" || req.SessionID != sessionID || req.TimeoutMs != tt.timeoutMs ||
				len(msg.Payload) != 0 || conn.requests.Len() != 0 {
				t.Fatalf("unexpected request frame: %+v", msg)
			}
			if tt.wantErr != "" {
				if chunk != nil || err == nil || !strings.HasPrefix(err.Error(), tt.wantErr) {
					t.Fatalf("Read() = %+v, %v; want nil and error starting with %q", chunk, err, tt.wantErr)
				}
				return
			}
			if err != nil || chunk == nil || chunk.EndOfStream != tt.wantEOS {
				t.Fatalf("Read() = %+v, %v; want chunk with EndOfStream = %t", chunk, err, tt.wantEOS)
			}
			results[i] = chunk
		})
	}
	for i, chunk := range results {
		if chunk != nil && string(chunk.PCM) != tests[i].wantPCM {
			t.Errorf("%s: retained PCM = %q, want %q", tests[i].name, chunk.PCM, tests[i].wantPCM)
		}
	}
}

// serveReapedRecordChunks answers exactly one chunk per connection and then
// closes it, reproducing how audio_service reaps an idle client connection.
func serveReapedRecordChunks(t *testing.T, socketPath string, chunks ...string) {
	t.Helper()
	listener, err := net.Listen("unix", socketPath)
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	t.Cleanup(func() { _ = listener.Close() })

	go func() {
		for _, chunk := range chunks {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			if _, err := readUdsMessage(conn); err != nil {
				_ = conn.Close()
				return
			}
			_ = writeUdsMessage(conn, udsMessage{
				HeaderJSON: `{"status":"OK"}`,
				Payload:    []byte(chunk),
			})
			// The service closes the connection; the reader's next write hits a
			// socket the server has already discarded.
			_ = conn.Close()
		}
	}()
}

func TestRecordChunkStreamFallsBackWhenServiceClosesConnection(t *testing.T) {
	socketPath := testSocketPath(t)
	serveReapedRecordChunks(t, socketPath, "first", "second", "third")

	stream := NewAudioServiceClient(socketPath).OpenRecordChunkStream(7)
	defer stream.Close()

	// The first read uses the persistent connection; the service closes it
	// afterwards. The stream must keep reading through the per-request path
	// instead of failing the realtime session.
	for _, want := range []string{"first", "second", "third"} {
		chunk, err := stream.Read(200)
		if err != nil {
			t.Fatalf("read %q after the service closed the connection: %v", want, err)
		}
		if string(chunk.PCM) != want {
			t.Fatalf("chunk = %q, want %q", chunk.PCM, want)
		}
	}
}

func TestRecordChunkStreamReportsServiceUnavailable(t *testing.T) {
	socketPath := testSocketPath(t)
	listener, err := net.Listen("unix", socketPath)
	if err != nil {
		t.Fatalf("listen: %v", err)
	}

	stream := NewAudioServiceClient(socketPath).OpenRecordChunkStream(7)
	defer stream.Close()

	accepted, err := listener.Accept()
	if err != nil {
		t.Fatalf("accept: %v", err)
	}

	// The service goes away entirely: the fallback must surface an error
	// rather than hide the failure.
	_ = accepted.Close()
	_ = listener.Close()

	if _, err := stream.Read(200); err == nil {
		t.Fatal("read after the audio service disappeared = nil, want an error")
	}
}

func TestSetPlaybackVolumeRejectsOutOfRange(t *testing.T) {
	client := NewAudioServiceClient("/tmp/does-not-matter.sock")

	for _, volume := range []int{-1, 101} {
		if err := client.SetPlaybackVolume(volume); err == nil {
			t.Fatalf("expected error for volume %d", volume)
		}
	}
}
