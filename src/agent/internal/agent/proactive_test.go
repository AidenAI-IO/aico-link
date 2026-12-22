package agent

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"aico-agent/internal/agent/messages"
	"aico-agent/internal/stream"

	"nhooyr.io/websocket"
)

func TestDeliverProactiveMessageRoutesByAppState(t *testing.T) {
	cases := []struct {
		name         string
		setup        func(*PhoneBridge)
		phoneAnswers bool
		want         string
	}{
		{
			name: "foreground app shows it in chat",
			setup: func(b *PhoneBridge) {
				b.connected = true
				b.platform = "ios"
				b.appState = "active"
			},
			want: ProactiveDeliveryChat,
		},
		{
			name: "background app with a route gets a notification",
			setup: func(b *PhoneBridge) {
				b.platform = "ios"
				b.appState = "background"
				b.pipBridgeEnabled = true
				b.pipBridgeSeen = true
			},
			phoneAnswers: true,
			want:         ProactiveDeliveryNotification,
		},
		{
			name: "background app without a route defers",
			setup: func(b *PhoneBridge) {
				b.platform = "ios"
				b.appState = "background"
			},
			want: ProactiveDeliveryDeferred,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			bridge := newPhoneBridgeForTest()
			defer bridge.queue.Stop()
			bridge.mu.Lock()
			tc.setup(bridge)
			bridge.mu.Unlock()

			runtime := NewRuntimeWithDeps(
				withTestConfigDir(t, Config{Model: ModelConfig{Provider: "fake"}}),
				&testModelResolver{model: &scriptedModel{}},
				NewMemoryManager(""),
				NewBuiltinToolSet(HIDConfig{}, AudioConfig{}, SearchConfig{}, ProxyConfig{}),
				NewSkillIndex(),
			)
			defer runtime.Close()
			runtime.phoneBridge = bridge
			server := newServerForTest(runtime)
			defer server.Close() // Drain conversation writes before t.TempDir cleanup.

			var notified []BridgeCommand
			done := make(chan struct{})
			if tc.phoneAnswers {
				go func() {
					defer close(done)
					for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
						for _, cmd := range bridge.queue.Poll("ios", 10) {
							notified = append(notified, cmd)
							_ = bridge.queue.SubmitResult(BridgeCommandResponse{ID: cmd.ID, Method: cmd.Type, Data: json.RawMessage(`{"notification_id":"n1"}`)})
							return
						}
					}
				}()
			} else {
				close(done)
			}

			cursor := server.semanticEvents.Cursor()
			result, err := server.DeliverProactiveMessage(context.Background(), "  Your package arrived.  ")
			<-done
			if err != nil {
				t.Fatalf("DeliverProactiveMessage() error = %v", err)
			}
			if result.Delivery != tc.want {
				t.Fatalf("delivery = %q (error %q), want %q", result.Delivery, result.Error, tc.want)
			}
			if tc.phoneAnswers {
				var payload map[string]any
				if len(notified) != 1 || json.Unmarshal(notified[0].Payload, &payload) != nil || payload["body"] != "Your package arrived." {
					t.Fatalf("notification commands = %+v, want one carrying the message", notified)
				}
			}

			// The message is in the displayed history as a proactive message,
			// and stays a plain assistant message for the model.
			history := server.webHistorySnapshot()
			last := history[len(history)-1]
			if last.Type != messageTypeProactive || last.Content != "Your package arrived." || last.RequestID != result.Message.RequestID {
				t.Fatalf("last history message = %+v, result = %+v", last, result.Message)
			}
			stored := runtime.contextManager.MessageListDump().Messages
			if tail := stored[len(stored)-1]; tail.Role != messages.MessageRoleAssistant || !tail.Proactive {
				t.Fatalf("stored message = %+v, want proactive assistant", tail)
			}

			replay, _, unsubscribe := server.semanticEvents.Subscribe(&cursor)
			unsubscribe()
			if len(replay.Events) != 1 || replay.Events[0].Kind != stream.EventMessageAppended {
				t.Fatalf("semantic events = %+v, want one message.appended", replay.Events)
			}
		})
	}
}

func TestAppendProactiveMessageWaitsForRunningTask(t *testing.T) {
	runtime := NewRuntimeWithDeps(
		withTestConfigDir(t, Config{Model: ModelConfig{Provider: "fake"}}),
		&testModelResolver{model: &scriptedModel{}},
		NewMemoryManager(""),
		NewBuiltinToolSet(HIDConfig{}, AudioConfig{}, SearchConfig{}, ProxyConfig{}),
		NewSkillIndex(),
	)
	defer runtime.Close()
	unlock, err := runtime.lockRun(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		_, err := runtime.AppendProactiveMessage(context.Background(), "later")
		done <- err
	}()
	select {
	case err := <-done:
		t.Fatalf("AppendProactiveMessage() returned %v while a task held the run lock", err)
	case <-time.After(50 * time.Millisecond):
	}
	unlock()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("AppendProactiveMessage() after the task error = %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("AppendProactiveMessage() did not resume after the task released the run lock")
	}
}

