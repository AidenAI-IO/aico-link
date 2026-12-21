package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"aico-agent/internal/agent/mnk"
	"aico-agent/internal/agent/screen"
	"aico-agent/internal/agent/screenprovider"
	"github.com/pion/webrtc/v4"
	"nhooyr.io/websocket"
)

func TestCoordinateDebugVideoOptionsAndUnavailableService(t *testing.T) {
	server := &Server{}
	for _, test := range []struct {
		method, query string
		status        int
	}{
		{"POST", "", 405}, {"GET", "?fps=0", 400}, {"GET", "?fps=31", 400}, {"GET", "?fps=abc", 400}, {"GET", "?fps=%zz", 400}, {"GET", "?control=%zz", 400},
		{"GET", "?bitrate=0", 400}, {"GET", "?bitrate=20000001", 400}, {"GET", "?fps=15&fps=30", 400},
		{"GET", "?codec=vp8", 400}, {"GET", "?codec=h265&codec=h264", 400}, {"GET", "?codec=%zz", 400}, {"GET", "?codec=h265", 503}, {"GET", "?control=yes", 400}, {"GET", "?control=1&control=0", 400}, {"GET", "", 503},
	} {
		recorder := httptest.NewRecorder()
		server.handleCoordinateDebugVideo(recorder, httptest.NewRequest(test.method, "/api/coordinate-debug/video"+test.query, nil))
		if recorder.Code != test.status {
			t.Errorf("%s %s: got %d, want %d", test.method, test.query, recorder.Code, test.status)
		}
	}
	server.runtime = &Runtime{}
	probe := httptest.NewRecorder()
	server.handleCoordinateDebugVideo(probe, httptest.NewRequest("HEAD", "/api/coordinate-debug/video?codec=h265", nil))
	if probe.Code != http.StatusNoContent || probe.Body.Len() != 0 || server.videoPreviewSessions.Load() != 0 {
		t.Fatalf("authorization probe allocated a video session: %d %s", probe.Code, probe.Body.String())
	}
	recorder := httptest.NewRecorder()
	server.handleCoordinateDebugVideo(recorder, httptest.NewRequest("GET", "/api/coordinate-debug/video", nil))
	if recorder.Code != 426 {
		t.Fatalf("MJPEG fallback must stay disabled: %d", recorder.Code)
	}
}

