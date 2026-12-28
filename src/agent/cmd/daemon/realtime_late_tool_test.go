package main

import (
	"context"
	"sync"
	"testing"
	"time"

	"aico-agent/internal/agent"
	"aico-agent/internal/agent/realtimevoice"
	streamcontract "aico-agent/internal/stream"
)

// lateToolSession has a voice turn whose tool is still running after the
// response that called it ended. finish delivers the result.
func lateToolSession(t *testing.T) (s *busyTestSession, bridge *realtimeChatBridge, done <-chan error, finish func(failed bool)) {
	t.Helper()
	return lateToolSessionWithInterrupt(t, nil)
}

func lateToolSessionWithInterrupt(t *testing.T, interruptErr *error) (s *busyTestSession, bridge *realtimeChatBridge, done <-chan error, finish func(failed bool)) {
	t.Helper()
	oldStarter := realtimeToolCallStarter
	busyTestSemanticSink = &lockedSemanticSink{}
	t.Cleanup(func() { realtimeToolCallStarter, busyTestSemanticSink = oldStarter, nil })
	calls := make(chan func(bool), 1)
	realtimeToolCallStarter = func(_ context.Context, _ *realtimeDelegations, call realtimevoice.Event, results chan<- realtimeToolResult, _ *sync.WaitGroup) {
		calls <- func(failed bool) { results <- realtimeToolResult{call: call, output: "receipt", isError: failed} }
	}
	s, bridge, done = startBusyTestSessionWithCapabilities(t, 5*time.Second, false, interruptErr, time.Second, realtimevoice.Capabilities{
		EmitsSpeechEvents: true, SpeechStopExpectsResponse: true, ExplicitToolContinuation: true,
	})
	s.events <- realtimevoice.Event{Kind: realtimevoice.EventResponseStarted, ResponseID: "lookup"}
	s.events <- realtimevoice.Event{Kind: realtimevoice.EventToolCall, ResponseID: "lookup", CallID: "tool", Name: "shell", Arguments: "{}"}
	s.events <- realtimevoice.Event{Kind: realtimevoice.EventResponseDone, ResponseID: "lookup", Status: "completed"}
	select {
	case finish = <-calls:
	case <-time.After(2 * time.Second):
		t.Fatal("tool did not start")
	}
	return s, bridge, done, finish
}

func requireToolResult(t *testing.T, s *busyTestSession) {
	t.Helper()
	select {
	case <-s.toolResults:
	case <-time.After(2 * time.Second):
		t.Fatal("tool result not sent")
	}
}

func requireCreate(t *testing.T, s *busyTestSession, done <-chan error) {
	t.Helper()
	select {
	case <-s.created:
	case err := <-done:
		t.Fatalf("session exited: %v", err)
	case <-time.After(2 * time.Second):
		t.Fatal("response not requested")
	}
}

func requireNoCreate(t *testing.T, s *busyTestSession, done <-chan error, why string) {
	t.Helper()
	select {
	case <-s.created:
		t.Fatal("response requested " + why)
	case err := <-done:
		t.Fatalf("session exited: %v", err)
	case <-time.After(150 * time.Millisecond):
	}
}

func speak(s *busyTestSession) {
	s.events <- realtimevoice.Event{Kind: realtimevoice.EventSpeechStarted}
	s.events <- realtimevoice.Event{Kind: realtimevoice.EventSpeechStopped}
}

// The user moved on while a tool ran. Its failure must not cut off the reply
// now playing; the model reports it once that reply is over.
func TestRealtimeLateToolResultWaitsForRunningReply(t *testing.T) {
	s, _, done, finish := lateToolSession(t)
	speak(s)
	s.events <- realtimevoice.Event{Kind: realtimevoice.EventResponseStarted, ResponseID: "joke"}
	waitForSemantic(t, streamcontract.EventResponseStarted, "joke")
	finish(true)
	requireToolResult(t, s)
	requireNoCreate(t, s, done, "over a running reply")
	s.events <- realtimevoice.Event{Kind: realtimevoice.EventTranscriptDelta, Role: "assistant", TextSource: "audio", Text: "punchline", ResponseID: "joke"}
	waitForSemantic(t, streamcontract.EventTextDelta, "joke")
	s.events <- realtimevoice.Event{Kind: realtimevoice.EventResponseDone, ResponseID: "joke", Status: "completed"}
	requireCreate(t, s, done)
	s.events <- realtimevoice.Event{Kind: realtimevoice.EventResponseStarted, ResponseID: "report"}
	s.events <- realtimevoice.Event{Kind: realtimevoice.EventResponseDone, ResponseID: "report", Status: "completed"}
	requireNoCreate(t, s, done, "twice for one tool result")
}

