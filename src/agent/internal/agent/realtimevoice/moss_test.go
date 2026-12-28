package realtimevoice

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

func TestMossProviderOpenAndFakePlaybackAck(t *testing.T) {
	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	acks := make(chan map[string]any, 8)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer moss-key" {
			t.Errorf("authorization = %q", r.Header.Get("Authorization"))
		}
		if got := r.URL.Query().Get("model"); got != DefaultMossLiveModel {
			t.Errorf("model query = %q", got)
		}
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			t.Error(err)
			return
		}
		defer conn.Close()

		_, body, err := conn.ReadMessage()
		if err != nil {
			t.Error(err)
			return
		}
		var attach map[string]any
		if err := json.Unmarshal(body, &attach); err != nil || attach["action"] != "attach_session" {
			t.Errorf("first event = %s", body)
			return
		}
		_ = conn.WriteJSON(map[string]any{
			"action": "session_attached",
			"data":   map[string]any{"session_id": "sess-moss-1", "memory_scope": "session", "delegation": "client"},
		})

		_, body, err = conn.ReadMessage()
		if err != nil {
			t.Error(err)
			return
		}
		var update map[string]any
		if err := json.Unmarshal(body, &update); err != nil {
			t.Error(err)
			return
		}
		if update["action"] != "session.update" {
			t.Errorf("second event = %#v", update)
		}
		session, _ := update["session"].(map[string]any)
		if session["instructions"] != "be brief" {
			t.Errorf("instructions = %#v", session["instructions"])
		}
		if _, ok := session["persona"]; ok {
			t.Errorf("persona should be omitted for default, got %#v", session["persona"])
		}
		_ = conn.WriteJSON(map[string]any{"action": "session.updated", "data": map[string]any{"error": ""}})

		_, body, err = conn.ReadMessage()
		if err != nil {
			t.Error(err)
			return
		}
		var mic map[string]any
		if err := json.Unmarshal(body, &mic); err != nil || mic["action"] != "mic_state" || mic["enabled"] != true {
			t.Errorf("mic event = %s", body)
			return
		}

		_ = conn.WriteJSON(map[string]any{
			"action": "input.transcript.done",
			"data":   map[string]any{"text": "你好"},
		})
		_ = conn.WriteJSON(map[string]any{
			"action": "response.audio.context",
			"data":   map[string]any{"chunk_id": "c1", "run_id": "r1", "turn_id": "t1"},
		})
		if err := conn.WriteMessage(websocket.BinaryMessage, []byte{1, 2, 3, 4}); err != nil {
			t.Error(err)
			return
		}
		_ = conn.WriteJSON(map[string]any{
			"action": "response.audio.done",
			"data":   map[string]any{"run_id": "r1", "turn_id": "t1"},
		})
		_ = conn.WriteJSON(map[string]any{
			"action": "output.transcript.done",
			"data":   map[string]any{"text": "你好呀", "run_id": "r1", "turn_id": "t1"},
		})
		_ = conn.WriteJSON(map[string]any{
			"action": "response.ended",
			"data":   map[string]any{"status": "completed", "run_id": "r1", "turn_id": "t1"},
		})

		for {
			typ, body, err := conn.ReadMessage()
			if err != nil {
				return
			}
			if typ == websocket.BinaryMessage {
				continue
			}
			var event map[string]any
			if err := json.Unmarshal(body, &event); err != nil {
				t.Error(err)
				return
			}
			switch event["action"] {
			case "playback.chunk.completed", "playback.completed", "ping":
				acks <- event
			}
		}
	}))
	defer server.Close()

	endpoint := "ws" + strings.TrimPrefix(server.URL, "http") + "/v1/realtime"
	session, err := (MossProvider{Endpoint: endpoint}).Open(context.Background(), SessionConfig{
		APIKey: "moss-key", Instructions: "be brief",
	})
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()

	if session.Info().ID != "sess-moss-1" {
		t.Fatalf("session id = %q", session.Info().ID)
	}
	if session.Info().InputSampleRate != mossInputSampleRate || session.Info().OutputSampleRate != mossOutputSampleRate {
		t.Fatalf("rates = %d/%d", session.Info().InputSampleRate, session.Info().OutputSampleRate)
	}

	if err := session.SendAudio(context.Background(), []byte{9, 9}); err != nil {
		t.Fatal(err)
	}

	deadline := time.After(3 * time.Second)
	var sawAudio, sawUserFinal, sawAssistantFinal, sawDone bool
	for !(sawAudio && sawUserFinal && sawAssistantFinal && sawDone) {
		select {
		case <-deadline:
			t.Fatalf("timeout events audio=%v user=%v asst=%v done=%v", sawAudio, sawUserFinal, sawAssistantFinal, sawDone)
		case event := <-session.Events():
			switch event.Kind {
			case EventAudio:
				if string(event.PCM) != string([]byte{1, 2, 3, 4}) {
					t.Fatalf("pcm = %v", event.PCM)
				}
				sawAudio = true
			case EventTranscriptFinal:
				if event.Role == "user" && event.Text == "你好" {
					sawUserFinal = true
				}
				if event.Role == "assistant" && event.Text == "你好呀" {
					sawAssistantFinal = true
				}
			case EventResponseDone:
				if event.ResponseID != "r1" || event.Status != "completed" {
					t.Fatalf("response done = %#v", event)
				}
				sawDone = true
			}
		case err := <-session.Errors():
			t.Fatalf("session error: %v", err)
		}
	}

	if err := session.(KeepAliveSender).KeepAlive(t.Context()); err != nil {
		t.Fatal(err)
	}
	ping := false
	chunkAck := false
	completedAck := false
	ackDeadline := time.After(3 * time.Second)
	for !(chunkAck && completedAck && ping) {
		select {
		case <-ackDeadline:
			t.Fatalf("timeout acks chunk=%v completed=%v", chunkAck, completedAck)
		case event := <-acks:
			switch event["action"] {
			case "ping":
				ping = true
			case "playback.chunk.completed":
				if event["chunk_id"] != "c1" || event["run_id"] != "r1" || event["turn_id"] != "t1" {
					t.Fatalf("chunk ack = %#v", event)
				}
				chunkAck = true
			case "playback.completed":
				if event["run_id"] != "r1" || event["turn_id"] != "t1" {
					t.Fatalf("completed ack = %#v", event)
				}
				completedAck = true
			}
		}
	}
}

