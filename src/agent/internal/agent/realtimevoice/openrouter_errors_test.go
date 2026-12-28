package realtimevoice

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

// openRouterPeer drives the server half of one session. The handler runs once
// setup is complete, or instead of setup when the test skips it.
func openRouterPeer(t *testing.T, setup bool, handler func(*websocket.Conn)) string {
	t.Helper()
	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			t.Error(err)
			return
		}
		defer conn.Close()
		var first map[string]any
		if err := conn.ReadJSON(&first); err != nil {
			t.Error(err)
			return
		}
		if setup {
			ready := map[string]any{"type": "session.updated", "session": map[string]any{"id": "sess"}}
			if first["type"] == "session.start" {
				ready = map[string]any{"type": "session.started", "session": map[string]any{"id": "sess", "delegation": map[string]any{"type": "client"}}}
			}
			_ = conn.WriteJSON(ready)
		}
		handler(conn)
		for {
			if _, _, err := conn.ReadMessage(); err != nil {
				return
			}
		}
	}))
	t.Cleanup(server.Close)
	return server.URL
}

func openRouterErrorFrame(code, errType, message string) map[string]any {
	return map[string]any{"type": "error", "error": map[string]any{"code": code, "type": errType, "message": message}}
}

func openRouterTestSession(t *testing.T, model string, handler func(*websocket.Conn)) (context.Context, *Conversation) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	t.Cleanup(cancel)
	session, err := DefaultProviderRegistry().Open(ctx, ProviderOpenRouter,
		ProviderConfig{Endpoint: openRouterPeer(t, true, handler)}, SessionConfig{APIKey: "or-key", Model: model}, DeviceMediaConfig{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = session.Close() })
	return ctx, session
}

