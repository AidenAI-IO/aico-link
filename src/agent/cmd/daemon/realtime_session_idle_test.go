package main

import (
	"context"
	"errors"
	"fmt"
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
		time.Sleep(realtimeClientTurnEndpointSilence + realtimeResponseIdleTimeout + time.Second)
		chat := busyTestRequest(t, s, bridge, done, "still-listening")
		s.events <- realtimevoice.Event{Kind: realtimevoice.EventResponseDone, Status: "completed"}
		requireBusyEvent(t, chat, agent.RealtimeChatEventDone)
		// The real reply starts a fresh idle window. Do not synthesize
		// another turn to keep the provider alive.
		select {
		case err := <-done:
			t.Fatalf("premature session end: %v", err)
		case <-time.After(realtimeGUIRefreshAfter - time.Second):
		}
		select {
		case err := <-done:
			if !errors.Is(err, realtimevoice.ErrSessionRotated) || shouldFailQueuedRealtimeChat(err) {
				t.Fatalf("idle session did not hand over: %v", err)
			}
		case <-time.After(2*time.Minute - realtimeGUIRefreshAfter):
			t.Fatal("session not renewed before provider idle cutoff")
		}
		if len(s.created) != 0 || s.countTexts("") != 1 {
			t.Fatal("refresh injected a synthetic turn")
		}
	})
}

func TestUserAgentGUIWorkerDoesNotMaskStalledChat(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		startIdleTestWorker(t, agenttask.KindGUI)
		s, bridge, done := watchdogSession().start(t, realtimeResponseIdleTimeout)
		time.Sleep(realtimeGUIRefreshAfter - time.Second)
		events := busyTestRequest(t, s, bridge, done, "stalled")
		// The refresh check must not interrupt this request or extend it.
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
				s, _, done := watchdogSession().start(t, time.Second)
				if tc.kind == agenttask.KindBackground {
					time.Sleep(2 * time.Minute)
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
