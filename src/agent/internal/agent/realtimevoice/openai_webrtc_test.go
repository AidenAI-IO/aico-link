package realtimevoice

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"aico-agent/internal/logging"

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
		sdp := answerLiveOffer(t, ctx, remote, request.Transport.SDP)
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(map[string]any{"transport": map[string]string{"type": "webrtc", "sdp": sdp}})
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

func answerLiveOffer(t *testing.T, ctx context.Context, remote *webrtc.PeerConnection, offer string) string {
	t.Helper()
	if err := remote.SetRemoteDescription(webrtc.SessionDescription{Type: webrtc.SDPTypeOffer, SDP: offer}); err != nil {
		t.Error(err)
		return ""
	}
	answer, err := remote.CreateAnswer(nil)
	if err != nil {
		t.Error(err)
		return ""
	}
	gathered := webrtc.GatheringCompletePromise(remote)
	if err = remote.SetLocalDescription(answer); err != nil {
		t.Error(err)
		return ""
	}
	select {
	case <-gathered:
		return remote.LocalDescription().SDP
	case <-ctx.Done():
		return ""
	}
}

type skydiveSignal func(*http.Request) (*http.Response, error)

func (f skydiveSignal) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

type skydiveTestInput struct {
	calls chan string
	held  []string
}

func (s *skydiveTestInput) Execute(cmd SkydiveCommand) error {
	s.calls <- cmd.Type
	switch cmd.Type {
	case "computer.hold":
		s.held = []string{cmd.Key}
	case "computer.text":
		if cmd.Text != "not a reply" {
			return io.ErrUnexpectedEOF
		}
	case "computer.move":
		if _, _, err := cmd.Resolve(0, 0); err != nil {
			return ErrSkydiveCoordinates
		}
	case "computer.click":
		if cmd.PointerTrace == nil {
			return io.ErrClosedPipe
		}
		*cmd.PointerTrace = SkydivePointerTrace{
			FrameSeq: "42", Width: 1920, Height: 1080,
			ActiveX: 710, ActiveWidth: 500, ActiveHeight: 1080,
			CursorX: 960, CursorY: 540,
			Target: &SkydiveMappedPoint{PixelX: 677, PixelY: 1128},
		}
		return ErrSkydiveCoordinates
	}
	return nil
}

func (s *skydiveTestInput) Reset()                  { s.held = []string{} }
func (s *skydiveTestInput) HeldModifiers() []string { return s.held }

func TestSkydiveClampedPointDiagnostics(t *testing.T) {
	cmd := SkydiveCommand{
		Type:         "computer.move",
		SkydivePoint: SkydivePoint{X: json.RawMessage("960"), Y: json.RawMessage("1063")},
		PointerTrace: &SkydivePointerTrace{
			FrameSeq: "41136", ActiveX: 722, ActiveY: 14, ActiveWidth: 475, ActiveHeight: 1028,
			Target: &SkydiveMappedPoint{PixelX: 960, PixelY: 1063, NormalizedY: 1000, Valid: true},
		},
	}
	fields := map[string]any{}
	for _, f := range cmd.appendPointerFields(nil) {
		fields[f.Key] = f.Value
	}
	if fields["pixel_y"] != 1063.0 || fields["overflow_y"] != 22.0 || fields["clamped_y"] != 1041.0 ||
		fields["normalized_y"] != 1000.0 || fields["y_error"] != nil || fields["clamped_x"] != nil {
		t.Fatalf("expected an adjusted y, not a rejected point: %v", fields)
	}
}

func TestSkydiveRejection(t *testing.T) {
	var commands skydiveCommands
	events := commands.translate(nil, []byte(`{"type":"error","error":{"code":"client_upgrade_required","message":"Upgrade\nclient\u202e now","param":"session.computer.timing","extra":"private"}}`))
	if len(events) != 1 || events[0].Kind != EventError || events[0].Error == nil {
		t.Fatal("missing session rejection")
	}
	got := events[0].Error.Error()
	if got != "Skydive: request rejected (client_upgrade_required; param=session.computer.timing)" {
		t.Fatalf("unexpected rejection: %q", got)
	}
	if detail := skydiveErrorDetail([]byte(`{"error":{"code":"token=\"short\"","param":"a=ice-pwd:private","message":"user conversation"}}`)); detail != "" {
		t.Fatal("unrecognized provider error content reached diagnostics")
	}
	client := &http.Client{Transport: skydiveSignal(func(*http.Request) (*http.Response, error) {
		body := `{"error":{"code":"unauthorized","message":"Authorization: Bearer private","param":{"value":"private"}}}`
		return &http.Response{StatusCode: 403, Body: io.NopCloser(strings.NewReader(body))}, nil
	})}
	offer := liveOffer{client: client, endpoint: SkydiveEndpoint}
	_, err := offer.exchangeSDP(t.Context(), "offer")
	if err == nil || !strings.Contains(err.Error(), "403") || !strings.Contains(err.Error(), "unauthorized") || strings.Contains(err.Error(), "private") {
		t.Fatalf("unexpected signaling error: %v", err)
	}
}

