package realtimevoice

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

func TestStepFunProviderNormalizesRealtimeSession(t *testing.T) {
	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer step-key" {
			t.Errorf("authorization = %q", r.Header.Get("Authorization"))
		}
		if got := r.URL.Query().Get("model"); got != DefaultStepFunRealtimeModel {
			t.Errorf("model query = %q", got)
		}
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			t.Error(err)
			return
		}
		defer conn.Close()
		write := func(v any) {
			if err := conn.WriteJSON(v); err != nil {
				t.Error(err)
			}
		}
		write(map[string]any{"type": "session.created", "session": map[string]any{"id": "sess_step"}})
		_, body, err := conn.ReadMessage()
		if err != nil {
			t.Error(err)
			return
		}
		var update map[string]any
		if err := json.Unmarshal(body, &update); err != nil {
			t.Error(err)
			return
		}
		if update["type"] != "session.update" {
			t.Errorf("first client event = %#v", update)
		}
		session, _ := update["session"].(map[string]any)
		if session["voice"] != DefaultStepFunRealtimeVoice {
			t.Errorf("session voice = %#v", session["voice"])
		}
		if session["input_audio_format"] != "pcm16" || session["output_audio_format"] != "pcm16" {
			t.Errorf("audio formats = %#v", session)
		}
		turn, _ := session["turn_detection"].(map[string]any)
		if turn["type"] != "server_vad" {
			t.Errorf("turn_detection = %#v", turn)
		}
		tools, _ := session["tools"].([]any)
		if len(tools) != 1 {
			t.Fatalf("tools = %#v", session["tools"])
		}
		tool, _ := tools[0].(map[string]any)
		fn, _ := tool["function"].(map[string]any)
		if tool["type"] != "function" || fn["name"] != "delegate" {
			t.Errorf("nested tool = %#v", tool)
		}
		write(map[string]any{"type": "session.updated", "session": map[string]any{"id": "sess_step"}})

		for {
			typ, body, err := conn.ReadMessage()
			if err != nil {
				return
			}
			if typ != websocket.TextMessage {
				continue
			}
			var event map[string]any
			if err := json.Unmarshal(body, &event); err != nil {
				t.Error(err)
				return
			}
			switch event["type"] {
			case "input_audio_buffer.append":
				if _, ok := event["audio"].(string); !ok {
					t.Errorf("audio event = %#v", event)
				}
			case "response.cancel":
				write(map[string]any{"type": "response.done", "response": map[string]any{"id": "resp_1", "status": "cancelled"}})
			case "conversation.item.create":
				write(map[string]any{"type": "response.created", "response": map[string]any{"id": "resp_tool"}})
				write(map[string]any{"type": "response.function_call_arguments.done", "call_id": "call_1", "name": "delegate", "arguments": `{"objective":"open WeChat"}`})
				write(map[string]any{"type": "response.audio.delta", "delta": base64.StdEncoding.EncodeToString([]byte{1, 2, 3})})
			case "response.create":
				write(map[string]any{"type": "response.audio_transcript.done", "transcript": "done"})
			}
		}
	}))
	defer server.Close()

	endpoint := "ws" + strings.TrimPrefix(server.URL, "http") + "/v1/realtime"
	session, err := (StepFunProvider{Endpoint: endpoint}).Open(context.Background(), SessionConfig{
		APIKey: "step-key", Instructions: "be concise",
		Tools: []Tool{{Name: "delegate", Parameters: json.RawMessage(`{"type":"object"}`)}},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()
	if got := session.Info(); got.ID != "sess_step" || got.InputSampleRate != 24000 || got.OutputSampleRate != 24000 {
		t.Fatalf("session info = %+v", got)
	}
	if !session.Info().Capabilities.ExplicitToolContinuation || !session.Info().Capabilities.SpeechStopExpectsResponse {
		t.Fatalf("capabilities = %+v", session.Info().Capabilities)
	}
	if err := session.SendAudio(context.Background(), []byte{1, 2}); err != nil {
		t.Fatal(err)
	}
	if err := session.(ResponseInterrupter).Interrupt(context.Background(), ResponseInterruption{}); err != nil {
		t.Fatal(err)
	}
	if err := session.(ToolResultSender).SendToolResult(context.Background(), "call_1", `{"ok":true}`); err != nil {
		t.Fatal(err)
	}
	if err := session.(TextSession).CreateResponse(context.Background()); err != nil {
		t.Fatal(err)
	}

	want := []EventKind{EventResponseCancelled, EventResponseStarted, EventToolCall, EventAudio, EventTranscriptFinal}
	for _, kind := range want {
		select {
		case event := <-session.Events():
			if event.Kind != kind {
				t.Fatalf("event kind = %s, want %s (%+v)", event.Kind, kind, event)
			}
			if kind == EventToolCall || kind == EventAudio {
				if event.ResponseID != "resp_tool" {
					t.Fatalf("%s response id = %q, want resp_tool", kind, event.ResponseID)
				}
			}
		case <-time.After(2 * time.Second):
			t.Fatalf("timed out waiting for %s", kind)
		}
	}
}

func TestTranslateStepFunFunctionCallWithoutResponseID(t *testing.T) {
	event, ok := translateStepFunEvent([]byte(`{"type":"response.function_call_arguments.done","call_id":"call_1","name":"delegate","arguments":"{\"objective\":\"open WeChat\"}"}`))
	if !ok || event.Kind != EventToolCall || event.CallID != "call_1" || event.Name != "delegate" {
		t.Fatalf("event=%+v ok=%t", event, ok)
	}
}

func TestStepFunSessionFillsMissingResponseID(t *testing.T) {
	s := &stepFunSession{}
	started, ok := s.translate([]byte(`{"type":"response.created","response":{"id":"resp_1"}}`))
	if !ok || started.Kind != EventResponseStarted || started.ResponseID != "resp_1" {
		t.Fatalf("started = %+v ok=%t", started, ok)
	}
	call, ok := s.translate([]byte(`{"type":"response.function_call_arguments.done","call_id":"call_1","name":"delegate","arguments":"{}"}`))
	if !ok || call.Kind != EventToolCall || call.ResponseID != "resp_1" {
		t.Fatalf("tool call = %+v ok=%t", call, ok)
	}
	done, ok := s.translate([]byte(`{"type":"response.done","response":{"id":"resp_1","status":"completed"}}`))
	if !ok || done.Kind != EventResponseDone || done.ResponseID != "resp_1" {
		t.Fatalf("done = %+v ok=%t", done, ok)
	}
}

func TestStepFunProviderRequiresAPIKey(t *testing.T) {
	if _, err := (StepFunProvider{}).Open(context.Background(), SessionConfig{}); err == nil {
		t.Fatal("expected missing API key error")
	}
}

func TestStepFunProviderRejectsTextOutputOnly(t *testing.T) {
	_, err := (StepFunProvider{}).Open(context.Background(), SessionConfig{APIKey: "step-key", TextOutputOnly: true})
	if !errors.Is(err, ErrUnsupportedCapability) {
		t.Fatalf("text-only open error = %v, want %v", err, ErrUnsupportedCapability)
	}
}

func TestStepFunIdleCancelErrorDoesNotEndSession(t *testing.T) {
	event, ok := translateStepFunEvent([]byte(`{"type":"error","error":{"type":"invalid_request_error","message":"no ongoing response to cancel"}}`))
	if !ok || event.Kind != EventResponseCancelled || event.Error != nil {
		t.Fatalf("idle cancel error = %+v ok=%t", event, ok)
	}
	idle := &stepFunSession{}
	if dropped, emitted := idle.translate([]byte(`{"type":"error","error":{"type":"invalid_request_error","message":"no ongoing response to cancel"}}`)); emitted {
		t.Fatalf("idle cancel with no active response = %+v, want suppressed", dropped)
	}
	active := &stepFunSession{responseID: "resp_1"}
	acked, emitted := active.translate([]byte(`{"type":"error","error":{"type":"invalid_request_error","message":"no ongoing response to cancel"}}`))
	if !emitted || acked.Kind != EventResponseCancelled || acked.ResponseID != "resp_1" {
		t.Fatalf("idle cancel with tracked response = %+v emitted=%t", acked, emitted)
	}
	other, ok := translateStepFunEvent([]byte(`{"type":"error","error":{"type":"invalid_request_error","message":"Incomplete audio content"}}`))
	if !ok || other.Kind != EventError || other.Error == nil {
		t.Fatalf("unrelated error = %+v ok=%t", other, ok)
	}

	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			t.Error(err)
			return
		}
		defer conn.Close()
		if err := conn.WriteJSON(map[string]any{"type": "session.created", "session": map[string]any{"id": "sess_step"}}); err != nil {
			t.Error(err)
			return
		}
		if _, _, err := conn.ReadMessage(); err != nil {
			t.Error(err)
			return
		}
		if err := conn.WriteJSON(map[string]any{"type": "session.updated", "session": map[string]any{"id": "sess_step"}}); err != nil {
			t.Error(err)
			return
		}
		for {
			_, body, err := conn.ReadMessage()
			if err != nil {
				return
			}
			var incoming map[string]any
			if err := json.Unmarshal(body, &incoming); err != nil {
				t.Error(err)
				return
			}
			switch incoming["type"] {
			case "response.cancel":
				if err := conn.WriteJSON(map[string]any{
					"type":  "error",
					"error": map[string]any{"type": "invalid_request_error", "message": "no ongoing response to cancel"},
				}); err != nil {
					t.Error(err)
					return
				}
			case "input_audio_buffer.append":
				if err := conn.WriteJSON(map[string]any{"type": "input_audio_buffer.speech_started", "item_id": "item_1"}); err != nil {
					t.Error(err)
					return
				}
			}
		}
	}))
	defer server.Close()

	endpoint := "ws" + strings.TrimPrefix(server.URL, "http") + "/v1/realtime"
	session, err := (StepFunProvider{Endpoint: endpoint}).Open(context.Background(), SessionConfig{APIKey: "step-key"})
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()
	if err := session.(ResponseInterrupter).Interrupt(context.Background(), ResponseInterruption{}); err != nil {
		t.Fatal(err)
	}
	if err := session.SendAudio(context.Background(), []byte{1, 2}); err != nil {
		t.Fatal(err)
	}
	select {
	case event := <-session.Events():
		if event.Kind != EventSpeechStarted {
			t.Fatalf("follow-up event = %+v, want %s", event, EventSpeechStarted)
		}
	case err := <-session.Errors():
		t.Fatalf("session ended after idle cancel: %v", err)
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for the session to stay usable")
	}
}

