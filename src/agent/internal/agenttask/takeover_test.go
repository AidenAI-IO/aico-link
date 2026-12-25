package agenttask

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"aico-agent/internal/eventqueue"
)

type takeoverRunner struct{}

func (takeoverRunner) Run(ctx context.Context, _ Task, _ string) (string, error) {
	TakeoverRecorderFromContext(ctx)(Takeover{Type: TakeoverUserAction, Reason: "authentication", Instruction: "Sign in."})
	return "Please sign in.", nil
}

// Hearing the result must not end the wait for the user, including across a
// restart. Dropping the task does, also when only its event survived.
func TestTakeoverOutlivesResultDeliveryUntilCancelled(t *testing.T) {
	path := filepath.Join(t.TempDir(), "events.json")
	start := func() (*Manager, *eventqueue.Queue) {
		t.Helper()
		q, err := eventqueue.Open(path)
		if err != nil {
			t.Fatal(err)
		}
		m := NewManager(takeoverRunner{})
		t.Cleanup(m.Close)
		if err := m.SetDeliveryQueue(q); err != nil {
			t.Fatal(err)
		}
		return m, q
	}
	handOver := func(m *Manager) Task {
		t.Helper()
		task, err := m.Create("download the statement")
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		if task, err = m.Wait(ctx, task.ID); err != nil || task.Status != StatusCompleted || task.Takeover == nil {
			t.Fatalf("task = %+v, err = %v", task, err)
		}
		return task
	}

	m, q := start()
	first := handOver(m)
	if len(q.ListPending()) != 2 {
		t.Fatalf("expected a result and a takeover: %+v", q.ListPending())
	}
	if err := q.Ack(FinishedEventID(first.ID)); err != nil {
		t.Fatal(err)
	}

	m, q = start()
	restored, ok := m.pendingTakeovers()[first.ID]
	if !ok || restored.Takeover.Instruction != "Sign in." || restored.Prompt != first.Prompt {
		t.Fatalf("takeover lost after restart: %+v", restored)
	}
	if _, _, err := m.Cancel(first.ID); err != nil {
		t.Fatal(err)
	}
	if pending := q.ListPending(); len(pending) != 0 {
		t.Fatalf("cancelled takeover still pending: %+v", pending)
	}

	handOver(m)
	m.CancelAll()
	if pending := q.ListPending(); len(pending) != 0 {
		t.Fatalf("stopping all work left %+v", pending)
	}
}