// "Accepted" has nothing left to say once another reply has been heard: the
// task's outcome is announced on its own. Asking anyway made the model delegate
// the same request again or repeat the last report.
func TestRealtimeLateReceiptNeedsNoReply(t *testing.T) {
	for _, chat := range []bool{false, true} {
		s, bridge, done, finish := lateToolSession(t)
		if chat {
			events := busyTestRequest(t, s, bridge, done, "typed")
			finish(false)
			requireToolResult(t, s)
			s.events <- realtimevoice.Event{Kind: realtimevoice.EventResponseStarted, ResponseID: "other"}
			s.events <- realtimevoice.Event{Kind: realtimevoice.EventResponseDone, ResponseID: "other", Status: "completed"}
			requireBusyEvent(t, events, agent.RealtimeChatEventDone)
		} else {
			speak(s)
			s.events <- realtimevoice.Event{Kind: realtimevoice.EventResponseStarted, ResponseID: "other"}
			waitForSemantic(t, streamcontract.EventResponseStarted, "other")
			finish(false)
			requireToolResult(t, s)
			s.events <- realtimevoice.Event{Kind: realtimevoice.EventResponseDone, ResponseID: "other", Status: "completed"}
		}
		requireNoCreate(t, s, done, "for a receipt after another reply")
	}
}

// A result that arrives while the user speaks is part of the conversation the
// provider answers next, so that reply needs no follow-up.
func TestRealtimeLateToolResultJoinsNextReply(t *testing.T) {
	s, _, done, finish := lateToolSession(t)
	s.events <- realtimevoice.Event{Kind: realtimevoice.EventSpeechStarted}
	waitForSemantic(t, streamcontract.EventSpeechStarted, "")
	finish(true)
	requireToolResult(t, s)
	requireNoCreate(t, s, done, "over the user's speech")
	s.events <- realtimevoice.Event{Kind: realtimevoice.EventSpeechStopped}
	s.events <- realtimevoice.Event{Kind: realtimevoice.EventResponseStarted, ResponseID: "answer"}
	s.events <- realtimevoice.Event{Kind: realtimevoice.EventResponseDone, ResponseID: "answer", Status: "completed"}
	requireNoCreate(t, s, done, "after a reply that already had the result")
}

// Noise is not a turn, so no reply follows it and the result needs its own.
func TestRealtimeLateToolResultSurvivesInvalidTurn(t *testing.T) {
	s, _, done, finish := lateToolSession(t)
	s.events <- realtimevoice.Event{Kind: realtimevoice.EventSpeechStarted}
	waitForSemantic(t, streamcontract.EventSpeechStarted, "")
	finish(true)
	requireToolResult(t, s)
	requireNoCreate(t, s, done, "over possible speech")
	s.events <- realtimevoice.Event{Kind: realtimevoice.EventSpeechStopped, Status: "turn_invalid"}
	requireCreate(t, s, done)
}

// A typed message is being answered. A second request would be refused by the
// provider or replace the answer the chat is waiting for.
func TestRealtimeLateToolResultWaitsForRequestedChatReply(t *testing.T) {
	s, bridge, done, finish := lateToolSession(t)
	events := busyTestRequest(t, s, bridge, done, "typed")
	finish(true)
	requireToolResult(t, s)
	requireNoCreate(t, s, done, "while a chat reply was already requested")
	s.events <- realtimevoice.Event{Kind: realtimevoice.EventResponseStarted, ResponseID: "chat"}
	s.events <- realtimevoice.Event{Kind: realtimevoice.EventResponseDone, ResponseID: "chat", Status: "completed"}
	requireBusyEvent(t, events, agent.RealtimeChatEventDone)
	requireCreate(t, s, done)
}

// Transcripts often arrive after the response that answers them. A late one is
// not a new turn and must not hold the tool result back.
func TestRealtimeLateTranscriptDoesNotBlockToolContinuation(t *testing.T) {
	s, _, done, finish := lateToolSession(t)
	s.events <- realtimevoice.Event{Kind: realtimevoice.EventTranscriptFinal, Role: "user", TextSource: "audio", Text: "check the weather", Final: true}
	waitForSemantic(t, streamcontract.EventTranscriptFinal, "")
	finish(false)
	requireToolResult(t, s)
	requireCreate(t, s, done)
}

// A reply that is discarded for an empty turn, or cut off, has not told the user
// about the failure, so the failure still needs its own reply.
func TestRealtimeLateFailureSurvivesUndeliveredReply(t *testing.T) {
	empty := realtimevoice.Event{Kind: realtimevoice.EventTranscriptFinal, Role: "user", TextSource: "audio", Final: true}
	for _, name := range []string{"empty transcript first", "empty transcript during reply", "cut off"} {
		t.Run(name, func(t *testing.T) {
			var interruptErr error
			s, _, done, finish := lateToolSessionWithInterrupt(t, &interruptErr)
			s.events <- realtimevoice.Event{Kind: realtimevoice.EventSpeechStarted}
			waitForSemantic(t, streamcontract.EventSpeechStarted, "")
			finish(true)
			requireToolResult(t, s)
			s.events <- realtimevoice.Event{Kind: realtimevoice.EventSpeechStopped}
			if name == "empty transcript first" {
				s.events <- empty
			}
			s.events <- realtimevoice.Event{Kind: realtimevoice.EventResponseStarted, ResponseID: "undelivered"}
			if name == "empty transcript during reply" {
				s.events <- empty
			}
			// Only the discard can keep the failure due when the provider
			// reports the reply as completed.
			terminal := realtimevoice.Event{Kind: realtimevoice.EventResponseDone, ResponseID: "undelivered", Status: "completed"}
			if name == "cut off" {
				terminal.Kind, terminal.Status = realtimevoice.EventResponseCancelled, "cancelled"
			}
			s.events <- terminal
			requireCreate(t, s, done)
			s.events <- realtimevoice.Event{Kind: realtimevoice.EventResponseStarted, ResponseID: "failure"}
			s.events <- realtimevoice.Event{Kind: realtimevoice.EventResponseDone, ResponseID: "failure", Status: "completed"}
			requireNoCreate(t, s, done, "after the failure was reported")
		})
	}
}