func TestMossTextDelta(t *testing.T) {
	if got := mossTextDelta("", "你好"); got != "你好" {
		t.Fatalf("got %q", got)
	}
	if got := mossTextDelta("你", "你好"); got != "好" {
		t.Fatalf("got %q", got)
	}
	if got := mossTextDelta("abc", "abc"); got != "" {
		t.Fatalf("got %q", got)
	}
}

func TestMossLateContextAfterInterruptDoesNotReack(t *testing.T) {
	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	outbound := make(chan map[string]any, 8)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		_, _, _ = conn.ReadMessage()
		_ = conn.WriteJSON(map[string]any{"action": "session_attached", "data": map[string]any{"session_id": "s-late", "delegation": "client"}})
		_, _, _ = conn.ReadMessage()
		_ = conn.WriteJSON(map[string]any{"action": "session.updated", "data": map[string]any{"error": ""}})
		_, _, _ = conn.ReadMessage()
		_ = conn.WriteJSON(map[string]any{
			"action": "response.interrupted",
			"data":   map[string]any{"run_id": "r-old", "turn_id": "t-old"},
		})
		_ = conn.WriteJSON(map[string]any{
			"action": "response.audio.context",
			"data":   map[string]any{"chunk_id": "late-1", "run_id": "r-old", "turn_id": "t-old"},
		})
		if err := conn.WriteMessage(websocket.BinaryMessage, []byte{9, 9}); err != nil {
			return
		}
		deadline := time.Now().Add(500 * time.Millisecond)
		_ = conn.SetReadDeadline(deadline)
		for time.Now().Before(deadline) {
			typ, body, err := conn.ReadMessage()
			if err != nil {
				return
			}
			if typ == websocket.BinaryMessage {
				continue
			}
			var event map[string]any
			if err := json.Unmarshal(body, &event); err != nil {
				continue
			}
			outbound <- event
		}
	}))
	defer server.Close()

	endpoint := "ws" + strings.TrimPrefix(server.URL, "http") + "/v1/realtime"
	session, err := (MossProvider{Endpoint: endpoint}).Open(context.Background(), SessionConfig{APIKey: "k"})
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()

	deadline := time.After(2 * time.Second)
	for {
		select {
		case <-deadline:
			goto check
		case event := <-session.Events():
			if event.Kind == EventInterruption {
				// drain a bit for late frames
				time.Sleep(200 * time.Millisecond)
				goto check
			}
		}
	}
check:
	for {
		select {
		case event := <-outbound:
			if event["action"] == "playback.chunk.completed" {
				t.Fatalf("late chunk ack after interrupt: %#v", event)
			}
		default:
			return
		}
	}
}

