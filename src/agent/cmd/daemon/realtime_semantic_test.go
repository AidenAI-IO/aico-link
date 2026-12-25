package main

import (
	"context"
	"testing"

	"aico-agent/internal/agent/realtimevoice"
	streamcontract "aico-agent/internal/stream"
)

type recordingRealtimeSemanticSink struct {
	events []streamcontract.Event
}

func (s *recordingRealtimeSemanticSink) Emit(_ context.Context, event streamcontract.Event) error {
	s.events = append(s.events, event)
	return nil
}

func TestRealtimeSemanticEmitterBridgesAcceptedEventsAndDropsStaleOutput(t *testing.T) {
	sink := &recordingRealtimeSemanticSink{}
	emitter := newRealtimeSemanticEmitter(sink)
	emitter.beginResponse("response-1")
	emitter.emit(realtimevoice.Event{
		Kind:       realtimevoice.EventTranscriptDelta,
		Role:       "assistant",
		ResponseID: "response-1",
		Text:       "hello",
	})
	emitter.invalidateOutput()
	emitter.emit(realtimevoice.Event{
		Kind:       realtimevoice.EventTranscriptDelta,
		Role:       "assistant",
		ResponseID: "response-1",
		Text:       " late",
	})

	if len(sink.events) != 1 {
		t.Fatalf("semantic events = %d, want one accepted event", len(sink.events))
	}
	event := sink.events[0]
	if event.Kind != streamcontract.EventTextDelta || event.ResponseID != "response-1" {
		t.Fatalf("unexpected bridged event: %#v", event)
	}
	if event.OutputEpoch != 1 {
		t.Fatalf("output epoch = %d, want 1", event.OutputEpoch)
	}
}

func TestRealtimeSemanticEmitterKeepsPCMOffSemanticPath(t *testing.T) {
	sink := &recordingRealtimeSemanticSink{}
	emitter := newRealtimeSemanticEmitter(sink)
	emitter.emit(realtimevoice.Event{Kind: realtimevoice.EventAudio, PCM: []byte{1, 2}})
	emitter.emit(realtimevoice.Event{Kind: realtimevoice.EventResponseCancelled, ResponseID: "response-1", Status: "cancelled"})

	if len(sink.events) != 1 || sink.events[0].Kind != streamcontract.EventResponseTerminal {
		t.Fatalf("semantic events = %#v, want only response terminal", sink.events)
	}
}

func TestRealtimeSemanticEmitterBridgesUserTranscriptUpdates(t *testing.T) {
	sink := &recordingRealtimeSemanticSink{}
	emitter := newRealtimeSemanticEmitter(sink)
	emitter.emit(realtimevoice.Event{
		Kind: realtimevoice.EventTranscriptDelta,
		Role: "user",
		Text: "hel",
	})

	if len(sink.events) != 1 {
		t.Fatalf("semantic events = %d, want one user transcript update", len(sink.events))
	}
	if sink.events[0].Kind != streamcontract.EventTranscriptUpdated || sink.events[0].OutputEpoch != 0 {
		t.Fatalf("unexpected user transcript event: %#v", sink.events[0])
	}
}

func TestRealtimeSemanticEmitterIncludesLocalToolResults(t *testing.T) {
	sink := &recordingRealtimeSemanticSink{}
	emitter := newRealtimeSemanticEmitter(sink)
	emitter.turnID = "web-chat"
	call := realtimevoice.Event{Kind: realtimevoice.EventToolCall, ResponseID: "response", CallID: "call", Name: "weather", Arguments: "{}"}
	emitter.emit(call)
	emitter.turnID = "next-chat"
	emitter.emitToolResult(call, "web-chat", "Sunny", false)
	if len(sink.events) != 2 || sink.events[1].Kind != streamcontract.EventToolCompleted {
		t.Fatalf("tool events=%+v", sink.events)
	}
	result := sink.events[1]
	if result.CallID != sink.events[0].CallID || result.TurnID != "web-chat" || result.ResponseID != "response" || result.Sequence <= sink.events[0].Sequence {
		t.Fatalf("result lost invocation correlation: %+v", result)
	}
	if payload, ok := result.Payload.(map[string]string); !ok || payload["output"] != "Sunny" || payload["tool"] != "weather" {
		t.Fatalf("result payload=%#v", result.Payload)
	}
	emitter.emitToolResult(call, "web-chat", `{"error":"request not applied"}`, true)
	if sink.events[2].Kind != streamcontract.EventToolFailed {
		t.Fatalf("execution error reported as success: %+v", sink.events[2])
	}
}