func nextOpenRouterEvent(ctx context.Context, t *testing.T, session *Conversation) Event {
	t.Helper()
	select {
	case event, ok := <-session.Events():
		if !ok {
			t.Fatal("event stream closed")
		}
		return event
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	return Event{}
}

// OpenRouter keeps the session open after refusing a single client event, so
// the call must go on, including while a response is playing.
func TestOpenRouterNonFatalErrorsKeepSessionOpen(t *testing.T) {
	for _, frame := range []map[string]any{
		openRouterErrorFrame("unsupported_option", "", "field is not supported"),
		openRouterErrorFrame("unpriced_option", "", "field has no price"),
		openRouterErrorFrame("unsupported_event", "", "response.cancel is not supported"),
		openRouterErrorFrame("session_already_configured", "", "already configured"),
		openRouterErrorFrame("invalid_item", "", "bad item"),
		openRouterErrorFrame("input_audio_buffer_commit_empty", "invalid_request_error", "buffer too small"),
	} {
		code := frame["error"].(map[string]any)["code"].(string)
		t.Run(code, func(t *testing.T) {
			ctx, session := openRouterTestSession(t, DefaultOpenRouterRealtimeModel, func(conn *websocket.Conn) {
				_ = conn.WriteJSON(map[string]any{"type": "response.created", "response": map[string]any{"id": "resp"}})
				_ = conn.WriteJSON(frame)
				_ = conn.WriteJSON(map[string]any{"type": "response.done", "response": map[string]any{"id": "resp", "status": "completed"}})
			})
			for _, want := range []EventKind{EventResponseStarted, EventResponseDone} {
				if event := nextOpenRouterEvent(ctx, t, session); event.Kind != want || !strings.HasPrefix(event.ResponseID, "resp-") {
					t.Fatalf("event = %+v, want %s", event, want)
				}
			}
		})
	}
	t.Run("gpt-live", func(t *testing.T) {
		ctx, session := openRouterTestSession(t, "openai/gpt-live-1.2", func(conn *websocket.Conn) {
			_ = conn.WriteJSON(openRouterErrorFrame("unsupported_option", "", "field is not supported"))
			_ = conn.WriteJSON(map[string]any{"type": "session.input_transcript.delta", "delta": "hello", "start_ms": 0, "end_ms": 100})
		})
		for {
			event := nextOpenRouterEvent(ctx, t, session)
			if event.Kind == EventError {
				t.Fatalf("non-fatal error ended the session: %v", event.Error)
			}
			if event.Kind == EventTranscriptDelta {
				return
			}
		}
	})
}

// A requested response can lose a race with the provider's own reply to
// speech. The daemon retries a rejection but ends the session on an error.
func TestOpenRouterActiveResponseConflictIsRejection(t *testing.T) {
	for _, frame := range []map[string]any{
		openRouterErrorFrame("conversation_already_has_active_response", "invalid_request_error", "Conversation already has an active response in progress: automatic."),
		openRouterErrorFrame("", "invalid_request_error", "Cannot create response while another response is in progress."),
	} {
		ctx, session := openRouterTestSession(t, DefaultOpenRouterRealtimeModel, func(conn *websocket.Conn) {
			var create map[string]any
			if err := conn.ReadJSON(&create); err != nil {
				t.Error(err)
				return
			}
			_ = conn.WriteJSON(map[string]any{"type": "response.created", "response": map[string]any{"id": "automatic"}})
			frame["error"].(map[string]any)["event_id"] = create["event_id"]
			_ = conn.WriteJSON(frame)
		})
		if err := session.ResponseContinuer.CreateResponse(ctx); err != nil {
			t.Fatal(err)
		}
		if event := nextOpenRouterEvent(ctx, t, session); event.Kind != EventResponseStarted {
			t.Fatalf("event = %+v, want response start", event)
		}
		if event := nextOpenRouterEvent(ctx, t, session); event.Kind != EventResponseRejected || !strings.HasPrefix(event.ResponseID, "automatic-") || event.Error == nil {
			t.Fatalf("event = %+v, want rejection naming the running response", event)
		}
	}
}

// Qwen refuses a second response.create with neither a code nor a telling
// message. While another reply is requested or running, it is that conflict.
func TestOpenRouterUnexplainedRefusalWhileBusyIsRejection(t *testing.T) {
	ctx, session := openRouterTestSession(t, "qwen/qwen3.8-omni-flash-realtime", func(conn *websocket.Conn) {
		var chat, continuation map[string]any
		if conn.ReadJSON(&chat) != nil || conn.ReadJSON(&continuation) != nil {
			t.Error("missing response.create events")
			return
		}
		refusal := openRouterErrorFrame("", "invalid_request_error", "The provider rejected a client event: see error.code and error.param for the cause.")
		refusal["error"].(map[string]any)["param"] = "response"
		refusal["error"].(map[string]any)["event_id"] = continuation["event_id"]
		_ = conn.WriteJSON(refusal)
		_ = conn.WriteJSON(map[string]any{"type": "response.created", "response": map[string]any{"id": "chat"}})
	})
	for range 2 {
		if err := session.ResponseContinuer.CreateResponse(ctx); err != nil {
			t.Fatal(err)
		}
	}
	for _, want := range []EventKind{EventResponseRejected, EventResponseStarted} {
		if event := nextOpenRouterEvent(ctx, t, session); event.Kind != want {
			t.Fatalf("event = %+v, want %s", event, want)
		}
	}
}

// No response will ever follow a response.create refused for another reason.
// Report it rather than leaving the caller waiting for the watchdog.
func TestOpenRouterRefusedResponseCreateIsError(t *testing.T) {
	ctx, session := openRouterTestSession(t, DefaultOpenRouterRealtimeModel, func(conn *websocket.Conn) {
		var create map[string]any
		if err := conn.ReadJSON(&create); err != nil {
			t.Error(err)
			return
		}
		if create["type"] != "response.create" || create["event_id"] == nil {
			t.Errorf("response.create = %#v, want an event_id", create)
		}
		frame := openRouterErrorFrame("unsupported_option", "", "field is not supported")
		frame["error"].(map[string]any)["event_id"] = create["event_id"]
		_ = conn.WriteJSON(frame)
	})
	if err := session.ResponseContinuer.CreateResponse(ctx); err != nil {
		t.Fatal(err)
	}
	if event := nextOpenRouterEvent(ctx, t, session); event.Kind != EventError {
		t.Fatalf("event = %+v, want error", event)
	}
}

func TestOpenRouterSessionEndings(t *testing.T) {
	for _, tc := range []struct {
		reason    string
		closeCode int
		want      error
	}{
		{"max_session_duration", websocket.CloseNormalClosure, ErrSessionRotated},
		{"reservation_expired", websocket.ClosePolicyViolation, ErrSessionRotated},
		{"server_restart", websocket.CloseServiceRestart, ErrSessionRotated},
		{"idle_timeout", websocket.CloseNormalClosure, ErrSessionIdleTimeout},
	} {
		for _, model := range []string{DefaultOpenRouterRealtimeModel, "openai/gpt-live-1.2"} {
			t.Run(tc.reason+"/frame/"+model, func(t *testing.T) {
				ctx, session := openRouterTestSession(t, model, func(conn *websocket.Conn) {
					_ = conn.WriteJSON(openRouterErrorFrame(tc.reason, "", "session ended"))
				})
				if event := nextOpenRouterEvent(ctx, t, session); event.Kind != EventError || !errors.Is(event.Error, tc.want) {
					t.Fatalf("event = %+v, want %v", event, tc.want)
				}
			})
			// Native protocols may only carry the reason in the close frame.
			t.Run(tc.reason+"/close/"+model, func(t *testing.T) {
				ctx, session := openRouterTestSession(t, model, func(conn *websocket.Conn) {
					_ = conn.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(tc.closeCode, tc.reason), time.Now().Add(time.Second))
				})
				select {
				case err := <-session.Errors():
					if !errors.Is(err, tc.want) {
						t.Fatalf("transport error = %v, want %v", err, tc.want)
					}
				case <-ctx.Done():
					t.Fatal(ctx.Err())
				}
				// A microphone write can observe the close before the reader.
				if err := session.SendAudio(ctx, []byte{1, 2}); !errors.Is(err, tc.want) {
					t.Fatalf("write error = %v, want %v", err, tc.want)
				}
			})
		}
	}
	t.Run("orderly close", func(t *testing.T) {
		ctx, session := openRouterTestSession(t, DefaultOpenRouterRealtimeModel, func(conn *websocket.Conn) {
			_ = conn.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.CloseNormalClosure, "client_closed"), time.Now().Add(time.Second))
		})
		select {
		case err, ok := <-session.Errors():
			if ok {
				t.Fatalf("orderly close reported %v", err)
			}
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	})
}

