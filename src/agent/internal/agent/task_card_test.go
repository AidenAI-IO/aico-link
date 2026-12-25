package agent

import (
	"context"
	"encoding/json"
	"path/filepath"
	"testing"
	"time"

	"aico-agent/internal/agenttask"
	"aico-agent/internal/eventqueue"
)

func TestTaskCardLifecycle(t *testing.T) {
	path := filepath.Join(t.TempDir(), "conversation.jsonl")
	store := newTestConversationStore(t, path, nil)
	s := &Server{conversation: store}
	s.conversationOnce.Do(func() {})
	updates := make(chan conversationUpdate, 10)
	store.subscribers[updates] = struct{}{}
	runner := &scriptedTaskRunner{runs: make(chan scriptedRun, 1)}
	tasks := agenttask.NewManager(runner)
	defer tasks.Close()
	queue, err := eventqueue.Open("")
	if err != nil {
		t.Fatal(err)
	}
	tasks.SetLifecycleObserver(s.ObserveTaskCard)
	if err := tasks.SetDeliveryQueue(queue); err != nil {
		t.Fatal(err)
	}
	changed := queue.Subscribe()
	task, err := tasks.Create("Find a cafe")
	if err != nil {
		t.Fatal(err)
	}
	run := runner.next(t)
	// Simulate a restart with only the in-flight preview in the journal.
	flushConversation(t, store)
	restored := newTestConversationStore(t, path, nil)
	if len(restored.messages) != 1 || restored.messages[0].Status != "interrupted" {
		t.Fatalf("expected interrupted preview: %+v", restored.messages)
	}
	flushConversation(t, restored)
	select {
	case <-changed:
		t.Fatal("status woke foreground delivery")
	default:
	}
	agenttask.StepRecorderFromContext(run.ctx)(agenttask.ProgressStep("Checking hours"))
	run.done <- "Open until six"
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	if _, err := tasks.Wait(ctx, task.ID); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"queued", "running", "completed"} {
		select {
		case update := <-updates:
			row := update.Message
			var data struct{ Summary string }
			if row.Card == nil || row.TaskID != task.ID || row.Status != want || row.Content != task.Prompt || json.Unmarshal(row.Card.Data, &data) != nil || data.Summary != task.Prompt {
				t.Fatalf("want %+v, got %+v", want, row)
			}
		default:
			t.Fatalf("missing update: %+v", want)
		}
	}
	pending := queue.ListPending()
	if len(pending) != 1 || pending[0].Kind != agenttask.EventFinished {
		t.Fatalf("foreground pending: %+v", pending)
	}
	s.RepairTaskCards(queue)
	if len(updates) != 0 {
		t.Fatal("duplicate preview on finish replay")
	}
	flushConversation(t, store)
	restarted := &Server{conversation: restored}
	restarted.conversationOnce.Do(func() {})
	restarted.RepairTaskCards(queue)
	if len(restored.messages) != 1 || restored.messages[0].Status != "completed" {
		t.Fatalf("pending finish did not repair preview: %+v", restored.messages)
	}
	flushConversation(t, restored)
	if err := restored.reset(); err != nil {
		t.Fatal(err)
	}
	restarted.RepairTaskCards(queue)
	if err := queue.Ack(pending[0].ID); err != nil {
		t.Fatal(err)
	}
	if len(restored.messages) != 0 {
		t.Fatalf("got %d task rows", len(restored.messages))
	}
}

func TestTaskCardRecoveryRespectsClearAcrossRestart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "conversation.jsonl")
	open := func() *Server {
		s := &Server{conversation: newTestConversationStore(t, path, nil)}
		s.conversationOnce.Do(func() {})
		return s
	}
	s := open()
	task := agenttask.Task{ID: "continuation", Status: agenttask.StatusQueued, CreatedAt: time.Now().Add(-time.Minute), Request: agenttask.Request{Prompt: "Continue booking"}}
	// Settlement was committed before the first preview could be written.
	s.ObserveTaskCard(task, "recovered")
	flushConversation(t, s.conversation)
	s = open()
	if len(s.conversation.messages) != 1 || s.conversation.messages[0].TaskID != task.ID {
		t.Fatal("missing persisted continuation preview")
	}
	if err := s.conversation.reset(); err != nil {
		t.Fatal(err)
	}
	s = open()
	s.ObserveTaskCard(task, "recovered")
	if len(s.conversation.messages) != 0 {
		t.Fatal("recovery restored cleared preview")
	}
	task.ID = "later"
	task.CreatedAt = time.Now().UTC()
	s.ObserveTaskCard(task, "recovered")
	if len(s.conversation.messages) != 1 {
		t.Fatal("clear suppressed a later continuation")
	}
	// The device clock can step back after a clear.
	task.ID = "new"
	task.CreatedAt = time.Now().Add(-time.Hour)
	s.ObserveTaskCard(task, "created")
	if len(s.conversation.messages) != 2 {
		t.Fatal("clock step hid a new task")
	}
}