func TestMossInterruptedSendsPlaybackStopped(t *testing.T) {
	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	stopped := make(chan map[string]any, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		_, _, _ = conn.ReadMessage() // attach
		_ = conn.WriteJSON(map[string]any{"action": "session_attached", "data": map[string]any{"session_id": "s-int", "delegation": "client"}})
		_, _, _ = conn.ReadMessage() // update
		_ = conn.WriteJSON(map[string]any{"action": "session.updated", "data": map[string]any{"error": ""}})
		_, _, _ = conn.ReadMessage() // mic
		_ = conn.WriteJSON(map[string]any{
			"action": "response.interrupted",
			"data":   map[string]any{"run_id": "r-int", "turn_id": "t-int", "text": "半句"},
		})
		for {
			typ, body, err := conn.ReadMessage()
			if err != nil {
				return
			}
			if typ == websocket.BinaryMessage {
				continue
			}
			var event map[string]any
			if err := json.Unmarshal(body, &event); err != nil {
				t.Error(err)
				return
			}
			if event["action"] == "playback.stopped" {
				stopped <- event
				return
			}
		}
	}))
	defer server.Close()

	endpoint := "ws" + strings.TrimPrefix(server.URL, "http") + "/v1/realtime"
	session, err := (MossProvider{Endpoint: endpoint}).Open(context.Background(), SessionConfig{APIKey: "k"})
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()

	deadline := time.After(3 * time.Second)
	var sawInterrupt bool
	for !sawInterrupt {
		select {
		case <-deadline:
			t.Fatal("timeout waiting for interruption event")
		case event := <-session.Events():
			if event.Kind == EventInterruption && event.ResponseID == "r-int" {
				sawInterrupt = true
			}
		}
	}
	select {
	case <-deadline:
		t.Fatal("timeout waiting for playback.stopped")
	case event := <-stopped:
		if event["run_id"] != "r-int" || event["turn_id"] != "t-int" {
			t.Fatalf("playback.stopped = %#v", event)
		}
	}
}

func TestBuildMossSessionUpdateOmitsEmptyPersona(t *testing.T) {
	payload := buildMossSessionUpdate(SessionConfig{Instructions: "x", Tools: []Tool{{Name: "shell"}}})
	session := payload["session"].(map[string]any)
	if _, ok := session["persona"]; ok {
		t.Fatalf("unexpected persona: %#v", session)
	}
	if session["instructions"] != "x" {
		t.Fatalf("instructions = %#v", session["instructions"])
	}
	if _, ok := session["tools"]; ok {
		t.Fatalf("unexpected tools: %#v", session["tools"])
	}
}

func TestMossClientDelegationEvents(t *testing.T) {
	s := &mossSession{}
	if events := s.onJSON([]byte(`{"action":"session_attached","data":{"delegation":"none"}}`)); len(events) != 1 || events[0].Kind != EventError {
		t.Fatal("client delegation silently downgraded")
	}
	for _, frame := range []string{
		`{"action":"session.delegation.cancel","delegation_id":"d-1"}`,
		`{"action":"session.delegation.cancelled","data":{"delegation_id":"d-1","reason":"user request"}}`,
	} {
		events := s.onJSON([]byte(frame))
		if len(events) != 1 || events[0].Kind != EventDelegationCancel || events[0].Delegation.ID != "d-1" {
			t.Fatalf("unexpected cancellation: %+v", events)
		}
	}
	if events := s.onJSON([]byte(`{"action":"response.function_call_arguments.done","data":{"name":"shell","call_id":"c1"}}`)); len(events) != 0 {
		t.Fatal("unsolicited foreground call reached the daemon")
	}
}

func TestMossManagedOpenSupportsCommentaryWithoutTools(t *testing.T) {
	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	commentary := make(chan string, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		_, _, _ = conn.ReadMessage() // attach
		_ = conn.WriteJSON(map[string]any{"action": "session_attached", "data": map[string]any{"session_id": "s1", "delegation": "client"}})
		_, _, _ = conn.ReadMessage() // update
		_ = conn.WriteJSON(map[string]any{"action": "session.updated", "data": map[string]any{"error": ""}})
		_, _, _ = conn.ReadMessage() // mic
		var frame map[string]any
		if err := conn.ReadJSON(&frame); err == nil {
			commentary <- digString(frame, "content")
		}
	}))
	defer server.Close()

	endpoint := "ws" + strings.TrimPrefix(server.URL, "http") + "/v1/realtime"
	registry := NewProviderRegistry()
	registry.Register(ProviderMoss, func(c ProviderConfig) Provider {
		return MossProvider{Endpoint: c.Endpoint}
	})
	conversation, err := registry.Open(context.Background(), ProviderMoss, ProviderConfig{Endpoint: endpoint}, SessionConfig{
		APIKey: "k",
	}, DeviceMediaConfig{})
	if err != nil {
		t.Fatal(err)
	}
	defer conversation.Close()
	if conversation.Info().Capabilities.CanSendToolResult || conversation.ToolResultSender != nil {
		t.Fatal("Moss must not advertise foreground tools")
	}
	if _, ok := conversation.NotificationSender.(CommentarySender); !conversation.Info().Capabilities.CanSendNotification || !ok {
		t.Fatal("voice-only Moss session cannot announce updates")
	}
	if conversation.Info().Capabilities.CanSendText || conversation.TextSession != nil {
		t.Fatal("Moss must remain voice-only until text injection exists")
	}
	text := strings.Repeat("提醒", mossMaxCommentaryRunes/2+1)
	if err := conversation.NotificationSender.SendNotification(t.Context(), text); err != nil {
		t.Fatal(err)
	}
	select {
	case got := <-commentary:
		if len([]rune(got)) != mossMaxCommentaryRunes || !strings.HasPrefix(got, "提醒") || !strings.HasSuffix(got, "…") {
			t.Fatalf("unexpected bounded notification: %d runes", len([]rune(got)))
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Moss did not send the long reminder")
	}
}