func TestSkydiveSession(t *testing.T) {
	t.Run("one batch", func(t *testing.T) { testSkydiveSession(t, false) })
	t.Run("split batches", func(t *testing.T) { testSkydiveSession(t, true) })
}

func testSkydiveSession(t *testing.T, split bool) {
	var logs bytes.Buffer
	restore := logging.SetOutput(&logs)
	defer restore()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	remote, err := webrtc.NewPeerConnection(webrtc.Configuration{})
	if err != nil {
		t.Fatal(err)
	}
	defer remote.Close()
	negotiated := true
	dc, err := remote.CreateDataChannel("", &webrtc.DataChannelInit{Negotiated: &negotiated, ID: new(uint16)})
	if err != nil {
		t.Fatal(err)
	}
	dc.OnOpen(func() {
		if err := dc.SendText(`{"type":"session.created","session":{"id":"sky"}}`); err != nil {
			t.Error(err)
		}
	})
	incoming := make(chan []byte, 4)
	dc.OnMessage(func(m webrtc.DataChannelMessage) { incoming <- m.Data })
	client := &http.Client{Transport: skydiveSignal(func(req *http.Request) (*http.Response, error) {
		var offer struct {
			Session struct {
				Type, Context string
				Computer      struct {
					Reasoning string `json:"reasoning_effort"`
					Timing    struct {
						Freshness bool `json:"client_action_freshness"`
						Monotonic bool `json:"client_monotonic"`
					}
				}
			}
			Transport struct {
				DCID *int
				SDP  string
			}
		}
		if err := json.NewDecoder(req.Body).Decode(&offer); err != nil {
			t.Fatal(err)
		}
		sdp := offer.Transport.SDP
		if req.URL.String() != SkydiveEndpoint || offer.Session.Type != "skydive" || offer.Session.Context != "use the screen" ||
			offer.Transport.DCID == nil || *offer.Transport.DCID != 0 || !strings.Contains(sdp, "opus/48000/2") || !strings.Contains(sdp, "H264/90000") {
			t.Fatal("wrong Skydive offer")
		}
		computer := offer.Session.Computer
		if computer.Reasoning != "low" || !computer.Timing.Freshness || !computer.Timing.Monotonic {
			t.Fatal("incomplete Skydive client capabilities")
		}
		body, _ := json.Marshal(map[string]any{"transport": map[string]string{"sdp": answerLiveOffer(t, ctx, remote, sdp)}})
		return &http.Response{StatusCode: 200, Body: io.NopCloser(bytes.NewReader(body))}, nil
	})}
	p := SkydiveProvider{Client: client}
	device := &skydiveTestInput{calls: make(chan string, 8)}
	session, err := p.Open(ctx, SessionConfig{Instructions: "use the screen", ScreenVideo: true, SkydiveInput: device})
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()
	if err := session.(TextSession).SendText(ctx, "what is visible?"); err != nil {
		t.Fatal(err)
	}
	receive := func() []byte {
		select {
		case data := <-incoming:
			return data
		case <-ctx.Done():
			t.Fatal(ctx.Err())
			return nil
		}
	}
	var input map[string]string
	if err := json.Unmarshal(receive(), &input); err != nil || input["type"] != "input.text.append" || input["text"] != "what is visible?" || input["source"] != "typed" || input["submission_id"] == "" || input["event_id"] == "" {
		t.Fatal("wrong typed submission")
	}
	const second = `{"op":"ready","command_id":"line2","command":{"type":"computer.ink","tool":"text1","text":"a lake"}}`
	extra := "," + second
	if split {
		extra = ""
	}
	if err := dc.SendText(`{"type":"computer.commands","updates":[
		{"op":"begin","command_id":"a","command":{"type":"computer.ink"}},
		{"op":"ready","command_id":"a","command":{"type":"computer.ink","tool":"text1","text":"a tree"}},
		{"op":"ready","command_id":"a","command":{"type":"computer.ink","tool":"text1","text":"duplicate"}},
		{"op":"ready","command_id":"b","command":{"type":"computer.text","text":"not a reply"}},
		{"op":"ready","command_id":"c","command":{"type":"computer.hold","key":"ctrl"}}` + extra + `
	]}`); err != nil {
		t.Fatal(err)
	}
	var ack struct {
		Type    string
		Results []map[string]any
		Held    []string `json:"held_modifiers"`
	}
	wantResults := 4
	if split {
		wantResults = 3
		if err := dc.SendText(`{"type":"computer.commands","updates":[` + second + `]}`); err != nil {
			t.Fatal(err)
		}
	}
	if err := json.Unmarshal(receive(), &ack); err != nil || ack.Type != "computer.command.results" || len(ack.Results) != wantResults ||
		ack.Results[0]["status"] != "succeeded" || ack.Results[1]["status"] != "succeeded" || len(ack.Held) != 1 || ack.Held[0] != "ctrl" {
		t.Fatalf("incorrect command results: %+v", ack)
	}
	if split {
		if err := json.Unmarshal(receive(), &ack); err != nil || len(ack.Results) != 1 || ack.Results[0]["command_id"] != "line2" {
			t.Fatalf("missing acknowledgement for second batch: %+v", ack)
		}
	}
	if err := dc.SendText(`{"type":"computer.commands","updates":[
		{"op":"ready","command_id":"b","command":{"type":"computer.text","text":"not a reply"}},
		{"op":"ready","command_id":"d","command":{"type":"computer.click","x":{"relative":-283},"y":1128}},
		{"op":"ready","command_id":"e","command":{"type":"computer.press","key":"enter"}}
	]}`); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(receive(), &ack); err != nil || len(ack.Results) != 2 || ack.Results[0]["command_id"] != "d" ||
		ack.Results[0]["status"] != "failed" || ack.Results[1]["status"] != "failed" || len(ack.Held) != 0 {
		t.Fatalf("failed device action not reflected in results: %+v", ack)
	}
	if len(device.calls) != 3 || <-device.calls != "computer.text" || <-device.calls != "computer.hold" || <-device.calls != "computer.click" {
		t.Fatal("out-of-order, duplicated or dependent input")
	}
	if err := dc.SendText(`{"type":"computer.commands","updates":[
		{"op":"ready","command_id":"f","command":{"type":"computer.move","x":{"relative":"sensitive"},"y":100}}
	]}`); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(receive(), &ack); err != nil || len(ack.Results) != 1 || ack.Results[0]["status"] != "failed" {
		t.Fatalf("malformed coordinate was not rejected: %+v", ack)
	}
	restore()
	log := logs.String()
	if strings.Contains(log, "not a reply") || strings.Contains(log, "a tree") || strings.Contains(log, "ctrl") || strings.Contains(log, "sensitive") ||
		strings.Count(log, "type=computer.text ") != 1 || !strings.Contains(log, "type=computer.click status=failed") || !strings.Contains(log, "reason=prior_failure") {
		t.Fatalf("missing, repeated or sensitive action diagnostics: %s", log)
	}
	for _, want := range []string{"frame_seq=42", "orientation=portrait", "x_mode=relative", "raw_x=-283", "raw_y=1128", "overflow_x=-33", "overflow_y=49", "y_error=out_of_bounds", "x_error=malformed"} {
		if !strings.Contains(log, want) {
			t.Fatalf("missing %s in coordinate diagnostics: %s", want, log)
		}
	}
	if err := dc.SendText(`{"type":"session.closed"}`); err != nil {
		t.Fatal(err)
	}
	var text, final string
	for {
		select {
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		case e, ok := <-session.Events():
			if !ok {
				t.Fatal("session closed early")
			}
			switch e.Kind {
			case EventTranscriptDelta:
				text += e.Text
			case EventTranscriptFinal:
				final = e.Text
			case EventResponseDone:
				if text != "a tree\na lake" || final != text {
					t.Fatalf("wrong or duplicate reply: deltas=%q final=%q", text, final)
				}
				return
			case EventToolCall, EventDelegationCreated:
				t.Fatal("Skydive used the tool or delegation path")
			}
		}
	}
}