func TestRealtimeSemanticEmitterGroupsAnonymousReplies(t *testing.T) {
	sink := &recordingRealtimeSemanticSink{}
	emitter := newRealtimeSemanticEmitter(sink)
	var previous string
	for _, text := range []string{"first", "second"} {
		emitter.beginResponse("")
		emitter.emit(realtimevoice.Event{Kind: realtimevoice.EventResponseStarted})
		emitter.emit(realtimevoice.Event{Kind: realtimevoice.EventTranscriptDelta, Role: "assistant", Text: text})
		emitter.emit(realtimevoice.Event{Kind: realtimevoice.EventTranscriptDelta, Role: "assistant", Text: " result"})
		emitter.emit(realtimevoice.Event{Kind: realtimevoice.EventResponseDone, Status: "completed"})
		want := []streamcontract.EventKind{streamcontract.EventResponseStarted, streamcontract.EventTextDelta, streamcontract.EventTextDelta, streamcontract.EventResponseTerminal}
		if len(sink.events) != len(want) {
			t.Fatalf("events = %+v, want %v", sink.events, want)
		}
		for i, kind := range want {
			if sink.events[i].Kind != kind {
				t.Fatalf("event %d = %s, want %s", i, sink.events[i].Kind, kind)
			}
		}
		for i, part := range []string{text, " result"} {
			if delta, ok := sink.events[i+1].Payload.(realtimevoice.Event); !ok || delta.Text != part {
				t.Fatalf("delta %d = %+v, want %q", i, sink.events[i+1].Payload, part)
			}
		}
		id := sink.events[0].ResponseID
		if id == "" || id == previous {
			t.Fatalf("missing or reused response ID %q", id)
		}
		for _, event := range sink.events {
			if event.ResponseID != id || event.TurnID != "" {
				t.Fatalf("unexpected identity: %+v", event)
			}
		}
		previous = id
		sink.events = nil
	}
}

func TestRealtimeSemanticEmitterLateTranscriptUsesCompletedIdentity(t *testing.T) {
	for _, turn := range []string{"", "chat"} {
		sink := &recordingRealtimeSemanticSink{}
		e := newRealtimeSemanticEmitter(sink)
		e.turnID = turn
		e.beginResponse("")
		done := realtimevoice.Event{Kind: realtimevoice.EventResponseDone, Status: "completed"}
		e.emitTerminal(done, true)
		e.turnID = ""
		late := realtimevoice.Event{Kind: realtimevoice.EventTranscriptDelta, Role: "assistant", Text: " ending", LateTranscript: true}
		e.emit(late)
		e.invalidateOutput()
		e.emit(late)
		e.beginResponse("")
		e.emitTerminal(done, false)
		e.emit(late)
		if len(sink.events) != 3 || sink.events[1].Kind != streamcontract.EventTextDelta || sink.events[1].TurnID != turn ||
			sink.events[1].ResponseID != sink.events[0].ResponseID || (turn == "" && sink.events[1].ResponseID == "") {
			t.Fatalf("turn %q: %+v", turn, sink.events)
		}
	}
}

func TestRealtimeSemanticEmitterKeepsAnonymousToolIdentity(t *testing.T) {
	for _, cancelled := range []bool{false, true} {
		sink := &recordingRealtimeSemanticSink{}
		emitter := newRealtimeSemanticEmitter(sink)
		call := realtimevoice.Event{Kind: realtimevoice.EventToolCall, CallID: "call", Name: "clock", Arguments: "{}"}
		emitter.beginResponse("")
		emitter.emit(call)
		// The tool can settle after its reply ended and another one started.
		emitter.beginResponse("")
		if cancelled {
			emitter.emit(realtimevoice.Event{Kind: realtimevoice.EventToolCallCancelled, CallID: "call"})
		} else {
			emitter.emitToolResult(call, "", "12:00", false)
		}
		if len(sink.events) != 2 || sink.events[0].ResponseID == "" || sink.events[1].ResponseID != sink.events[0].ResponseID {
			t.Fatalf("cancelled=%t: tool result lost its call: %+v", cancelled, sink.events)
		}
	}
}

func TestRealtimeSemanticEmitterLateTranscriptKeepsProviderResponse(t *testing.T) {
	sink := &recordingRealtimeSemanticSink{}
	e := newRealtimeSemanticEmitter(sink)
	e.beginResponse("provider")
	e.emitTerminal(realtimevoice.Event{Kind: realtimevoice.EventResponseDone, Status: "completed", ResponseID: "provider"}, true)
	e.emit(realtimevoice.Event{Kind: realtimevoice.EventTranscriptDelta, Role: "assistant", Text: " ending", LateTranscript: true})
	if len(sink.events) != 2 || sink.events[1].Kind != streamcontract.EventTextDelta || sink.events[1].ResponseID != "provider" {
		t.Fatalf("late transcript lost its reply: %+v", sink.events)
	}
}