func TestMossLiveSmokeAgainstAPI(t *testing.T) {
	key := strings.TrimSpace(os.Getenv("MOSS_API_KEY"))
	if key == "" {
		t.Skip("set MOSS_API_KEY to run live Moss smoke")
	}
	wavPath := os.Getenv("MOSS_SMOKE_WAV")
	if wavPath == "" {
		wavPath = "/tmp/moss_live_probe/speech_16k.wav"
	}
	pcm, err := os.ReadFile(wavPath)
	if err != nil {
		t.Skipf("speech wav missing (%s): %v", wavPath, err)
	}
	if len(pcm) > 44 && string(pcm[0:4]) == "RIFF" {
		pcm = pcm[44:]
	}
	ctx, cancel := context.WithTimeout(context.Background(), 55*time.Second)
	defer cancel()
	session, err := (MossProvider{}).Open(ctx, SessionConfig{
		APIKey: key, Instructions: "请用一句很短的中文回答。",
	})
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer session.Close()
	t.Logf("session_id=%s wav=%s", session.Info().ID, filepath.Base(wavPath))

	go func() {
		const frame = 640
		for i := 0; i < len(pcm); i += frame {
			end := i + frame
			if end > len(pcm) {
				end = len(pcm)
			}
			chunk := make([]byte, frame)
			copy(chunk, pcm[i:end])
			_ = session.SendAudio(ctx, chunk)
			time.Sleep(20 * time.Millisecond)
		}
		silence := make([]byte, frame)
		for i := 0; i < 350; i++ {
			select {
			case <-ctx.Done():
				return
			default:
			}
			_ = session.SendAudio(ctx, silence)
			time.Sleep(20 * time.Millisecond)
		}
	}()

	var gotAudio, gotUser, gotDone bool
	deadline := time.After(50 * time.Second)
	for !(gotAudio && gotUser && gotDone) {
		select {
		case <-deadline:
			t.Fatalf("timeout audio=%v user=%v done=%v", gotAudio, gotUser, gotDone)
		case err := <-session.Errors():
			t.Fatalf("session error: %v", err)
		case ev, ok := <-session.Events():
			if !ok {
				t.Fatal("events closed")
			}
			switch ev.Kind {
			case EventAudio:
				gotAudio = true
			case EventTranscriptFinal:
				if ev.Role == "user" {
					gotUser = true
					t.Logf("user=%q", ev.Text)
				} else {
					t.Logf("asst=%q", ev.Text)
				}
			case EventResponseDone, EventResponseCancelled:
				gotDone = true
				t.Logf("done status=%s id=%s", ev.Status, ev.ResponseID)
			case EventError:
				t.Fatalf("event error: %v", ev.Error)
			}
		}
	}
}

func TestTranslateMossErrorEvent(t *testing.T) {
	s := &mossSession{
		label:     "moss live",
		events:    make(chan Event, 4),
		errs:      make(chan error, 1),
		done:      make(chan struct{}),
		writeGate: make(chan struct{}, 1),
		ready:     make(chan struct{}),
		updated:   make(chan struct{}),
	}
	s.writeGate <- struct{}{}
	events := s.onJSON([]byte(`{"action":"error","data":{"type":"error","error":{"code":"memory_scope_requires_user","message":"request could not be accepted"}}}`))
	if len(events) != 1 || events[0].Kind != EventError {
		t.Fatalf("events = %#v", events)
	}
	if events[0].Error == nil || !strings.Contains(events[0].Error.Error(), "memory_scope_requires_user") {
		t.Fatalf("error = %v", events[0].Error)
	}
}