func TestStepFunReplayUsesAssistantInputText(t *testing.T) {
	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	got := make(chan map[string]any, 2)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			t.Error(err)
			return
		}
		defer conn.Close()
		if err := conn.WriteJSON(map[string]any{"type": "session.created", "session": map[string]any{"id": "sess_step"}}); err != nil {
			t.Error(err)
			return
		}
		if _, _, err := conn.ReadMessage(); err != nil {
			t.Error(err)
			return
		}
		if err := conn.WriteJSON(map[string]any{"type": "session.updated", "session": map[string]any{"id": "sess_step"}}); err != nil {
			t.Error(err)
			return
		}
		for {
			_, body, err := conn.ReadMessage()
			if err != nil {
				return
			}
			var event map[string]any
			if err := json.Unmarshal(body, &event); err != nil {
				t.Error(err)
				return
			}
			if event["type"] == "conversation.item.create" {
				got <- event
			}
		}
	}))
	defer server.Close()

	endpoint := "ws" + strings.TrimPrefix(server.URL, "http") + "/v1/realtime"
	session, err := (StepFunProvider{Endpoint: endpoint}).Open(context.Background(), SessionConfig{APIKey: "step-key"})
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()
	replayer, ok := session.(ContextReplayer)
	if !ok {
		t.Fatal("StepFun session does not support history replay")
	}
	if err := replayer.ReplayContext(context.Background(), []ContextItem{
		{Type: "message", Role: "user", Content: "which flight?"},
		{Type: "message", Role: "assistant", Content: "the morning flight"},
	}); err != nil {
		t.Fatal(err)
	}
	for _, want := range []struct {
		role, contentType, text string
	}{
		{"user", "input_text", "which flight?"},
		{"assistant", "input_text", "the morning flight"},
	} {
		select {
		case event := <-got:
			item, _ := event["item"].(map[string]any)
			content, _ := item["content"].([]any)
			if item["role"] != want.role || len(content) != 1 {
				t.Fatalf("replay item = %#v", item)
			}
			part, _ := content[0].(map[string]any)
			if part["type"] != want.contentType || part["text"] != want.text {
				t.Fatalf("replay content = %#v, want %s %q", part, want.contentType, want.text)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for replayed conversation item")
		}
	}
}