func TestLiveMicrophonePreroll(t *testing.T) {
	peer := &livePeer{done: make(chan struct{})}
	peer.ReservePreroll(5 * time.Second)
	var want, got bytes.Buffer
	queue := func(i int) {
		t.Helper()
		pcm := bytes.Repeat([]byte{byte(i)}, liveMicFrameBytes)
		want.Write(pcm)
		if err := peer.SendAudio(t.Context(), pcm); err != nil {
			t.Fatal(err)
		}
	}
	for i := range 250 {
		queue(i)
	}
	var frame [liveMicFrameBytes]byte
	for i := range 150 {
		queue(i + 250) // live speech continues while the backlog drains
		for range 3 {
			more := peer.mic.readFrame(&frame)
			got.Write(frame[:])
			if !more {
				break
			}
		}
	}
	if !bytes.Equal(want.Bytes(), got.Bytes()) || peer.mic.dropped != 0 || peer.mic.preroll != 0 {
		t.Fatalf("lost or delayed speech: want=%d got=%d dropped=%d", want.Len(), got.Len(), peer.mic.dropped)
	}
	peer.ReservePreroll(time.Second)
	queue(1)
	peer.DiscardBufferedAudio()
	if peer.mic.readFrame(&frame) || frame != [liveMicFrameBytes]byte{} || peer.mic.preroll != 0 {
		t.Fatal("mute retained buffered speech")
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
