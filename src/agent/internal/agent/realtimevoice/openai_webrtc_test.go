package realtimevoice

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/pion/webrtc/v4"
)

// Negotiate against a second peer, not a mocked sender: the offer must carry
// both media tracks and the event channel before the single session POST.
func TestOpenAILiveScreenVideo(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	remote, err := webrtc.NewPeerConnection(webrtc.Configuration{})
	if err != nil {
		t.Fatal(err)
	}
	defer remote.Close()
	echo, err := webrtc.NewTrackLocalStaticRTP(webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeOpus, ClockRate: 48000, Channels: 2}, "reply", "live")
	if err != nil {
		t.Fatal(err)
	}
	if _, err = remote.AddTrack(echo); err != nil {
		t.Fatal(err)
	}
	video := make(chan []byte, 1)
	remote.OnTrack(func(track *webrtc.TrackRemote, _ *webrtc.RTPReceiver) {
		for {
			packet, _, err := track.ReadRTP()
			if err != nil {
				return
			}
			if track.Kind() == webrtc.RTPCodecTypeVideo {
				if track.Codec().MimeType != webrtc.MimeTypeH264 {
					t.Error("not H264")
				}
				video <- packet.Payload
				return
			}
			if err := echo.WriteRTP(packet); err != nil {
				return
			}
		}
	})
	messages := make(chan []byte, 8)
	remote.OnDataChannel(func(dc *webrtc.DataChannel) {
		if dc.Label() != "oai-events" {
			t.Error("wrong data channel")
		}
		dc.OnMessage(func(m webrtc.DataChannelMessage) { messages <- m.Data })
		dc.OnOpen(func() {
			for _, frame := range []string{
				`{"type":"session.started","session":{"id":"live_video","delegation":{"type":"client"}}}`,
				`{"type":"session.input_transcript.delta","delta":"tap it","start_ms":1,"end_ms":70}`,
				`{"type":"session.delegation.created","offset_ms":80,"delegation":{"id":"del_1","target":"client"}}`,
			} {
				if err := dc.SendText(frame); err != nil {
					t.Error(err)
					return
				}
			}
		})
	})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "POST" || r.URL.RequestURI() != "/v1/live/sessions?route=test" || r.Header.Get("Authorization") != "Bearer test" {
			t.Error("wrong Live session request")
		}
		var request struct {
			Session struct {
				Model      string
				Delegation struct{ Type string }
				Audio      struct {
					Format any
					Output struct{ Voice string }
				}
				Input []any
			}
			Transport struct{ Type, SDP string }
		}
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Error(err)
			return
		}
		cfg := request.Session
		if cfg.Model != "gpt-live-1.2" || cfg.Delegation.Type != "client" || cfg.Audio.Format != nil || cfg.Audio.Output.Voice != "marin" || len(cfg.Input) != 1 || request.Transport.Type != "webrtc" || !strings.Contains(request.Transport.SDP, "a=sendonly") {
			t.Error("invalid startup configuration or video direction")
		}
		if err := remote.SetRemoteDescription(webrtc.SessionDescription{Type: webrtc.SDPTypeOffer, SDP: request.Transport.SDP}); err != nil {
			t.Error(err)
			return
		}
		answer, err := remote.CreateAnswer(nil)
		if err != nil {
			t.Error(err)
			return
		}
		gathered := webrtc.GatheringCompletePromise(remote)
		if err = remote.SetLocalDescription(answer); err != nil {
			t.Error(err)
			return
		}
		select {
		case <-gathered:
		case <-ctx.Done():
			return
		}
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(map[string]any{"transport": map[string]string{"type": "webrtc", "sdp": remote.LocalDescription().SDP}})
	}))
	defer server.Close()
	session, err := DefaultProviderRegistry().Open(ctx, "openai", ProviderConfig{Endpoint: server.URL + "/v1?model=old&route=test"}, SessionConfig{APIKey: "test", Model: "gpt-live-1.2", ScreenVideo: true, InitialMessages: []DelegationMessage{{Role: "user", Content: "history"}}}, DeviceMediaConfig{Input: AudioFormat{SampleRate: 16000}})
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()
	if !session.Info().Capabilities.CanSendVideo || session.VideoSender == nil || session.Info().ID != "live_video" || session.CommentarySender == nil {
		t.Fatalf("incomplete session %+v", session.Info())
	}
	unit := []byte{0, 0, 0, 1, 0x65, 0x88, 0x90}
	if err := session.VideoSender.SendVideo(ctx, unit, 200*time.Millisecond); err != nil {
		t.Fatal(err)
	}
	pcm := make([]byte, 1600*2)
	for i := 0; i < len(pcm)/2; i++ {
		binary.LittleEndian.PutUint16(pcm[i*2:], uint16(int16(12000*math.Sin(2*math.Pi*440*float64(i)/16000))))
	}
	if err := session.SendAudio(ctx, pcm); err != nil {
		t.Fatal(err)
	}
	var sawFrame, heardEcho, receivedResult bool
	for !sawFrame || !heardEcho || !receivedResult {
		select {
		case <-ctx.Done():
			t.Fatalf("timeout: video=%t echo=%t result=%t", sawFrame, heardEcho, receivedResult)
		case err := <-session.Errors():
			t.Fatalf("peer closed: %v", err)
		case payload := <-video:
			if !bytes.Equal(payload, unit[4:]) {
				t.Fatalf("unexpected H.264 payload: %x", payload)
			}
			sawFrame = true
		case e, ok := <-session.Events():
			if !ok {
				t.Fatal("session ended early")
			}
			switch e.Kind {
			case EventAudio:
				heardEcho = heardEcho || !duplexQuietPCM(e.PCM)
			case EventDelegationCreated:
				if e.Delegation.Objective != "tap it" {
					t.Fatalf("missing transcript: %+v", e.Delegation)
				}
				if _, err := session.CommentarySender.SendCommentary(ctx, "done", "completed", e.Delegation.ID); err != nil {
					t.Fatal(err)
				}
			}
		case raw := <-messages:
			var frame map[string]any
			if json.Unmarshal(raw, &frame) != nil || frame["type"] != "session.commentary.append" || frame["delegation_id"] != "del_1" {
				t.Fatalf("unexpected data channel command: %s", raw)
			}
			receivedResult = true
		}
	}
}

