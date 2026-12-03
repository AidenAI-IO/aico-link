package agent

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/tmc/langchaingo/llms"

	"aico-agent/internal/agent/contextmanager"
	"aico-agent/internal/agent/messages"
	"aico-agent/internal/stream"
)

type recordingStreamSink struct {
	events []stream.Event
	err    error
}

func (s *recordingStreamSink) Emit(_ context.Context, event stream.Event) error {
	if s.err != nil {
		return s.err
	}
	s.events = append(s.events, event)
	return nil
}

func TestRuntimeStreamEmitterAssignsIdentityAndOrder(t *testing.T) {
	sink := &recordingStreamSink{}
	emitter := newStreamEventEmitter(sink, stream.EventScope{
		ConversationID: "conversation-1",
		SessionEpoch:   4,
		TurnID:         "turn-1",
		OutputEpoch:    2,
	}, "request-1", "run-1", "episode-1")
	emitter.emitTextDelta(context.Background(), "hello")
	emitter.emitRunEvent(context.Background(), RunEvent{
		Type:       runEventToolProgress,
		ToolCallID: "call-1",
		ToolName:   "shell",
		ToolStatus: "running",
		Content:    "started",
	})

	if len(sink.events) != 2 {
		t.Fatalf("event count=%d, want 2", len(sink.events))
	}
	first, second := sink.events[0], sink.events[1]
	if first.Kind != stream.EventTextDelta || second.Kind != stream.EventToolProgress {
		t.Fatalf("kinds=%q,%q", first.Kind, second.Kind)
	}
	if first.Sequence != 1 || second.Sequence != 2 {
		t.Fatalf("sequences=%d,%d", first.Sequence, second.Sequence)
	}
	if first.ConversationID != "conversation-1" || first.SessionEpoch != 4 || first.OutputEpoch != 2 {
		t.Fatalf("identity=%+v", first.EventIdentity)
	}
	if second.CallID != "call-1" || second.ItemID != "shell" {
		t.Fatalf("tool identity=%+v", second.EventIdentity)
	}
	for _, event := range sink.events {
		if err := event.Validate(); err != nil {
			t.Fatalf("invalid emitted event: %v", err)
		}
	}
}

func TestRuntimeCallbackEmitsTypedTextAlongsideLegacyWriter(t *testing.T) {
	sink := &recordingStreamSink{}
	legacy := &recordingWriter{}
	h := &runtimeCallbackHandler{
		writer:        legacy,
		streamEmitter: newStreamEventEmitter(sink, stream.EventScope{}, "request-1", "run-1", "episode-1"),
	}
	h.HandleStreamingFunc(context.Background(), []byte("delta"))
	h.HandleLLMGenerateContentStart(context.Background(), nil)
	h.HandleLLMGenerateContentEnd(context.Background(), usageResponse(10, 5, 15))
	h.HandleAssistantOutput(context.Background(), "final")

	if got := string(legacy.buf); got != "delta" {
		t.Fatalf("legacy writer=%q", got)
	}
	if len(sink.events) != 2 || sink.events[0].Kind != stream.EventTextDelta || sink.events[1].Kind != stream.EventTextFinal {
		t.Fatalf("events=%+v", sink.events)
	}
	final := messageFromRunEvent(sink.events[1].Payload.(RunEvent), "episode-1", "request-1")
	if final.Usage == nil || final.Usage.TotalTokens != 15 {
		t.Fatalf("public final lost model usage: %+v", final)
	}
	h.HandleLLMGenerateContentStart(context.Background(), nil)
	h.HandleAssistantOutput(context.Background(), "next response without usage")
	if next := sink.events[2].Payload.(RunEvent); next.Usage != nil || final.Usage.TotalTokens != 15 {
		t.Fatal("usage leaked into another response or mutated a previous one")
	}
}

func TestRuntimeRunStreamsToSinkWithoutWriter(t *testing.T) {
	model := &scriptedModel{responses: roleDirectResponses("completed")}
	runtime := NewRuntimeWithDeps(
		withTestConfigDir(t, Config{
			Model:       ModelConfig{Provider: "fake"},
			Instruction: "Answer directly.",
		}),
		&testModelResolver{model: model},
		NewMemoryManager(""),
		NewBuiltinToolSet(HIDConfig{}, AudioConfig{}, SearchConfig{}, ProxyConfig{}),
		NewSkillIndex(),
	)
	sink := &recordingStreamSink{}
	result, err := runtime.Run(context.Background(), RunRequest{
		Input:      "hello",
		StreamSink: sink,
	})
	if err != nil {
		t.Fatalf("Run() error = %v", err)
	}
	if result.Output != "completed" {
		t.Fatalf("output = %q, want completed", result.Output)
	}
	if len(model.sawStreaming) != 1 || !model.sawStreaming[0] {
		t.Fatalf("model streaming = %v, want enabled", model.sawStreaming)
	}
	var deltaIndex, finalIndex = -1, -1
	for i, event := range sink.events {
		switch event.Kind {
		case stream.EventTextDelta:
			if deltaIndex < 0 {
				deltaIndex = i
			}
		case stream.EventTextFinal:
			if finalIndex < 0 {
				finalIndex = i
			}
		}
	}
	if deltaIndex < 0 || finalIndex < 0 || deltaIndex >= finalIndex {
		t.Fatalf("text delta/final order = %d/%d, events = %+v", deltaIndex, finalIndex, sink.events)
	}
	if payload, ok := sink.events[deltaIndex].Payload.(map[string]string); !ok || payload["text"] != "chunk:completed" {
		t.Fatalf("text delta payload = %#v, want model chunk", sink.events[deltaIndex].Payload)
	}
}