// The daemon reconnects immediately on ErrSessionRotated. A session that never
// became ready must fail instead, or setup failures would loop.
func TestOpenRouterSetupFailureIsNotRotation(t *testing.T) {
	for _, model := range []string{DefaultOpenRouterRealtimeModel, "openai/gpt-live-1.2"} {
		for _, frame := range []bool{true, false} {
			url := openRouterPeer(t, false, func(conn *websocket.Conn) {
				if frame {
					_ = conn.WriteJSON(openRouterErrorFrame("server_restart", "", "restarting"))
				}
				_ = conn.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.CloseServiceRestart, "server_restart"), time.Now().Add(time.Second))
			})
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			_, err := (OpenRouterProvider{Endpoint: url}).Open(ctx, SessionConfig{APIKey: "or-key", Model: model})
			cancel()
			if err == nil || errors.Is(err, ErrSessionRotated) {
				t.Fatalf("model=%s frame=%t: setup error = %v, want a plain failure", model, frame, err)
			}
		}
	}
}

// The Web UI shows a failed start verbatim, so name the cause and the remedy
// instead of the raw handshake response.
func TestOpenRouterRefusedConnectionIsReadable(t *testing.T) {
	for _, tc := range []struct {
		name, body string
		status     int
		want       []string
	}{
		{"moderation", `{"error":{"message":"Realtime sessions are not moderated, and moderation is required for this provider or for your whole account. Choose a provider that does not require moderation, or use an account without required moderation.","code":403}}`,
			http.StatusForbidden, []string{"content moderation", "guardrails", "another model"}},
		{"other refusal", `{"error":{"message":"Insufficient balance for the spend hold.","code":402}}`,
			http.StatusPaymentRequired, []string{"402", "Insufficient balance for the spend hold."}},
		{"no JSON", `upstream says no`, http.StatusForbidden, []string{"403", "upstream says no"}},
	} {
		for _, model := range []string{DefaultOpenRouterRealtimeModel, "openai/gpt-live-1.2"} {
			t.Run(tc.name+"/"+model, func(t *testing.T) {
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					w.WriteHeader(tc.status)
					_, _ = w.Write([]byte(tc.body))
				}))
				defer server.Close()
				_, err := (OpenRouterProvider{Endpoint: server.URL}).Open(context.Background(), SessionConfig{APIKey: "or-key", Model: model})
				if err == nil {
					t.Fatal("refused connection opened")
				}
				for _, want := range append(tc.want, model) {
					if !strings.Contains(err.Error(), want) {
						t.Errorf("error %q does not mention %q", err, want)
					}
				}
				if strings.Contains(err.Error(), `{"error"`) {
					t.Errorf("error shows raw JSON: %q", err)
				}
				var status interface{ HTTPStatusCode() int }
				if !errors.As(err, &status) || status.HTTPStatusCode() != tc.status {
					t.Errorf("error lost its HTTP status: %v", err)
				}
			})
		}
	}
}

