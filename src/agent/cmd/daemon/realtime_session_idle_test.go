package main

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"aico-agent/internal/agent"
	"aico-agent/internal/agent/realtimevoice"
	"aico-agent/internal/agenttask"
)

// A provider idle close must stay announceable and reach the voice layer as an
// idle timeout rather than a generic service outage. Both shapes below were
// observed on hardware: a bare error frame and a 1007 close frame.
func TestRealtimeIdleCloseAnnouncesIdleTimeout(t *testing.T) {
	const reason = "Your session was closed because no response was generated for 180 seconds."
	cases := map[string]error{
		"error frame": fmt.Errorf("%w: %s", realtimevoice.ErrSessionIdleTimeout, reason),
		"1007 close frame": fmt.Errorf("%w: websocket: close 1007 (invalid payload data): %s",
			realtimevoice.ErrSessionIdleTimeout, reason),
	}
	for name, providerErr := range cases {
		t.Run(name, func(t *testing.T) {
			sessionErr := markRealtimeProviderFailure(providerErr)
			if !shouldAnnounceRealtimeSessionFailure(sessionErr) {
				t.Fatal("idle close must be announced; the failed session cannot voice its own error")
			}
			failure := agent.TurnFailureFromError(sessionErr)
			if failure == nil {
				t.Fatal("TurnFailureFromError returned nil for an idle close")
			}
			if failure.Code != agent.TurnFailureSessionIdle {
				t.Errorf("Code = %q, want %q", failure.Code, agent.TurnFailureSessionIdle)
			}
		})
	}
}

// Rotation keeps its existing reconnect handling and must not be reclassified.
func TestRealtimeRotationIsNotIdleTimeout(t *testing.T) {
	rotated := fmt.Errorf("%w: gemini live ends this session in 50s", realtimevoice.ErrSessionRotated)
	failure := agent.TurnFailureFromError(rotated)
	if failure != nil && failure.Code == agent.TurnFailureSessionIdle {
		t.Error("session rotation must not be classified as an idle timeout")
	}
}

func startIdleTestWorker(t *testing.T, kind agenttask.Kind) {
	t.Helper()
	started := make(chan struct{})
	tasks := agenttask.NewManager(userAgentRunnerFunc(func(ctx context.Context, _ string) (string, error) {
		close(started)
		<-ctx.Done()
		return "", ctx.Err()
	}))
	busyTestTasks = tasks
	t.Cleanup(func() {
		busyTestTasks = nil
		tasks.Close()
	})
	if _, err := tasks.CreateKind(kind, "keep working"); err != nil {
		t.Fatal(err)
	}
	<-started
}

func TestUserAgentGUIWorkerKeepsIdleConversation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		startIdleTestWorker(t, agenttask.KindGUI)
		setup := watchdogSession()
		setup.capabilities.EmitsSpeechEvents = false
		setup.audio.pcm = make(chan []byte)
		s, bridge, done := setup.start(t, realtimeResponseIdleTimeout)
		// A local energy spike with no provider transcript used to leave
		// input_pending=true until the watchdog killed this session.
		setup.audio.pcm <- loudPCMFrame()
		time.Sleep(realtimeClientTurnEndpointSilence + time.Second)
		setup.audio.pcm <- make([]byte, 320)
		time.Sleep(realtimeResponseIdleTimeout + time.Second)
		chat := busyTestRequest(t, s, bridge, done, "still-listening")
		s.events <- realtimevoice.Event{Kind: realtimevoice.EventResponseDone, Status: "completed"}
		requireBusyEvent(t, chat, agent.RealtimeChatEventDone)
		// No PCM arrives during a capture gap or a text-only session. Keep
		// this same connection through multiple provider idle windows.
		before := s.keepAlives.Load()
		time.Sleep(realtimeGUIKeepAlive - time.Second)
		if s.keepAlives.Load() != before {
			t.Fatal("reply did not postpone idle input")
		}
		for range 4 {
			time.Sleep(time.Minute)
			if current := s.keepAlives.Load(); current <= before {
				t.Fatal("missing idle input")
			} else {
				before = current
			}
		}
		select {
		case err := <-done:
			t.Fatalf("idle session disconnected: %v", err)
		default:
		}
		if len(s.created) != 0 || s.countTexts("") != 1 {
			t.Fatal("keepalive injected a synthetic turn")
		}
	})
}

