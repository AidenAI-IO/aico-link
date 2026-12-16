package agent

import (
	"bytes"
	"context"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"nhooyr.io/websocket"
)

func TestDebugMicrophone(t *testing.T) {
	for _, tc := range []struct {
		mode       string
		disconnect bool
	}{{"processed", false}, {"raw", false}, {"raw", true}} {
		name := tc.mode
		if tc.disconnect {
			name += "-disconnect"
		}
		t.Run(name, func(t *testing.T) {
			var stopped, sent atomic.Bool
			first := make(chan struct{})
			drained := make(chan struct{})
			socket := startFakeAudioServiceSocket(t, func(req audioRequest) (audioResponse, []byte) {
				switch req.Op {
				case "start_debug_recording":
					if req.Mode != tc.mode || req.MicSensitivity != "high" || req.SampleRate != 16000 || req.Channels != 1 || req.BitWidth != 16 {
						t.Errorf("unexpected capture request: %+v", req)
					}
					return audioResponse{Status: "OK", SessionID: 73}, nil
				case "stop_recording":
					if req.SessionID != 73 || stopped.Swap(true) {
						t.Error("unexpected stop")
					}
					return audioResponse{Status: "OK"}, nil
				case "read_record_chunk":
					if stopped.Load() {
						close(drained)
						return audioResponse{Status: "OK", EndOfStream: true}, []byte{0xfe, 0xff}
					}
					if !sent.Swap(true) {
						close(first)
						return audioResponse{Status: "OK"}, []byte{1, 0}
					}
					time.Sleep(time.Millisecond)
					return audioResponse{Status: "TIMEOUT"}, nil
				default:
					t.Errorf("unexpected audio request: %s", req.Op)
					return audioResponse{Status: "INTERNAL_ERROR"}, nil
				}
			}, true)
			s := &Server{runtime: &Runtime{config: Config{Audio: AudioConfig{Socket: socket, MicSensitivity: "high"}}}}
			srv := httptest.NewServer(s.Handler())
			defer srv.Close()
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			conn, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(srv.URL, "http")+"/api/debug/microphone?mode="+tc.mode, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close(websocket.StatusNormalClosure, "")
			kind, msg, err := conn.Read(ctx)
			if err != nil || kind != websocket.MessageText || string(msg) != "recording" {
				t.Fatalf("start: %q, %v", msg, err)
			}
			select {
			case <-first:
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
			if tc.disconnect {
				_ = conn.Close(websocket.StatusGoingAway, "")
			} else {
				if err := conn.Write(ctx, websocket.MessageText, []byte("stop")); err != nil {
					t.Fatal(err)
				}
				kind, wav, err := conn.Read(ctx)
				if err != nil || kind != websocket.MessageBinary || !bytes.Equal(wav, pcm16MonoToWAV([]int16{1, -2}, 16000)) {
					t.Fatalf("WAV with tail: %q, %v", wav, err)
				}
			}
			select {
			case <-drained:
			case <-ctx.Done():
				t.Fatal("recording not drained")
			}
		})
	}
}
