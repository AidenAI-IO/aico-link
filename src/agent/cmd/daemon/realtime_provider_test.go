package main

import (
	"context"
	"testing"
	"time"

	"aico-agent/internal/agent"
	"aico-agent/internal/agent/agentpath"
	"aico-agent/internal/agent/contextmanager"
	"aico-agent/internal/agent/messages"
	"aico-agent/internal/agent/realtimevoice"
)

type fakeRealtimeSession struct {
	info   realtimevoice.SessionInfo
	events chan realtimevoice.Event
	errors chan error
	done   chan struct{}
}

func (s *fakeRealtimeSession) Info() realtimevoice.SessionInfo         { return s.info }
func (s *fakeRealtimeSession) Events() <-chan realtimevoice.Event      { return s.events }
func (s *fakeRealtimeSession) Errors() <-chan error                    { return s.errors }
func (s *fakeRealtimeSession) Done() <-chan struct{}                   { return s.done }
func (s *fakeRealtimeSession) SendAudio(context.Context, []byte) error { return nil }
func (s *fakeRealtimeSession) Commit(context.Context) error            { return nil }
func (s *fakeRealtimeSession) Interrupt(context.Context, realtimevoice.ResponseInterruption) error {
	return nil
}
func (s *fakeRealtimeSession) SendToolResult(context.Context, string, string) error { return nil }
func (s *fakeRealtimeSession) Close() error                                         { return nil }

func TestRealtimeSessionDrainsFinalEventAfterDone(t *testing.T) {
	cfg := agent.Config{ConfigDir: t.TempDir(), VoiceModel: agent.VoiceModelConfig{Provider: "gemini"},
		Audio: agent.AudioConfig{Backend: "audio_service", Socket: busyTestAudio(t), SampleRate: 16000, Channels: 1, BitWidth: 16}}
	session := &fakeRealtimeSession{events: make(chan realtimevoice.Event, 1), done: make(chan struct{})}
	// A provider can close Done before the session loop receives its final event.
	close(session.done)
	session.events <- realtimevoice.Event{Kind: realtimevoice.EventTranscriptFinal, Role: "user", Text: "final transcript"}
	close(session.events)
	registry := realtimevoice.NewProviderRegistry()
	registry.Register("gemini", func(realtimevoice.ProviderConfig) realtimevoice.Provider { return busyTestProvider{session} })
	if err := runRealtimeSessionWithRegistryAndSink(cfg, nil, nil, nil, registry, nil, time.Second, nil); err != nil {
		t.Fatal(err)
	}
	history, err := contextmanager.LoadContextManagerFromCurrentSession(agentpath.UserContextManagerSessionFolder(cfg.ConfigDir))
	if err != nil {
		t.Fatal(err)
	}
	for _, message := range history.CloneMessageList() {
		if message.Role == messages.MessageRoleUser && message.Content == "final transcript" {
			return
		}
	}
	t.Fatal("session closed without saving the buffered final transcript")
}