// ElevenLabs restarts item IDs and Gemini restarts response IDs in every
// session. Conversation history keys rows by them, so a repeated ID replaced
// what the user had said in an earlier session.
func TestOpenRouterIDsAreUniqueAcrossSessions(t *testing.T) {
	collect := func() []Event {
		ctx, session := openRouterTestSession(t, "elevenlabs/realtime-v1-max", func(conn *websocket.Conn) {
			for _, frame := range []map[string]any{
				{"type": "input_audio_buffer.committed", "item_id": "msg_000001", "previous_item_id": "msg_000000"},
				{"type": "conversation.item.input_audio_transcription.completed", "item_id": "msg_000001", "transcript": "hi"},
				{"type": "response.created", "response": map[string]any{"id": "resp_1"}},
				{"type": "response.function_call_arguments.done", "item_id": "item_1", "call_id": "call_1", "name": "delegate", "arguments": "{}"},
				{"type": "response.done", "response": map[string]any{"id": "resp_1", "status": "completed"}},
			} {
				_ = conn.WriteJSON(frame)
			}
		})
		var events []Event
		for range 5 {
			events = append(events, nextOpenRouterEvent(ctx, t, session))
		}
		return events
	}
	first, second := collect(), collect()
	if first[0].ItemID == second[0].ItemID || first[0].PreviousItemID == second[0].PreviousItemID || first[2].ResponseID == second[2].ResponseID {
		t.Fatalf("IDs repeat across sessions: %+v / %+v", first, second)
	}
	for _, events := range [][]Event{first, second} {
		if events[0].ItemID == "" || events[0].ItemID != events[1].ItemID {
			t.Errorf("one item has two IDs: %q, %q", events[0].ItemID, events[1].ItemID)
		}
		if id := events[2].ResponseID; id == "" || id != events[3].ResponseID || id != events[4].ResponseID {
			t.Errorf("one response has several IDs: %+v", events[2:])
		}
		// The call ID goes back to the provider with the result.
		if events[3].CallID != "call_1" {
			t.Errorf("call ID = %q, want the provider's", events[3].CallID)
		}
	}
}

// GPT-Realtime setup recovers from a refused transcription option on every
// connection. That refusal must not stand in for how the session later ends.
func TestOpenRouterRecoveredSetupErrorDoesNotHideSessionEnd(t *testing.T) {
	url := openRouterPeer(t, false, func(conn *websocket.Conn) {
		_ = conn.WriteJSON(openRouterErrorFrame("unpriced_option", "invalid_request_error", "transcription is not supported"))
		var retry map[string]any
		if err := conn.ReadJSON(&retry); err != nil {
			t.Error(err)
			return
		}
		_ = conn.WriteJSON(map[string]any{"type": "session.updated", "session": map[string]any{"id": "sess"}})
		_ = conn.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.CloseNormalClosure, "max_session_duration"), time.Now().Add(time.Second))
	})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	session, err := (OpenRouterProvider{Endpoint: url}).Open(ctx, SessionConfig{APIKey: "or-key", Model: DefaultOpenRouterRealtimeModel})
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()
	select {
	case err := <-session.Errors():
		if !errors.Is(err, ErrSessionRotated) {
			t.Fatalf("session end = %v, want %v", err, ErrSessionRotated)
		}
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	if err := session.SendAudio(ctx, []byte{1, 2}); !errors.Is(err, ErrSessionRotated) {
		t.Fatalf("write error = %v, want %v", err, ErrSessionRotated)
	}
}

// ElevenLabs limits the rate of client events and asks for a short backoff.
// The reply is still wanted, so ask once more before giving up.
func TestOpenRouterRateLimitedResponseCreateIsRetriedOnce(t *testing.T) {
	old := openRouterCreateRetryDelay
	openRouterCreateRetryDelay = 10 * time.Millisecond
	t.Cleanup(func() { openRouterCreateRetryDelay = old })
	for _, recovers := range []bool{true, false} {
		ctx, session := openRouterTestSession(t, "elevenlabs/realtime-v1-max", func(conn *websocket.Conn) {
			for attempt := range 2 {
				var create map[string]any
				if err := conn.ReadJSON(&create); err != nil || create["type"] != "response.create" {
					t.Errorf("attempt %d = %#v, %v", attempt, create, err)
					return
				}
				if attempt == 1 && recovers {
					_ = conn.WriteJSON(map[string]any{"type": "response.created", "response": map[string]any{"id": "resp"}})
					return
				}
				refusal := openRouterErrorFrame("rate_limit_exceeded", "invalid_request_error", "retry after a short backoff")
				refusal["error"].(map[string]any)["event_id"] = create["event_id"]
				_ = conn.WriteJSON(refusal)
			}
		})
		if err := session.ResponseContinuer.CreateResponse(ctx); err != nil {
			t.Fatal(err)
		}
		want := EventError
		if recovers {
			want = EventResponseStarted
		}
		if event := nextOpenRouterEvent(ctx, t, session); event.Kind != want {
			t.Fatalf("recovers=%t: event = %+v, want %s", recovers, event, want)
		}
	}
}