func TestCoordinateDebugVideoTransportAndControlGeometry(t *testing.T) {
	for _, test := range []struct{ codec, scenario string }{
		{"h264", "increasing"}, {"h264", "duplicate"}, {"h264", "decreasing"},
		{"h265", "increasing"}, {"h265", "duplicate"}, {"h265", "decreasing"},
	} {
		codec, scenario := test.codec, test.scenario
		t.Run(codec+"/"+scenario, func(t *testing.T) {
			dir, err := os.MkdirTemp("/tmp", "aico-video-")
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = os.RemoveAll(dir) })
			socket := filepath.Join(dir, "frame.sock")
			listener, err := net.Listen("unix", socket)
			if err != nil {
				t.Fatal(err)
			}
			sourceCtx, sourceCancel := context.WithCancel(context.Background())
			invalidTimestamps := make(chan struct{})
			var workers sync.WaitGroup
			workers.Add(1)
			go func() {
				defer workers.Done()
				for {
					conn, err := listener.Accept()
					if err != nil {
						return
					}
					workers.Add(1)
					go func() {
						defer workers.Done()
						defer conn.Close()
						stop := context.AfterFunc(sourceCtx, func() { conn.Close() })
						defer stop()
						body, _, err := screenprovider.ReadUDSMessage(conn)
						if err != nil {
							return
						}
						var request struct {
							Format  string `json:"format"`
							Bitrate int    `json:"bitrate"`
						}
						if json.Unmarshal(body, &request) != nil {
							return
						}
						payload := []byte{0, 0, 0, 1, 0x65, 0x88, 0x84}
						if codec == "h265" {
							payload = []byte{0, 0, 0, 1, 0x26, 1, 0x88}
						}
						if request.Format != codec || request.Bitrate != 4000000 {
							t.Errorf("wrong video request: %s", body)
							return
						}
						var previousPTS uint64
						for seq := 1; sourceCtx.Err() == nil; seq++ {
							pts := uint64(seq) * 33333333
							select {
							case <-invalidTimestamps:
								pts = previousPTS
								if scenario == "decreasing" {
									pts--
								}
							default:
							}
							previousPTS = pts
							header := fmt.Sprintf(`{"method":"video_stream","status":"OK","frame":{"seq":"%d","capture_ts_ns":"%d","width":128,"height":72,"source_width":128,"source_height":72,"crop_width":128,"crop_height":72,"active_x":44,"active_y":0,"active_width":40,"active_height":72,"pixel_format":%q,"bytes":%d}}`, seq, pts, request.Format, len(payload))
							if screenprovider.WriteUDSMessage(conn, []byte(header), payload) != nil {
								return
							}
							select {
							case <-time.After(time.Second / 30):
							case <-sourceCtx.Done():
								return
							}
						}
					}()
				}
			}()
			defer func() { sourceCancel(); listener.Close(); workers.Wait() }()
			state := &screen.ScreenState{}
			width, height := 400, 720
			state.UpdatePhoneScreenInfo(screen.PhoneScreenInfo{WidthPixels: &width, HeightPixels: &height})
			state.Update(640, 480)
			touchpad := mnk.NewTouchpadHIDProvider(nil, nil, nil, state, "qwerty", nil)
			touchpad.SetTouchpadTurn(mnk.TouchpadTurnedLeft)
			turn := &touchpadTurnCorrector{provider: touchpad, landscapeTurn: mnk.TouchpadTurnedLeft}
			server := &Server{runtime: &Runtime{config: Config{HID: HIDConfig{FrameSocket: socket}}, tools: &ToolSet{screen: state, mnkProvider: touchpad, touchpadTurn: turn}}}
			httpServer := httptest.NewServer(http.HandlerFunc(server.handleCoordinateDebugVideo))
			defer httpServer.Close()
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			client, err := newPreviewPeer(codec)
			if err != nil {
				t.Fatal(err)
			}
			defer client.Close()
			_, err = client.AddTransceiverFromKind(webrtc.RTPCodecTypeVideo, webrtc.RTPTransceiverInit{Direction: webrtc.RTPTransceiverDirectionRecvonly})
			if err != nil {
				t.Fatal(err)
			}
			data, err := client.CreateDataChannel("video-metadata", nil)
			if err != nil {
				t.Fatal(err)
			}
			timestamp := make(chan uint32, 1)
			client.OnTrack(func(track *webrtc.TrackRemote, _ *webrtc.RTPReceiver) {
				if !strings.EqualFold(track.Codec().MimeType, "video/"+codec) {
					t.Errorf("unexpected RTP codec: %s", track.Codec().MimeType)
				}
				packet, _, err := track.ReadRTP()
				if err == nil {
					timestamp <- packet.Timestamp
				}
			})
			type frameMessage struct {
				Timestamp uint32            `json:"rtp_timestamp"`
				Headers   map[string]string `json:"headers"`
			}
			metadata := make(chan frameMessage, 64)
			data.OnMessage(func(message webrtc.DataChannelMessage) {
				var frame frameMessage
				if json.Unmarshal(message.Data, &frame) == nil {
					select {
					case metadata <- frame:
					default:
					}
				}
			})
			query := "?control=1"
			if codec == "h265" {
				query += "&codec=h265"
			}
			conn, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(httpServer.URL, "http")+query, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close(websocket.StatusNormalClosure, "")
			offer, err := client.CreateOffer(nil)
			if err != nil {
				t.Fatal(err)
			}
			gathered := webrtc.GatheringCompletePromise(client)
			if err = client.SetLocalDescription(offer); err != nil {
				t.Fatal(err)
			}
			select {
			case <-gathered:
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
			body, _ := json.Marshal(client.LocalDescription())
			if err = conn.Write(ctx, websocket.MessageText, body); err != nil {
				t.Fatal(err)
			}
			_, body, err = conn.Read(ctx)
			if err != nil {
				t.Fatal(err)
			}
			var answer webrtc.SessionDescription
			if json.Unmarshal(body, &answer) != nil || answer.Type != webrtc.SDPTypeAnswer {
				t.Fatalf("invalid answer: %s", body)
			}
			if strings.Contains(strings.ToLower(answer.SDP), "vp8") {
				t.Fatal("unexpected codec fallback")
			}
			if err = client.SetRemoteDescription(answer); err != nil {
				t.Fatal(err)
			}
			var received uint32
			select {
			case received = <-timestamp:
			case <-ctx.Done():
				t.Fatal("no video RTP:", ctx.Err())
			}
			matched := false
			for !matched {
				select {
				case frame := <-metadata:
					matched = frame.Timestamp == received && frame.Headers["content-type"] == "video/"+codec && frame.Headers["x-frame-active-x"] == "44" &&
						frame.Headers["x-frame-active-width"] == "40" && frame.Headers["x-frame-touchpad-turn"] == "0"
				case <-ctx.Done():
					t.Fatalf("no RTP timestamp with matching geometry: RTP=%d", received)
				}
			}
			if scenario == "increasing" {
				// Ownership changes must not require renegotiating the video.
				release, _, _ := server.runtime.devicePermission.tryAcquire("gui-worker")
				for _, want := range []string{"1", ""} {
					if want == "" {
						release()
					}
					for {
						select {
						case frame := <-metadata:
							if frame.Headers["x-frame-view-only"] != want {
								continue
							}
							if frame.Headers["x-frame-active-width"] != "40" {
								t.Fatal("lost video geometry during ownership change")
							}
						case <-ctx.Done():
							t.Fatalf("no frame with view-only=%q", want)
						}
						break
					}
				}
			} else {
				close(invalidTimestamps)
				_, body, err := conn.Read(ctx)
				if err != nil {
					t.Fatal("missing terminal timestamp error:", err)
				}
				var failure struct {
					Type             string `json:"type"`
					Error            string `json:"error"`
					InvalidFrame     bool   `json:"invalid_frame"`
					Retryable        bool   `json:"retryable"`
					CodecUnavailable bool   `json:"codec_unavailable"`
				}
				if json.Unmarshal(body, &failure) != nil || failure.Type != "error" || !failure.InvalidFrame || failure.Retryable || failure.CodecUnavailable || !strings.Contains(failure.Error, "non-monotonic video timestamp") {
					t.Fatalf("timestamp rejection was not terminal: %s", body)
				}
			}
			conn.Close(websocket.StatusNormalClosure, "")
			deadline := time.Now().Add(2 * time.Second)
			for server.videoPreviewSessions.Load() != 0 && time.Now().Before(deadline) {
				time.Sleep(10 * time.Millisecond)
			}
			if server.videoPreviewSessions.Load() != 0 {
				t.Fatal("video subscription not released on signaling close")
			}
			if w, h, _ := state.Dimensions(); w != 640 || h != 480 {
				t.Fatalf("video overwrote screenshot calibration: %dx%d", w, h)
			}
		})
	}
}
