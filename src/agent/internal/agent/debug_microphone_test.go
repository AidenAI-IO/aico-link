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
		name, mode    string
		disconnect    bool
		failFirstStop bool
	}{
		{name: "processed", mode: "processed"},
		{name: "raw", mode: "raw"},
		{name: "raw-disconnect", mode: "raw", disconnect: true},
		{name: "stop-retry", mode: "processed", failFirstStop: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var stopped, sent, failedStop atomic.Bool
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
					if tc.failFirstStop && !failedStop.Swap(true) {
						return audioResponse{Status: "INTERNAL_ERROR"}, nil
					}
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
			url := "ws" + strings.TrimPrefix(srv.URL, "http") + "/api/debug/microphone?mode=" + tc.mode
			conn, resp, err := websocket.Dial(ctx, url, &websocket.DialOptions{
				CompressionMode: websocket.CompressionNoContextTakeover,
			})
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close(websocket.StatusNormalClosure, "")
			if ext := resp.Header.Get("Sec-WebSocket-Extensions"); strings.Contains(ext, "permessage-deflate") {
				t.Errorf("unexpected compression negotiated for board recording: %s", ext)
			}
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
				if tc.failFirstStop {
					if err != nil || kind != websocket.MessageText || len(wav) == 0 {
						t.Fatalf("expected recording error after stop retry, got %q, %v", wav, err)
					}
				} else if err != nil || kind != websocket.MessageBinary || !bytes.Equal(wav, pcm16MonoToWAV([]int16{1, -2}, 16000)) {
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