func TestUserAgentGUIWorkerKeepsStreamingMicrophone(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		startIdleTestWorker(t, agenttask.KindGUI)
		s, bridge, done := watchdogSession().start(t, realtimeResponseIdleTimeout)
		time.Sleep(3 * time.Minute)
		if s.keepAlives.Load() != 0 {
			t.Fatal("sent redundant keepalive during continuous PCM")
		}
		chat := busyTestRequest(t, s, bridge, done, "still-active")
		s.errs <- realtimevoice.ErrSessionIdleTimeout
		if err := <-done; !errors.Is(err, realtimevoice.ErrSessionRotated) || !errors.Is(err, realtimevoice.ErrSessionIdleTimeout) {
			t.Fatalf("idle close lost cause: %v", err)
		}
		if event := <-chat; event.Type != agent.RealtimeChatEventError || !strings.Contains(event.Error, "interrupted") || bridge.handoff != nil {
			t.Fatalf("sent chat was not interrupted exactly once: %+v", event)
		}
	})
}

func TestUserAgentGUIWorkerCarriesUnsentChatAcrossIdleClose(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		startIdleTestWorker(t, agenttask.KindGUI)
		setup := watchdogSession()
		setup.capabilities = realtimevoice.Capabilities{ServerAuthoritativeTurnDetection: true}
		setup.audio.pcm = make(chan []byte)
		s, bridge, done := setup.start(t, realtimeResponseIdleTimeout)
		setup.audio.pcm <- loudPCMFrame()
		synctest.Wait()
		chat, err := bridge.Handle(t.Context(), agent.RealtimeChatRequest{RequestID: "waiting", Message: "queued"})
		if err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		if len(bridge.commands) != 0 || s.countTexts("") != 0 {
			t.Fatal("chat was not parked behind speech")
		}
		// A microphone write can observe the close before the reader event.
		s.audioErr = realtimevoice.ErrSessionIdleTimeout
		setup.audio.pcm <- loudPCMFrame()
		if err := <-done; !errors.Is(err, realtimevoice.ErrSessionRotated) {
			t.Fatalf("write did not trigger idle recovery: %v", err)
		}
		next, _, _ := watchdogSession().start(t, realtimeResponseIdleTimeout, bridge)
		synctest.Wait()
		if next.countTexts("queued") != 1 || bridge.handoff != nil {
			t.Fatal("replacement session did not take the unsent chat")
		}
		next.events <- realtimevoice.Event{Kind: realtimevoice.EventResponseDone, Status: "completed"}
		requireBusyEvent(t, chat, agent.RealtimeChatEventDone)
	})
}

func TestUserAgentGUIWorkerDoesNotMaskStalledChat(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		startIdleTestWorker(t, agenttask.KindGUI)
		s, bridge, done := watchdogSession().start(t, realtimeResponseIdleTimeout)
		time.Sleep(realtimeGUIKeepAlive - time.Second)
		events := busyTestRequest(t, s, bridge, done, "stalled")
		// The keepalive check must not interrupt this request or extend it.
		time.Sleep(realtimeResponseIdleTimeout)
		requireBusyTimeout(t, events)
	})
}

func TestUserAgentWorkerSessionErrors(t *testing.T) {
	transportFailure := errors.New("transport failed")
	for _, tc := range []struct {
		name   string
		kind   agenttask.Kind
		err    error
		inBand bool
		want   error
	}{
		{"idle frame", agenttask.KindGUI, realtimevoice.ErrSessionIdleTimeout, true, realtimevoice.ErrSessionRotated},
		{"idle close", agenttask.KindGUI, realtimevoice.ErrSessionIdleTimeout, false, realtimevoice.ErrSessionRotated},
		{"background only", agenttask.KindBackground, realtimevoice.ErrSessionIdleTimeout, false, realtimevoice.ErrSessionIdleTimeout},
		{"transport failure", agenttask.KindGUI, transportFailure, false, transportFailure},
		{"provider rotation", agenttask.KindBackground, realtimevoice.ErrSessionRotated, false, realtimevoice.ErrSessionRotated},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				startIdleTestWorker(t, tc.kind)
				setup := watchdogSession()
				setup.audio.pcm = make(chan []byte)
				s, _, done := setup.start(t, time.Second)
				if tc.kind == agenttask.KindBackground {
					time.Sleep(2 * time.Minute)
					if s.keepAlives.Load() != 0 {
						t.Fatal("background Worker triggered keepalive")
					}
				}
				if tc.inBand {
					s.events <- realtimevoice.Event{Kind: realtimevoice.EventError, Error: tc.err}
				} else {
					s.errs <- fmt.Errorf("read: %w", tc.err)
				}
				select {
				case err := <-done:
					if !errors.Is(err, tc.want) || (tc.want != realtimevoice.ErrSessionRotated && !shouldAnnounceRealtimeSessionFailure(err)) {
						t.Fatalf("session ended with %v, want %v", err, tc.want)
					}
				case <-time.After(time.Second):
					t.Fatal("session failed to exit")
				}
			})
		})
	}
}
