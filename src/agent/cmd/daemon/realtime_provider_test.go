package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"aico-agent/internal/agent"
	"aico-agent/internal/agent/agentpath"
	"aico-agent/internal/agent/contextmanager"
	"aico-agent/internal/agent/messages"
	"aico-agent/internal/agent/realtimevoice"
	"aico-agent/internal/agenttask"
	"aico-agent/internal/eventqueue"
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

type incidentReplaySession struct {
	*fakeRealtimeSession
	replay []realtimevoice.ContextItem
	err    error
}

func (s *incidentReplaySession) ReplayContext(_ context.Context, items []realtimevoice.ContextItem) error {
	s.replay = items
	return s.err
}

func TestUserAgentRealtimeServiceIncidentReplay(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "service-events.jsonl")
	t.Setenv("AICO_DIAGNOSTICS_EVENTS", path)
	q, err := eventqueue.Open(filepath.Join(dir, "queue.json"))
	if err != nil {
		t.Fatal(err)
	}
	stop := agent.StartServiceIncidents(q)
	stop()
	const failure = `{"ts":"2026-01-01T00:01:00Z","unit":"aico-audio.service","severity":"failed","result":"timeout"}` + "\n"
	if err := os.WriteFile(path, []byte(failure), 0600); err != nil {
		t.Fatal(err)
	}
	stop = agent.StartServiceIncidents(q)
	defer stop()
	tasks := agenttask.NewManager(staticTaskRunner{})
	defer tasks.Close()
	if err := tasks.SetDeliveryQueue(q); err != nil {
		t.Fatal(err)
	}
	if len(newRealtimeTaskEvents(tasks).pending()) != 0 {
		t.Fatal("service failure entered Worker delivery")
	}
	cfg := agent.Config{ConfigDir: dir, VoiceModel: agent.VoiceModelConfig{Provider: "gemini"},
		Audio: agent.AudioConfig{Backend: "audio_service", Socket: busyTestAudio(t), SampleRate: 16000, Channels: 1, BitWidth: 16}}
	for _, fail := range []bool{true, false} {
		session := &incidentReplaySession{fakeRealtimeSession: &fakeRealtimeSession{events: make(chan realtimevoice.Event), done: make(chan struct{})}}
		close(session.events)
		close(session.done)
		if fail {
			session.err = errors.New("replay failed")
		}
		registry := realtimevoice.NewProviderRegistry()
		registry.Register("gemini", func(realtimevoice.ProviderConfig) realtimevoice.Provider { return busyTestProvider{session} })
		err := runRealtimeSessionWithRegistryAndSink(cfg, nil, nil, tasks, registry, nil, time.Second, nil)
		if (err != nil) != fail || (len(q.ListPending()) != 0) != fail {
			t.Fatalf("replay failure=%v: err=%v, pending=%v", fail, err, q.ListPending())
		}
		if len(session.replay) != 1 || !session.replay[0].ReplayReference || !strings.Contains(session.replay[0].Content, "aico-audio.service: timeout") {
			t.Fatalf("expected a private service failure reference: %+v", session.replay)
		}
	}
}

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