// The reply that reports a failure can itself be cut off, whether it was
// requested at once or after another reply. The failure is then still untold.
func TestRealtimeCutOffFailureReplyIsRequestedAgain(t *testing.T) {
	for _, late := range []bool{false, true} {
		var interruptErr error
		s, _, done, finish := lateToolSessionWithInterrupt(t, &interruptErr)
		if late {
			speak(s)
			s.events <- realtimevoice.Event{Kind: realtimevoice.EventResponseStarted, ResponseID: "other"}
			waitForSemantic(t, streamcontract.EventResponseStarted, "other")
		}
		finish(true)
		requireToolResult(t, s)
		if late {
			s.events <- realtimevoice.Event{Kind: realtimevoice.EventResponseDone, ResponseID: "other", Status: "completed"}
		}
		requireCreate(t, s, done)
		s.events <- realtimevoice.Event{Kind: realtimevoice.EventResponseStarted, ResponseID: "failure"}
		s.events <- realtimevoice.Event{Kind: realtimevoice.EventSpeechStarted}
		s.events <- realtimevoice.Event{Kind: realtimevoice.EventResponseCancelled, ResponseID: "failure", Status: "cancelled"}
		requireNoCreate(t, s, done, "over the user's speech")
		s.events <- realtimevoice.Event{Kind: realtimevoice.EventSpeechStopped, Status: "turn_invalid"}
		requireCreate(t, s, done)
		s.events <- realtimevoice.Event{Kind: realtimevoice.EventResponseStarted, ResponseID: "again"}
		s.events <- realtimevoice.Event{Kind: realtimevoice.EventResponseDone, ResponseID: "again", Status: "completed"}
		requireNoCreate(t, s, done, "after the failure was reported")
	}
}

// A reply can only report failures it knew about when it started. One that
// arrives while it runs still needs a reply of its own.
func TestRealtimeFailureDuringFailureReplyIsReported(t *testing.T) {
	s, _, done, finish := lateToolSession(t)
	s.events <- realtimevoice.Event{Kind: realtimevoice.EventSpeechStarted}
	waitForSemantic(t, streamcontract.EventSpeechStarted, "")
	finish(true)
	requireToolResult(t, s)
	s.events <- realtimevoice.Event{Kind: realtimevoice.EventSpeechStopped}
	// This reply calls another tool. Its continuation reports the first failure.
	s.events <- realtimevoice.Event{Kind: realtimevoice.EventResponseStarted, ResponseID: "second"}
	second := make(chan func(bool), 1)
	realtimeToolCallStarter = func(_ context.Context, _ *realtimeDelegations, call realtimevoice.Event, results chan<- realtimeToolResult, _ *sync.WaitGroup) {
		second <- func(failed bool) { results <- realtimeToolResult{call: call, output: "receipt", isError: failed} }
	}
	s.events <- realtimevoice.Event{Kind: realtimevoice.EventToolCall, ResponseID: "second", CallID: "tool-2", Name: "shell", Arguments: "{}"}
	s.events <- realtimevoice.Event{Kind: realtimevoice.EventResponseDone, ResponseID: "second", Status: "completed"}
	finishSecond := <-second
	speak(s)
	s.events <- realtimevoice.Event{Kind: realtimevoice.EventResponseStarted, ResponseID: "reports-first"}
	waitForSemantic(t, streamcontract.EventResponseStarted, "reports-first")
	finishSecond(true)
	requireToolResult(t, s)
	s.events <- realtimevoice.Event{Kind: realtimevoice.EventResponseDone, ResponseID: "reports-first", Status: "completed"}
	requireCreate(t, s, done)
	s.events <- realtimevoice.Event{Kind: realtimevoice.EventResponseStarted, ResponseID: "reports-second"}
	s.events <- realtimevoice.Event{Kind: realtimevoice.EventResponseDone, ResponseID: "reports-second", Status: "completed"}
	requireNoCreate(t, s, done, "after both failures were reported")
}

// waitForSemantic returns once the session loop has handled an event. Sending
// one only queues it, and the loop may take a tool result first.
func waitForSemantic(t *testing.T, kind streamcontract.EventKind, responseID string) {
	t.Helper()
	sink := busyTestSemanticSink.(*lockedSemanticSink)
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		for _, event := range sink.snapshot() {
			if event.Kind == kind && event.ResponseID == responseID {
				return
			}
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("no %s for response %s", kind, responseID)
}