func TestBridgeNotificationErrorSeparatesAppRefusalFromLocalFailures(t *testing.T) {
	var appErr *bridgeAppError
	// Errors the board produced itself, whatever their code, never reached
	// the App.
	for _, code := range []string{CodeBridgeNotConnected, CodeBridgeWriteFailed, CodeBridgeTimeout, CodeCommandMarshalFailed, CodeToolExecutionFailed, CodePermissionDenied} {
		err := bridgeNotificationError(BridgeCommandResponse{ID: "n", Error: NewToolError(code, "local")})
		if err == nil || errors.As(err, &appErr) {
			t.Errorf("local %s: err = %v, want a retryable local failure", code, err)
		}
	}
	// A relay can carry the remote bridge's own transport failure.
	for _, code := range []string{CodeBridgeNotConnected, CodeBridgeConnectionClosed, CodeBridgeTimeout, CodeAppBackgrounded, CodeCanceled, CodeDeadlineExceeded} {
		err := bridgeNotificationError(BridgeCommandResponse{ID: "n", Error: NewToolError(code, "remote"), fromApp: true})
		if err == nil || errors.As(err, &appErr) {
			t.Errorf("relayed %s: err = %v, want a retryable failure", code, err)
		}
	}
	for _, code := range []string{CodePermissionDenied, CodeToolExecutionFailed} {
		if err := bridgeNotificationError(BridgeCommandResponse{ID: "n", Error: NewToolError(code, "refused"), fromApp: true}); !errors.As(err, &appErr) {
			t.Errorf("App %s: err = %v, want an App refusal", code, err)
		}
	}
	if err := bridgeNotificationError(BridgeCommandResponse{ID: "n", fromApp: true}); err != nil {
		t.Errorf("success: err = %v", err)
	}
}

func TestNotificationRefusalFromTheAppIsRecognized(t *testing.T) {
	bridge := newPhoneBridgeForTest()
	defer bridge.queue.Stop()
	server := httptest.NewServer(http.HandlerFunc(bridge.HandleWebSocket))
	defer server.Close()
	appConn, _, err := websocket.Dial(context.Background(), "ws"+strings.TrimPrefix(server.URL, "http")+"?platform=ios&phone_id=p1", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer appConn.Close(websocket.StatusNormalClosure, "")
	go func() {
		_, data, err := appConn.Read(context.Background())
		if err != nil {
			return
		}
		var cmd BridgeCommand
		_ = json.Unmarshal(data, &cmd)
		reply, _ := json.Marshal(BridgeCommandResponse{ID: cmd.ID, Error: NewToolError(CodePermissionDenied, "notifications off")})
		_ = appConn.Write(context.Background(), websocket.MessageText, reply)
	}()
	deadline := time.Now().Add(2 * time.Second)
	for !bridge.getStatus().Connected && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	resp, err := bridge.SendCommand(context.Background(), BridgeCommand{ID: "n1", Type: "notification_send", TimeoutMs: 2000})
	if err != nil {
		t.Fatal(err)
	}
	var appErr *bridgeAppError
	if err := bridgeNotificationError(resp); !errors.As(err, &appErr) {
		t.Fatalf("err = %v, want the App refusal", err)
	}
}

func TestUndecodableRelayedNotificationResponseIsNotAnAppRefusal(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close(websocket.StatusNormalClosure, "")
		if _, _, err := conn.Read(r.Context()); err != nil {
			return
		}
		_ = conn.Write(r.Context(), websocket.MessageText, []byte("not json"))
	}))
	defer server.Close()
	proxy := NewPhoneBridgeProxy(server.URL, "", nil)
	defer proxy.queue.Stop()
	resp, err := proxy.SendCommand(context.Background(), BridgeCommand{ID: "n1", Type: "notification_send", TimeoutMs: 2000})
	if err != nil {
		t.Fatal(err)
	}
	if resp.Error == nil {
		t.Fatalf("resp = %+v, want a decode failure", resp)
	}
	var appErr *bridgeAppError
	if err := bridgeNotificationError(resp); err == nil || errors.As(err, &appErr) {
		t.Fatalf("err = %v, want a retryable local failure", err)
	}
}