func TestRuntimeStreamEmitterPreservesWhitespaceDelta(t *testing.T) {
	sink := &recordingStreamSink{}
	emitter := newStreamEventEmitter(sink, stream.EventScope{}, "request-1", "run-1", "episode-1")
	emitter.emitTextDelta(context.Background(), " ")
	if len(sink.events) != 1 {
		t.Fatalf("whitespace event count=%d, want 1", len(sink.events))
	}
	if payload, ok := sink.events[0].Payload.(map[string]string); !ok || payload["text"] != " " {
		t.Fatalf("payload=%#v", sink.events[0].Payload)
	}
}

func TestEmitAppendedStateEventsPublishesWebMessageImmediately(t *testing.T) {
	manager, err := contextmanager.NewContextManagerFromMessageList(t.TempDir(), []messages.Message{
		{Role: messages.MessageRoleSystem, Content: "system"},
	})
	if err != nil {
		t.Fatalf("create context manager: %v", err)
	}
	appended, err := manager.AppendMessagesWithResult([]messages.Message{
		{Role: messages.MessageRoleState, Content: "device: connected"},
		{Role: messages.MessageRoleUser, Content: "hello"},
	})
	if err != nil {
		t.Fatalf("append messages: %v", err)
	}

	sink := &recordingStreamSink{}
	emitter := newStreamEventEmitter(sink, stream.EventScope{}, "request-1", "run-1", "episode-1")
	emitAppendedStateEvents(context.Background(), appended, emitter, "episode-1", "backend")

	if len(sink.events) != 1 {
		t.Fatalf("event count=%d, want 1", len(sink.events))
	}
	event := sink.events[0]
	if event.Kind != stream.EventStateUpdated {
		t.Fatalf("event kind=%q, want %q", event.Kind, stream.EventStateUpdated)
	}
	message, ok := event.Payload.(Message)
	if !ok {
		t.Fatalf("payload type=%T, want agent.Message", event.Payload)
	}
	if message.Type != "state" || message.Content != "device: connected" {
		t.Fatalf("state message=%+v", message)
	}
	if message.RequestID != "context-backend-1" || message.EpisodeID != "episode-1" {
		t.Fatalf("state identity=%+v", message)
	}
}

func TestRuntimeStreamEmitterBoundsFailedSink(t *testing.T) {
	sink := &blockingStreamSink{}
	emitter := newStreamEventEmitter(sink, stream.EventScope{}, "request-1", "run-1", "episode-1")
	started := time.Now()
	emitter.emitTextDelta(context.Background(), "delta")
	if elapsed := time.Since(started); elapsed > streamEventEmitTimeout+100*time.Millisecond {
		t.Fatalf("sink blocked for %s", elapsed)
	}
	if sink.lastErr == nil || !errors.Is(sink.lastErr, context.DeadlineExceeded) {
		t.Fatalf("sink error=%v", sink.lastErr)
	}
}

type recordingWriter struct{ buf []byte }

func (w *recordingWriter) Write(p []byte) (int, error) {
	w.buf = append(w.buf, p...)
	return len(p), nil
}

type blockingStreamSink struct{ lastErr error }

func (s *blockingStreamSink) Emit(ctx context.Context, _ stream.Event) error {
	<-ctx.Done()
	s.lastErr = ctx.Err()
	return s.lastErr
}

func TestRawConversationUsageIgnoresMissingResponseChoices(t *testing.T) {
	handler := &runtimeCallbackHandler{}
	for _, response := range []*llms.ContentResponse{nil, {}, {Choices: []*llms.ContentChoice{nil}}} {
		handler.HandleLLMGenerateContentStart(context.Background(), nil)
		handler.HandleLLMGenerateContentEnd(context.Background(), response)
		if handler.currentResponseUsage() != nil {
			t.Fatal("missing choice retained usage")
		}
	}
	handler.HandleLLMGenerateContentEnd(context.Background(), usageResponse(10, 5, 15))
	if usage := handler.currentResponseUsage(); usage == nil || usage.TotalTokens != 15 {
		t.Fatalf("valid choice usage = %+v", usage)
	}
}
