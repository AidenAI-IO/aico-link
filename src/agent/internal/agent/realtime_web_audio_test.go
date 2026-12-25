package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"aico-agent/internal/agent/tts"
	"nhooyr.io/websocket"
)

// dialWebVoice opens the voice socket against a server that serves only it.
func dialWebVoice(t *testing.T, s *Server) (context.Context, *websocket.Conn) {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(s.handleRealtimeVoiceSocket))
	t.Cleanup(srv.Close)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	t.Cleanup(cancel)
	conn, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(srv.URL, "http"), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close(websocket.StatusNormalClosure, "") })
	return ctx, conn
}

func readWebVoiceControl(t *testing.T, ctx context.Context, conn *websocket.Conn) map[string]any {
	t.Helper()
	kind, data, err := conn.Read(ctx)
	if err != nil {
		t.Fatalf("read control message: %v", err)
	}
	if kind != websocket.MessageText {
		t.Fatalf("message kind = %v, want text", kind)
	}
	var message map[string]any
	if err := json.Unmarshal(data, &message); err != nil {
		t.Fatalf("decode control message %q: %v", data, err)
	}
	return message
}

func waitWebVoice(t *testing.T, ctx context.Context, what string, ok func() bool) {
	t.Helper()
	for !ok() {
		if ctx.Err() != nil {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(time.Millisecond)
	}
}

// A browser-started session must carry its audio over the socket in both
// directions, and the browser leaving must end the session's microphone
// stream so the session returns to standby.
func TestWebRealtimeVoiceSessionCarriesBrowserAudio(t *testing.T) {
	s := &Server{}
	activated := make(chan struct{}, 1)
	s.SetRealtimeVoiceActivation(func() { activated <- struct{}{} })
	ctx, conn := dialWebVoice(t, s)
	select {
	case <-activated:
	case <-ctx.Done():
		t.Fatal("browser start did not wake the session loop")
	}
	if status := s.RealtimeVoiceStatus(); status.State != "connecting" || status.Route != RealtimeAudioRouteWeb {
		t.Fatalf("status = %+v, want a connecting web session", status)
	}

	voice := s.ClaimRealtimeVoiceSession(Config{}, "")
	if voice == nil || voice.Route() != RealtimeAudioRouteWeb {
		t.Fatalf("claimed %+v, want the browser session", voice)
	}
	audio := voice.Audio()
	voice.MarkReady()
	if status := s.RealtimeVoiceStatus(); status.State != "active" || status.Route != RealtimeAudioRouteWeb {
		t.Fatalf("status = %+v, want an active web session", status)
	}

	// Muting one side must leave the other unchanged.
	if !s.setRealtimeVoiceMuted(nil, boolPtr(true)) || !voice.SpeakerMuted() || voice.Muted() {
		t.Fatalf("speaker mute: speaker=%t microphone=%t, want only the speaker muted", voice.SpeakerMuted(), voice.Muted())
	}
	if status := s.RealtimeVoiceStatus(); !status.SpeakerMuted || status.Muted {
		t.Fatalf("status = %+v, want only the speaker muted", status)
	}

	recording := audio.Recording()
	if _, err := recording.StartRecording(AudioFormat{SampleRate: 16000, Channels: 1, BitWidth: 16}); err != nil {
		t.Fatal(err)
	}
	start := readWebVoiceControl(t, ctx, conn)
	if format, _ := start["format"].(map[string]any); start["type"] != "capture_start" || format["sample_rate"] != float64(16000) {
		t.Fatalf("capture start = %v", start)
	}
	if err := conn.Write(ctx, websocket.MessageBinary, []byte{1, 2, 3, 4}); err != nil {
		t.Fatal(err)
	}
	chunk, err := recording.ReadRecordChunk(1, 2000)
	if err != nil || string(chunk.PCM) != string([]byte{1, 2, 3, 4}) {
		t.Fatalf("microphone chunk = %+v, %v", chunk, err)
	}

	playback := audio.Playback()
	id, err := playback.StartPlayback(tts.AudioFormat{SampleRate: 24000, Channels: 1, BitWidth: 16})
	if err != nil {
		t.Fatal(err)
	}
	if got := readWebVoiceControl(t, ctx, conn)["type"]; got != "playback_start" {
		t.Fatalf("message = %v, want playback_start", got)
	}
	SetPlaybackPreview(playback, "A spoken reply")
	preview := readWebVoiceControl(t, ctx, conn)
	if preview["type"] != "playback_text" || preview["text"] != "A spoken reply" {
		t.Fatalf("reply preview = %v", preview)
	}
	if err := playback.WritePlayChunk(id, []byte{5, 6}, false); err != nil {
		t.Fatal(err)
	}
	kind, data, err := conn.Read(ctx)
	if err != nil || kind != websocket.MessageBinary || string(data) != string([]byte{5, 6}) {
		t.Fatalf("speech frame = %v %v, %v", kind, data, err)
	}
	// Speech that reached the browser drains once it has had time to play.
	if err := playback.(interface {
		WaitForPlaybackDrain(context.Context) error
	}).WaitForPlaybackDrain(ctx); err != nil {
		t.Fatalf("drain after delivered speech: %v", err)
	}

	conn.Close(websocket.StatusNormalClosure, "")
	select {
	case <-voice.StopRequested():
	case <-ctx.Done():
		t.Fatal("browser disconnect did not stop the session")
	}
	for {
		chunk, err := recording.ReadRecordChunk(1, 200)
		if err != nil {
			t.Fatal(err)
		}
		if chunk.EndOfStream {
			break
		}
		if ctx.Err() != nil {
			t.Fatal("microphone stream did not end after the browser left")
		}
	}
	s.EndRealtimeVoiceSession(voice, "")
	if status := s.RealtimeVoiceStatus(); status.State != "idle" {
		t.Fatalf("status = %+v, want idle", status)
	}
}

func TestWebVoiceStopDeliversEndCueBeforeSocketClose(t *testing.T) {
	s := &Server{}
	s.SetRealtimeVoiceActivation(func() {})
	ctx, conn := dialWebVoice(t, s)
	if got := readWebVoiceControl(t, ctx, conn)["type"]; got != "capture_start" {
		t.Fatalf("first frame = %v, want capture_start", got)
	}
	voice := s.ClaimRealtimeVoiceSession(Config{}, "")
	dialog := &AudioDialog{}
	dialog.SetVoiceSession(voice)
	recording := voice.Audio().Recording()
	start, err := recording.StartRecording(AudioFormat(webRealtimePrerollFormat))
	if err != nil {
		t.Fatal(err)
	}
	s.stopRealtimeVoice()
	if err := recording.StopRecording(start.SessionID); err != nil {
		t.Fatal(err)
	}
	if err := dialog.PlaySessionEndPrompt(); err != nil {
		t.Fatal(err)
	}
	s.EndRealtimeVoiceSession(voice, "")

	if got := readWebVoiceControl(t, ctx, conn)["type"]; got != "capture_stop" {
		t.Fatalf("got %v before end cue, want capture_stop", got)
	}
	if got := readWebVoiceControl(t, ctx, conn)["type"]; got != "playback_start" {
		t.Fatalf("got %v before end cue, want playback_start", got)
	}
	var pcm []byte
	for len(pcm) < len(sessionEndPromptPCM) {
		kind, data, err := conn.Read(ctx)
		if err != nil || kind != websocket.MessageBinary {
			t.Fatalf("end cue interrupted after %d bytes: frame=%v err=%v", len(pcm), kind, err)
		}
		pcm = append(pcm, data...)
	}
	if !bytes.Equal(pcm, sessionEndPromptPCM) {
		t.Fatal("expected the same end cue as device playback")
	}
	if got := readWebVoiceControl(t, ctx, conn)["type"]; got != "ended" {
		t.Fatalf("got %v after end cue, want ended", got)
	}
}

func TestWebRealtimePlaybackPreviewIsBoundedAndDroppedOnInterruption(t *testing.T) {
	web := newWebRealtimeAudio(true)
	playback := voiceSessionPlayback{AudioServiceBackend: web.Playback()}
	// Classic's incremental TTS writer must forward text through the voice
	// wrapper without changing the text accepted by the synthesis provider.
	stream := &streamSessionWriter{session: &failingStreamSession{}, playback: playback}
	for _, text := range []string{"你好", strings.Repeat("世界", 100)} {
		if n, err := stream.Write([]byte(text)); n != len(text) || err != nil {
			t.Fatalf("synthesis write = %d, %v", n, err)
		}
	}
	if len(web.out) != 1 || len([]rune(web.queuedPreview)) != 160 || !strings.HasPrefix(web.queuedPreview, "你好") {
		t.Fatalf("incremental preview was not bounded: frames=%d text=%q", len(web.out), web.queuedPreview)
	}
	SetPlaybackPreview(playback, stream.preview+"不会改变预览")
	if len(web.out) != 1 {
		t.Fatal("unchanged preview queued another frame")
	}
	// Transcript deltas outnumber the send queue; only the latest waits.
	for i := 0; i <= webRealtimeSendQueue; i++ {
		SetPlaybackPreview(playback, fmt.Sprintf("delta %d", i))
	}
	if web.closed() || len(web.out) != 1 {
		t.Fatalf("previews filled the send queue: closed=%v frames=%d", web.closed(), len(web.out))
	}
	if err := web.Playback().WritePlayChunk(1, []byte{1, 2}, false); err != nil {
		t.Fatal(err)
	}
	if err := web.Playback().StopPlayback(1); err != nil {
		t.Fatal(err)
	}
	if len(web.out) != 1 || web.out[0].preview != nil || web.unsent != 0 || web.queuedPreview != "" || web.sentPreview != "" {
		t.Fatalf("interruption retained old preview or speech: %+v", web)
	}
	SetPlaybackPreview(playback, "Next reply")
	if web.queuedPreview != "Next reply" {
		t.Fatal("interruption prevented the next reply preview")
	}

	// Held speech keeps the preview queued before it; a later reply's
	// preview does not replace it.
	if err := web.Playback().WritePlayChunk(1, []byte{1, 2}, false); err != nil {
		t.Fatal(err)
	}
	SetPlaybackPreview(playback, "Third reply")
	var previews []string
	for _, frame := range web.out {
		if frame.preview != nil {
			previews = append(previews, *frame.preview)
		}
	}
	if strings.Join(previews, "|") != "Next reply|Third reply" {
		t.Fatalf("queued previews = %q, want each held reply's own", previews)
	}

	// Clearing a stream's unplayed preview leaves a newer one alone.
	ClearPlaybackPreview(playback, "Next reply")
	if web.queuedPreview != "Third reply" {
		t.Fatalf("stale clear removed the newer preview: %q", web.queuedPreview)
	}
	ClearPlaybackPreview(playback, "Third reply")
	if last := web.out[len(web.out)-1]; web.queuedPreview != "" || last.preview == nil || *last.preview != "" {
		t.Fatalf("clear did not queue an empty preview: queued=%q", web.queuedPreview)
	}
}

// A browser start withdrawn before the session loop reaches it must not make
// the loop open the board microphone for its leftover wakeup, and must leave
// nothing behind that would swallow a later device activation.
func TestWithdrawnWebRealtimeVoiceStartOpensNoSession(t *testing.T) {
	s := &Server{}
	s.SetRealtimeVoiceActivation(func() {})
	ctx, conn := dialWebVoice(t, s)
	waitWebVoice(t, ctx, "the queued start", s.RealtimeVoicePending)
	conn.Close(websocket.StatusNormalClosure, "")
	waitWebVoice(t, ctx, "the start to be withdrawn", func() bool { return !s.RealtimeVoicePending() })

	if voice := s.ClaimRealtimeVoiceSession(Config{}, ""); voice != nil {
		t.Fatalf("claimed a %s session for a withdrawn browser start", voice.Route())
	}
	if status := s.RealtimeVoiceStatus(); status.State != "idle" {
		t.Fatalf("status = %+v, want idle", status)
	}
	if voice := s.ClaimRealtimeVoiceSession(Config{}, RealtimeAudioRouteDevice); voice == nil || voice.Route() != RealtimeAudioRouteDevice {
		t.Fatalf("device activation after a withdrawn browser start claimed %+v, want a device session", voice)
	}
}

// A browser endpoint that has closed but is not yet released must not make a
// claim fall through to the device: the browser asked for its own audio.
func TestClosedWebRealtimeVoiceStartDoesNotFallBackToDevice(t *testing.T) {
	s := &Server{}
	s.SetRealtimeVoiceActivation(func() {})
	web := newWebRealtimeAudio(false)
	if err := s.startWebRealtimeVoice(web); err != nil {
		t.Fatal(err)
	}
	web.shutdown("") // Disconnected; releaseWebRealtimeVoice has not run yet.
	if voice := s.ClaimRealtimeVoiceSession(Config{}, ""); voice != nil {
		t.Fatalf("claimed a %s session for a closed browser endpoint", voice.Route())
	}
}

// A session that was asked to stop is over for the Web UI at once, even
// though the loop is still tearing it down: the status is idle and a new
// browser start queues behind it instead of being refused as busy.
func TestStoppedRealtimeVoiceSessionYieldsToNewBrowserStart(t *testing.T) {
	s := &Server{}
	s.SetRealtimeVoiceActivation(func() {})
	voice := s.ClaimRealtimeVoiceSession(Config{}, RealtimeAudioRouteDevice)
	if status := s.RealtimeVoiceStatus(); status.State != "connecting" || status.Route != RealtimeAudioRouteDevice {
		t.Fatalf("status = %+v, want a connecting device session", status)
	}
	s.stopRealtimeVoice()
	if !voice.Stopped() {
		t.Fatal("stop did not reach the running session")
	}
	if status := s.RealtimeVoiceStatus(); status.State != "idle" {
		t.Fatalf("status after stop = %+v, want idle", status)
	}
	if s.setRealtimeVoiceMuted(boolPtr(true), nil) {
		t.Fatal("a stopped session still accepted a mute")
	}

	ctx, _ := dialWebVoice(t, s)
	waitWebVoice(t, ctx, "the new browser start to queue", s.RealtimeVoicePending)
	if status := s.RealtimeVoiceStatus(); status.State != "connecting" || status.Route != RealtimeAudioRouteWeb {
		t.Fatalf("status = %+v, want the new browser start connecting", status)
	}
	// The old session's teardown must not take the new start with it.
	s.EndRealtimeVoiceSession(voice, "")
	if next := s.ClaimRealtimeVoiceSession(Config{}, ""); next == nil || next.Route() != RealtimeAudioRouteWeb {
		t.Fatalf("claimed %+v, want the new browser session", next)
	}
}

// A browser that stops reading must not stall the session loop: playback
// writes return at once, and the session's microphone stream ends once the
// backlog is full.
func TestStalledBrowserDoesNotBlockRealtimePlayback(t *testing.T) {
	s := &Server{}
	s.SetRealtimeVoiceActivation(func() {})
	ctx, _ := dialWebVoice(t, s) // Never read from: the browser has stalled.
	waitWebVoice(t, ctx, "the queued start", s.RealtimeVoicePending)
	voice := s.ClaimRealtimeVoiceSession(Config{}, "")
	if voice == nil {
		t.Fatal("browser session was not claimed")
	}
	playback := voice.Audio().Playback()
	id, err := playback.StartPlayback(tts.AudioFormat{SampleRate: 24000, Channels: 1, BitWidth: 16})
	if err != nil {
		t.Fatal(err)
	}
	// More speech than the socket buffers and the backlog can hold.
	chunk := make([]byte, 64<<10)
	started := time.Now()
	for i := 0; i < 2*webRealtimeSendQueue; i++ {
		if err := playback.WritePlayChunk(id, chunk, false); err != nil {
			t.Fatal(err)
		}
	}
	if elapsed := time.Since(started); elapsed > 2*time.Second {
		t.Fatalf("playback writes to a stalled browser took %s; the session loop would stall", elapsed)
	}
	end, err := voice.Audio().Recording().ReadRecordChunk(1, 2000)
	if err != nil || !end.EndOfStream {
		t.Fatalf("microphone read = %+v, %v; want the stream ended for a browser that cannot keep up", end, err)
	}
}

// A reconnected provider session captures again on the same endpoint. The
// reader of the earlier capture must end instead of taking microphone audio
// meant for the new one.
func TestWebRealtimeRecordingEndsReaderOfEarlierCapture(t *testing.T) {
	web := newWebRealtimeAudio(false)
	recording := web.Recording()
	format := AudioFormat{SampleRate: 16000, Channels: 1, BitWidth: 16}
	first, err := recording.StartRecording(format)
	if err != nil {
		t.Fatal(err)
	}
	if err := recording.StopRecording(first.SessionID); err != nil {
		t.Fatal(err)
	}
	second, err := recording.StartRecording(format)
	if err != nil {
		t.Fatal(err)
	}
	web.mic <- []byte{1, 2}
	if chunk, err := recording.ReadRecordChunk(first.SessionID, 1000); err != nil || !chunk.EndOfStream {
		t.Fatalf("read on the earlier capture = %+v, %v; want the end of its stream", chunk, err)
	}
	if chunk, err := recording.ReadRecordChunk(second.SessionID, 1000); err != nil || string(chunk.PCM) != string([]byte{1, 2}) {
		t.Fatalf("read on the new capture = %+v, %v; want the microphone frame", chunk, err)
	}
}

// A playback drain confirms that speech reached the listener. It must wait
// for speech still queued for a slow browser, and fail when the browser
// leaves before that speech was written.
func TestWebRealtimePlaybackDrainWaitsForUnsentSpeech(t *testing.T) {
	// No writer runs, as when the browser has stopped taking data.
	web := newWebRealtimeAudio(false)
	playback := web.Playback()
	id, err := playback.StartPlayback(tts.AudioFormat{SampleRate: 24000, Channels: 1, BitWidth: 16})
	if err != nil {
		t.Fatal(err)
	}
	if err := playback.WritePlayChunk(id, make([]byte, 480), false); err != nil {
		t.Fatal(err)
	}
	waiter := playback.(interface {
		WaitForPlaybackDrain(context.Context) error
	})
	// The speech is 10 ms long, so its play time has long passed.
	short, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()
	if err := waiter.WaitForPlaybackDrain(short); err == nil {
		t.Fatal("the drain completed while speech was still waiting to be written")
	}
	drained := make(chan error, 1)
	go func() { drained <- waiter.WaitForPlaybackDrain(context.Background()) }()
	web.shutdown("") // The browser leaves with the speech unsent.
	select {
	case err := <-drained:
		if err == nil {
			t.Fatal("the drain succeeded although the browser left before the speech was written")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("the drain did not end after the browser left")
	}
	// Closing the endpoint discards the queued speech. A drain that starts
	// only afterwards must still fail.
	web.Close("")
	if err := waiter.WaitForPlaybackDrain(context.Background()); err == nil {
		t.Fatal("a drain after the endpoint closed reported discarded speech as played")
	}

	// Speech submitted only after the endpoint closed is dropped, and a drain
	// must not report it as played either.
	late := newWebRealtimeAudio(false)
	late.Close("")
	latePlayback := late.Playback()
	if err := latePlayback.WritePlayChunk(1, make([]byte, 480), false); err != nil {
		t.Fatal(err)
	}
	if err := latePlayback.(interface {
		WaitForPlaybackDrain(context.Context) error
	}).WaitForPlaybackDrain(context.Background()); err == nil {
		t.Fatal("a drain reported speech submitted after the endpoint closed as played")
	}
}

// A text session, opened for a typed chat request, is not voice mode: the
// Web UI sees idle and cannot stop or mute it, and a browser voice start ends
// it and queues instead of being refused as busy.
func TestTextRealtimeSessionYieldsToBrowserVoice(t *testing.T) {
	s := &Server{}
	s.SetRealtimeVoiceActivation(func() {})
	text := s.ClaimRealtimeVoiceSession(Config{}, RealtimeAudioRouteText)
	if text == nil || text.Route() != RealtimeAudioRouteText {
		t.Fatalf("claimed %+v, want a text session", text)
	}
	if text.Audio().Recording() != nil || text.Audio().Playback() != nil {
		t.Fatal("a text session has an audio backend")
	}
	if status := s.RealtimeVoiceStatus(); status.State != "idle" {
		t.Fatalf("status = %+v, want idle during a text session", status)
	}
	if s.setRealtimeVoiceMuted(boolPtr(true), nil) {
		t.Fatal("a text session accepted a mute")
	}
	s.stopRealtimeVoice()
	if text.Stopped() {
		t.Fatal("the voice End button stopped a text session")
	}

	ctx, _ := dialWebVoice(t, s)
	waitWebVoice(t, ctx, "the browser start to queue", s.RealtimeVoicePending)
	if !text.Stopped() {
		t.Fatal("a browser voice start did not end the text session")
	}
	s.EndRealtimeVoiceSession(text, "")
	if next := s.ClaimRealtimeVoiceSession(Config{}, RealtimeAudioRouteText); next == nil || next.Route() != RealtimeAudioRouteWeb {
		t.Fatalf("claimed %+v, want the browser session", next)
	}
}

// The phone App's session survives a dropped connection: speech produced
// while it is away is held, and a socket that resumes with the token gets
// the formats in use and that speech, while the session keeps running. A
// clean close still ends it, and a stale token is told the session is over.
func TestResumableWebRealtimeVoiceSurvivesDroppedConnection(t *testing.T) {
	s := &Server{}
	s.SetRealtimeVoiceActivation(func() {})
	srv := httptest.NewServer(http.HandlerFunc(s.handleRealtimeVoiceSocket))
	t.Cleanup(srv.Close)
	base := "ws" + strings.TrimPrefix(srv.URL, "http")
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	t.Cleanup(cancel)

	first, _, err := websocket.Dial(ctx, base+"?resumable=1", nil)
	if err != nil {
		t.Fatal(err)
	}
	session := readWebVoiceControl(t, ctx, first)
	token, _ := session["resume_token"].(string)
	if session["type"] != "session" || token == "" {
		t.Fatalf("first message = %v, want the resume token", session)
	}
	waitWebVoice(t, ctx, "the queued start", s.RealtimeVoicePending)
	voice := s.ClaimRealtimeVoiceSession(Config{}, "")
	recording := voice.Audio().Recording()
	if _, err := recording.StartRecording(AudioFormat{SampleRate: 16000, Channels: 1, BitWidth: 16}); err != nil {
		t.Fatal(err)
	}
	playback := voice.Audio().Playback()
	id, err := playback.StartPlayback(tts.AudioFormat{SampleRate: 24000, Channels: 1, BitWidth: 16})
	if err != nil {
		t.Fatal(err)
	}
	readWebVoiceControl(t, ctx, first) // capture_start
	readWebVoiceControl(t, ctx, first) // playback_start
	SetPlaybackPreview(playback, "Before disconnect")
	if preview := readWebVoiceControl(t, ctx, first); preview["text"] != "Before disconnect" {
		t.Fatalf("initial preview = %v", preview)
	}

	// The link drops without a close frame, as a USB re-enumeration does.
	first.CloseRead(ctx)
	_ = first.Close(websocket.StatusAbnormalClosure, "")
	time.Sleep(100 * time.Millisecond)
	if err := playback.WritePlayChunk(id, []byte{7, 8}, false); err != nil {
		t.Fatal(err)
	}
	// Speech held across a format change keeps its own format on resume.
	next, err := playback.StartPlayback(tts.AudioFormat{SampleRate: 16000, Channels: 1, BitWidth: 16})
	if err != nil {
		t.Fatal(err)
	}
	SetPlaybackPreview(playback, "Next response")
	if err := playback.WritePlayChunk(next, []byte{9, 9}, false); err != nil {
		t.Fatal(err)
	}
	select {
	case <-voice.StopRequested():
		t.Fatal("a dropped connection ended a resumable session")
	case <-time.After(100 * time.Millisecond):
	}

	second, _, err := websocket.Dial(ctx, base+"?resume="+token, nil)
	if err != nil {
		t.Fatal(err)
	}
	if got := readWebVoiceControl(t, ctx, second)["type"]; got != "capture_start" {
		t.Fatalf("resumed first message = %v, want capture_start", got)
	}
	playbackRate := func(message map[string]any) any {
		format, _ := message["format"].(map[string]any)
		return format["sample_rate"]
	}
	if got := readWebVoiceControl(t, ctx, second); got["type"] != "playback_start" || playbackRate(got) != float64(24000) {
		t.Fatalf("resumed second message = %v, want playback_start at 24 kHz", got)
	}
	if preview := readWebVoiceControl(t, ctx, second); preview["text"] != "Before disconnect" {
		t.Fatalf("resumed preview did not match the held speech: %v", preview)
	}
	kind, data, err := second.Read(ctx)
	if err != nil || kind != websocket.MessageBinary || string(data) != string([]byte{7, 8}) {
		t.Fatalf("held speech = %v %v, %v", kind, data, err)
	}
	if got := readWebVoiceControl(t, ctx, second); got["type"] != "playback_start" || playbackRate(got) != float64(16000) {
		t.Fatalf("after the first held speech = %v, want playback_start at 16 kHz", got)
	}
	if preview := readWebVoiceControl(t, ctx, second); preview["text"] != "Next response" {
		t.Fatalf("replacement preview = %v", preview)
	}
	if kind, data, err := second.Read(ctx); err != nil || kind != websocket.MessageBinary || string(data) != string([]byte{9, 9}) {
		t.Fatalf("second held speech = %v %v, %v", kind, data, err)
	}
	if err := second.Write(ctx, websocket.MessageBinary, []byte{1, 2}); err != nil {
		t.Fatal(err)
	}
	if chunk, err := recording.ReadRecordChunk(1, 2000); err != nil || string(chunk.PCM) != string([]byte{1, 2}) {
		t.Fatalf("microphone after resume = %+v, %v", chunk, err)
	}

	stale, _, err := websocket.Dial(ctx, base+"?resume=not-the-token", nil)
	if err != nil {
		t.Fatal(err)
	}
	if got := readWebVoiceControl(t, ctx, stale)["type"]; got != "ended" {
		t.Fatalf("stale token got %v, want ended", got)
	}

	_ = second.Close(websocket.StatusNormalClosure, "")
	select {
	case <-voice.StopRequested():
	case <-ctx.Done():
		t.Fatal("a clean close did not end the session")
	}
}

// The microphone opens as soon as the client connects, before the provider
// is ready: what the user says meanwhile reaches the session's first capture,
// in order and ahead of later audio, and a capture in another format starts
// clean instead of mixing rates.
func TestWebRealtimeVoiceKeepsSpeechSentWhileConnecting(t *testing.T) {
	s := &Server{}
	s.SetRealtimeVoiceActivation(func() {})
	ctx, conn := dialWebVoice(t, s)
	start := readWebVoiceControl(t, ctx, conn)
	if format, _ := start["format"].(map[string]any); start["type"] != "capture_start" || format["sample_rate"] != float64(16000) {
		t.Fatalf("first message = %v, want an early 16 kHz capture_start", start)
	}
	// Spoken while the provider connects.
	for _, frame := range [][]byte{{1, 1}, {2, 2}} {
		if err := conn.Write(ctx, websocket.MessageBinary, frame); err != nil {
			t.Fatal(err)
		}
	}
	waitWebVoice(t, ctx, "the queued start", s.RealtimeVoicePending)
	voice := s.ClaimRealtimeVoiceSession(Config{}, "")
	web := voice.Audio().(*webRealtimeAudio)
	waitWebVoice(t, ctx, "the early speech", func() bool {
		web.mu.Lock()
		defer web.mu.Unlock()
		return len(web.preroll) == 2
	})

	recording := voice.Audio().Recording()
	started, err := recording.StartRecording(AudioFormat{SampleRate: 16000, Channels: 1, BitWidth: 16})
	if err != nil {
		t.Fatal(err)
	}
	if started.Preroll != 2*time.Second/16000 {
		t.Fatalf("expected exactly two early samples, got %s", started.Preroll)
	}
	if err := conn.Write(ctx, websocket.MessageBinary, []byte{3, 3}); err != nil {
		t.Fatal(err)
	}
	for _, want := range []byte{1, 2, 3} {
		chunk, err := recording.ReadRecordChunk(1, 2000)
		if err != nil || len(chunk.PCM) != 2 || chunk.PCM[0] != want {
			t.Fatalf("chunk = %+v, %v; want frame %d", chunk, err, want)
		}
	}

	// A capture in another format asks the client again and keeps nothing.
	other := newWebRealtimeAudio(false)
	other.startPreroll()
	other.mu.Lock()
	other.preroll = [][]byte{{9, 9}}
	other.prerollBytes = 2
	other.mu.Unlock()
	id, err := webRealtimeRecording{other}.StartRecording(AudioFormat{SampleRate: 24000, Channels: 1, BitWidth: 16})
	if err != nil {
		t.Fatal(err)
	}
	if chunk, _ := (webRealtimeRecording{other}).ReadRecordChunk(id.SessionID, 10); len(chunk.PCM) != 0 || id.Preroll != 0 {
		t.Fatalf("24 kHz capture got 16 kHz audio %v", chunk.PCM)
	}
	other.mu.Lock()
	last := other.out[len(other.out)-1]
	other.mu.Unlock()
	if !strings.Contains(string(last.data), `"sample_rate":24000`) {
		t.Fatalf("last control = %s, want a 24 kHz capture_start", last.data)
	}
}
