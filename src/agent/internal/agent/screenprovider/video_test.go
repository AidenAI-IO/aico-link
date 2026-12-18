package screenprovider

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"net"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestFrameVideoSubscription(t *testing.T) {
	for _, scenario := range []string{"cancel", "invalid JPEG", "size mismatch", "recovering", "invalid length"} {
		t.Run(scenario, func(t *testing.T) {
			socket := filepath.Join(t.TempDir(), "frame.sock")
			listener, err := net.Listen("unix", socket)
			if err != nil {
				t.Fatal(err)
			}
			defer listener.Close()
			closed := make(chan error, 1)
			go func() {
				conn, err := listener.Accept()
				if err != nil {
					closed <- err
					return
				}
				defer conn.Close()
				_ = conn.SetDeadline(time.Now().Add(3 * time.Second))
				header, _, err := ReadUDSMessage(conn)
				if err != nil {
					closed <- err
					return
				}
				var request map[string]any
				if err := json.Unmarshal(header, &request); err != nil {
					t.Error(err)
				}
				if request["method"] != "video_stream" || request["format"] != "jpeg" ||
					request["fps"] != float64(30) || request["quality"] != float64(80) {
					t.Errorf("unexpected subscription: %s", header)
				}
				if scenario == "invalid length" {
					var prefix [12]byte
					binary.LittleEndian.PutUint64(prefix[4:], 64*1024*1024+1)
					_, _ = conn.Write(prefix[:])
					var buffer [1]byte
					_, err = conn.Read(buffer[:])
					closed <- err
					return
				}
				jpeg := []byte{0xff, 0xd8, 0xff, 0xd9}
				response := `{"method":"video_stream","status":"OK","frame":{"seq":"42","width":1920,"height":1080,"pixel_format":"jpeg","bytes":"4"}}`
				switch scenario {
				case "invalid JPEG":
					jpeg[0] = 0
				case "size mismatch":
					response = strings.Replace(response, `"bytes":"4"`, `"bytes":"5"`, 1)
				case "recovering":
					response = `{"method":"video_stream","status":"SERVICE_RECOVERING"}`
				}
				if err := WriteUDSMessage(conn, []byte(response), jpeg); err != nil {
					closed <- err
					return
				}
				var buffer [1]byte
				_, err = conn.Read(buffer[:])
				closed <- err
			}()
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			frames := 0
			err = NewFrameService(socket).StreamJPEG(ctx, 30, 80, func(meta *FrameMetadata, jpeg []byte) error {
				frames++
				if meta.Seq != 42 || len(jpeg) != 4 {
					t.Errorf("unexpected frame: %+v %x", meta, jpeg)
				}
				cancel()
				return nil
			})
			if err == nil {
				t.Fatal("expected subscription to end")
			}
			if terminal := scenario == "invalid JPEG" || scenario == "size mismatch" || scenario == "invalid length"; errors.Is(err, ErrInvalidVideoFrame) != terminal {
				t.Fatalf("unexpected terminal error classification: scenario=%s error=%v", scenario, err)
			}
			if want := scenario == "cancel"; (frames == 1) != want {
				t.Fatalf("invalid frame reached consumer: scenario=%s frames=%d", scenario, frames)
			}
			select {
			case err := <-closed:
				if err != io.EOF {
					t.Fatalf("subscription socket was not closed: %v", err)
				}
			case <-time.After(4 * time.Second):
				t.Fatal("subscription did not release its socket")
			}
		})
	}
}

func TestH264AccessUnits(t *testing.T) {
	for _, test := range []struct {
		name  string
		data  []byte
		valid bool
	}{
		{"IDR", []byte{0, 0, 0, 1, 0x65, 0x88}, true},
		{"SPS PPS IDR", []byte{0, 0, 1, 0x67, 0x42, 0, 0, 0, 1, 0x68, 0x80, 0, 0, 1, 0x65, 0x88}, true},
		{"P frame", []byte{0, 0, 1, 0x41, 0x88}, true},
		{"JPEG", []byte{0xff, 0xd8, 0xff, 0xd9}, false},
		{"parameter sets only", []byte{0, 0, 1, 0x67, 0x42}, false},
		{"truncated NAL", []byte{0, 0, 0, 1}, false},
		{"forbidden bit", []byte{0, 0, 1, 0xe5, 0x88}, false},
		{"length-prefixed", []byte{0, 0, 0, 2, 0x65, 0x88}, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			if validH264AccessUnit(test.data) != test.valid {
				t.Fatalf("unexpected validation for %x", test.data)
			}
		})
	}
}

func TestH265AccessUnits(t *testing.T) {
	for _, test := range []struct {
		name  string
		data  []byte
		valid bool
	}{
		{"IDR", []byte{0, 0, 0, 1, 0x26, 1, 0x88}, true},
		{"VPS SPS PPS IDR", []byte{0, 0, 1, 0x40, 1, 0x80, 0, 0, 1, 0x42, 1, 0x80, 0, 0, 1, 0x44, 1, 0x80, 0, 0, 1, 0x26, 1, 0x88}, true},
		{"P frame", []byte{0, 0, 1, 2, 1, 0x88}, true},
		{"parameter sets only", []byte{0, 0, 1, 0x40, 1, 0x80}, false},
		{"H264", []byte{0, 0, 1, 0x65, 0x88}, false},
		{"truncated header", []byte{0, 0, 1, 0x26}, false},
		{"missing slice payload", []byte{0, 0, 1, 0x26, 1}, false},
		{"zero temporal ID", []byte{0, 0, 1, 0x26, 0, 0x88}, false},
		{"forbidden bit", []byte{0, 0, 1, 0xa6, 1, 0x88}, false},
		{"RTP aggregation is not Annex B", []byte{0, 0, 1, 0x60, 1, 0x88}, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			if validAnnexBAccessUnit(test.data, true) != test.valid {
				t.Fatalf("unexpected validation for %x", test.data)
			}
		})
	}
}
