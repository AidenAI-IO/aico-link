package main

import (
	"encoding/json"
	"os"
	"path/filepath"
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

func TestRealtimeTaskEventAckFollowsTextHistory(t *testing.T) {
	cfg := agent.DefaultConfig()
	cfg.ConfigDir = t.TempDir()
	cfg.VoiceModel.Provider = "gemini"
	q, err := eventqueue.Open(filepath.Join(cfg.ConfigDir, "events.json"))
	if err != nil {
		t.Fatal(err)
	}
	tasks := agenttask.NewManager(staticTaskRunner{result: "report ready"})
	defer tasks.Close()
	if err := tasks.SetDeliveryQueue(q); err != nil {
		t.Fatal(err)
	}
	if _, err := tasks.Create("prepare report"); err != nil {
		t.Fatal(err)
	}
	var server agent.Server
	voice := server.ClaimRealtimeVoiceSession(cfg, agent.RealtimeAudioRouteText)
	s := &busyTestSession{events: make(chan realtimevoice.Event, 4), created: make(chan struct{}, 1), closed: make(chan struct{})}
	registry := realtimevoice.NewProviderRegistry()
	registry.Register("gemini", func(realtimevoice.ProviderConfig) realtimevoice.Provider { return busyTestProvider{s} })
	signals := make(chan os.Signal, 1)
	done := make(chan error, 1)
	go func() {
		done <- runRealtimeSessionWithRegistryAndSink(cfg, signals, nil, tasks, registry, nil, 5*time.Second, voice)
		close(done)
	}()
	defer func() {
		signals <- os.Interrupt
		<-done
	}()
	select {
	case <-s.created:
	case err := <-done:
		t.Fatalf("session ended: %v", err)
	case <-time.After(3 * time.Second):
		t.Fatal("task update did not request a response")
	}
	if pending := q.ListPending(); len(pending) != 1 {
		t.Fatalf("before reply, pending = %+v", pending)
	}
	changed := q.Subscribe()
	s.events <- realtimevoice.Event{Kind: realtimevoice.EventResponseStarted, ResponseID: "reply"}
	s.events <- realtimevoice.Event{Kind: realtimevoice.EventTranscriptDelta, ResponseID: "reply", Role: "assistant", TextSource: "text", Text: "Your report is ready."}
	s.events <- realtimevoice.Event{Kind: realtimevoice.EventResponseDone, ResponseID: "reply", Status: "completed"}
	select {
	case <-changed:
	case <-time.After(3 * time.Second):
		t.Fatal("text reply did not acknowledge the event")
	}
	if pending := q.ListPending(); len(pending) != 0 {
		t.Fatalf("after reply, pending = %+v", pending)
	}
	history, err := contextmanager.LoadContextManagerFromCurrentSession(agentpath.UserContextManagerSessionFolder(cfg.ConfigDir))
	if err != nil {
		t.Fatal(err)
	}
	for _, message := range history.MessageListDump().Messages {
		if message.Role == messages.MessageRoleAssistant && message.Content == "Your report is ready." {
			return
		}
	}
	t.Fatal("text reply was missing from history after acknowledgement")
}

func TestRealtimeTaskEventRetriesAfterCleanSessionEnd(t *testing.T) {
	q, err := eventqueue.Open("")
	if err != nil {
		t.Fatal(err)
	}
	tasks := agenttask.NewManager(staticTaskRunner{result: "done"})
	defer tasks.Close()
	if err := tasks.SetDeliveryQueue(q); err != nil {
		t.Fatal(err)
	}
	changed := q.Subscribe()
	if _, err := tasks.Create("prepare report"); err != nil {
		t.Fatal(err)
	}
	select {
	case <-changed:
	case <-time.After(time.Second):
		t.Fatal("task did not publish")
	}
	delivery := newRealtimeTaskEvents(tasks)
	delivery.retryDelay = time.Millisecond
	if !delivery.newWork() {
		t.Fatal("new event did not request activation")
	}
	delivery.afterSession(true)
	select {
	case <-delivery.retry:
	case <-time.After(time.Second):
		t.Fatal("undelivered event did not schedule a retry")
	}
	if !delivery.retryWork() {
		t.Fatal("unacknowledged event did not request reactivation")
	}
}

func TestRealtimeTaskQueryIncludesActionConfirmationFields(t *testing.T) {
	task := agenttask.Task{ID: "task", GoalRevision: 4, PendingUserAction: &agenttask.UserAction{ID: "action"}}
	var reply struct {
		Tasks []struct {
			PendingUserAction *agenttask.UserAction `json:"pending_user_action"`
			Revision          uint64                `json:"goal_revision"`
		} `json:"tasks"`
	}
	if err := json.Unmarshal([]byte(realtimeTaskListJSON([]agenttask.Task{task})), &reply); err != nil {
		t.Fatal(err)
	}
	if len(reply.Tasks) != 1 || reply.Tasks[0].Revision != task.GoalRevision || reply.Tasks[0].PendingUserAction == nil || reply.Tasks[0].PendingUserAction.ID != task.PendingUserAction.ID {
		t.Fatalf("query omitted action confirmation fields: %+v", reply)
	}
}