func TestLiveMicrophoneBurstDoesNotBlockPlayback(t *testing.T) {
	// No sender is draining the queue. The shared event loop must still be
	// able to submit every capture and get back to processing speaker audio.
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	peer := &livePeer{done: make(chan struct{})}
	send := func(pcm []byte) {
		t.Helper()
		if err := peer.SendAudio(ctx, pcm); err != nil {
			t.Fatal(err)
		}
	}
	var stream []byte
	for i := 1; i <= 16; i++ {
		// Board captures are 32 ms, not aligned to the 20 ms Opus clock.
		chunk := bytes.Repeat([]byte{byte(i)}, 32*liveMicBytesPerMS)
		stream = append(stream, chunk...)
		send(chunk)
		clear(chunk)
	}
	var frame [liveMicFrameBytes]byte
	want := stream[len(stream)-liveMicMaxBytes:]
	for len(want) > 0 {
		peer.mic.readFrame(&frame)
		if !bytes.Equal(frame[:], want[:len(frame)]) {
			t.Fatal("burst did not retain newest microphone samples in order")
		}
		want = want[len(frame):]
	}
	peer.mic.readFrame(&frame)
	if frame != [liveMicFrameBytes]byte{} {
		t.Fatal("stalled microphone replayed previous audio")
	}
	// A single large capture must obey the same bound as many small ones.
	send(stream)
	peer.mic.readFrame(&frame)
	if !bytes.Equal(frame[:], stream[len(stream)-liveMicMaxBytes:][:len(frame)]) {
		t.Fatal("oversized capture kept stale audio")
	}
}
