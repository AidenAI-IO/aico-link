package agenttask

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"aico-agent/internal/eventqueue"
)

type checkpointActionRunner struct {
	resumed chan string
}

func (r checkpointActionRunner) Run(ctx context.Context, prompt string) (string, error) {
	id, record := ConversationFromContext(ctx)
	if prompt == "open the app" {
		err := UserActionPublisherFromContext(ctx)(UserAction{Reason: "authentication", BackendSessionID: "before-compaction"})
		record("after-compaction")
		return "", err
	}
	r.resumed <- id
	return "done", nil
}

func TestWaitingActionSurvivesManagerRestart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "events.json")
	runner := checkpointActionRunner{resumed: make(chan string, 1)}
	open := func() (*Manager, *eventqueue.Queue) {
		t.Helper()
		q, err := eventqueue.Open(path)
		if err != nil {
			t.Fatal(err)
		}
		m := NewManager(runner)
		if err := m.SetDeliveryQueue(q); err != nil {
			m.Close()
			t.Fatal(err)
		}
		t.Cleanup(m.Close)
		return m, q
	}
	m, q := open()
	changed := q.Subscribe()
	task, err := m.Create("open the app")
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-changed:
	case <-time.After(time.Second):
		t.Fatal("action was not published")
	}
	paused, _ := m.Query(task.ID)
	if paused.PendingUserAction == nil {
		t.Fatal("task is not waiting for user action")
	}
	actionID := paused.PendingUserAction.ID
	if err := m.MarkActionPrompted(task.ID, actionID); err != nil {
		t.Fatal(err)
	}
	m.Close()
	m, q = open()
	if got := m.ActionDelivery(task.ID, actionID); got != ActionAwaitingUser {
		t.Fatalf("restored delivery state = %v", got)
	}
	if pending := q.ListPending(); len(pending) != 1 || pending[0].ID != actionID || pending[0].Priority != eventqueue.High {
		t.Fatalf("pending = %+v", pending)
	}
	if _, err := m.ContinueAction(task.ID, actionID, paused.GoalRevision+1, "signed in"); err == nil {
		t.Fatal("accepted a stale action revision")
	}
	if _, err := m.ContinueAction(task.ID, actionID, paused.GoalRevision, "signed in"); err != nil {
		t.Fatal(err)
	}
	if got := m.ActionDelivery(task.ID, actionID); got != ActionConfirmed {
		t.Fatalf("confirmed delivery state = %v", got)
	}
	select {
	case id := <-runner.resumed:
		if id != "after-compaction" {
			t.Fatalf("restored conversation = %q, want latest paused revision", id)
		}
	case <-time.After(time.Second):
		t.Fatal("confirmed task did not resume")
	}
}

// The runner models a conversation that can be replaced while the action waits.
type contextBoundActionRunner struct {
	userActionRunner
	session string
}

func (r *contextBoundActionRunner) ValidateBackendContext(sessionID string) error {
	if sessionID == r.session {
		return nil
	}
	return errors.New("backend conversation replaced")
}

func TestWaitingActionRejectsConfirmationAfterContextReplacement(t *testing.T) {
	queue, err := eventqueue.Open("")
	if err != nil {
		t.Fatal(err)
	}
	runner := &contextBoundActionRunner{userActionRunner: userActionRunner{started: make(chan string, 2)}}
	m := NewManager(runner)
	defer m.Close()
	if err := m.SetDeliveryQueue(queue); err != nil {
		t.Fatal(err)
	}
	changed := queue.Subscribe()
	task, err := m.Create("open the app")
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-changed:
	case <-time.After(time.Second):
		t.Fatal("action was not published")
	}
	waiting, _ := m.Query(task.ID)
	runner.session = "replacement"
	if _, err := m.ContinueAction(task.ID, waiting.PendingUserAction.ID, waiting.GoalRevision, "signed in"); err == nil {
		t.Fatal("accepted confirmation after context replacement")
	}
	if got := m.ActionDelivery(task.ID, waiting.PendingUserAction.ID); got != ActionNeedsPrompt {
		t.Fatalf("action advanced after rejected confirmation: %v", got)
	}
}
