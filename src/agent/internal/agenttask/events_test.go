package agenttask

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"aico-agent/internal/eventqueue"
)

func TestAttachRetiresOnlyLegacyActionState(t *testing.T) {
	q, err := eventqueue.Open("")
	if err != nil {
		t.Fatal(err)
	}
	old := eventqueue.Event{ID: "prompt", Kind: "task.user_action_required", Version: 1, Payload: []byte(`{}`)}
	if err := q.PublishWithCheckpoint(old, "task-action/old", []byte(`{}`)); err != nil {
		t.Fatal(err)
	}
	if err := q.PublishWithCheckpoint(finishedEvent(Task{ID: "done", Status: StatusCompleted}), "other", []byte(`{}`)); err != nil {
		t.Fatal(err)
	}
	m := NewManager(nil)
	defer m.Close()
	if err := m.SetDeliveryQueue(q); err != nil {
		t.Fatal(err)
	}
	if pending := q.ListPending(); len(pending) != 1 || pending[0].ID != FinishedEventID("done") {
		t.Fatalf("unexpected events after upgrade: %v", pending)
	}
	if stored := q.Checkpoints(); len(stored) != 1 || stored["other"] == nil || len(m.Active()) != 0 {
		t.Fatalf("unexpected checkpoint recovery: %v", stored)
	}
}

// A result whose persistence is being retried settles in memory once the
// queue is detached, instead of writing through a missing queue.
func TestFinishRetryAfterQueueDetach(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores the directory permission that makes the write fail")
	}
	dir := t.TempDir()
	queue, err := eventqueue.Open(filepath.Join(dir, "events.json"))
	if err != nil {
		t.Fatal(err)
	}
	runner := &fakeRunner{started: make(chan string, 1), release: make(chan struct{}), result: "done"}
	m := NewManager(runner)
	defer m.Close()
	if err := m.SetDeliveryQueue(queue); err != nil {
		t.Fatal(err)
	}
	task, err := m.Create("open the app")
	if err != nil {
		t.Fatal(err)
	}
	<-runner.started
	// Writes fail from now on, so the finish enters its retry loop.
	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatal(err)
	}
	defer os.Chmod(dir, 0o700)
	close(runner.release)
	time.Sleep(100 * time.Millisecond)
	if got, _ := m.Query(task.ID); got.Status.terminal() {
		t.Fatalf("finish was not retried: %+v", got)
	}
	if err := m.SetDeliveryQueue(nil); err != nil {
		t.Fatal(err)
	}
	waitForStatus(t, m, task.ID, StatusCompleted)
	if terminal := m.DrainTerminalTasks(); len(terminal) != 1 || terminal[0].Result != "done" {
		t.Fatalf("terminal = %+v", terminal)
	}
}

// A result retried after its queue was replaced, for example by a history
// clear, settles in memory instead of writing into the new queue.
func TestFinishRetryDoesNotWriteIntoAReplacementQueue(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores the directory permission that makes the write fail")
	}
	dir := t.TempDir()
	queue, err := eventqueue.Open(filepath.Join(dir, "events.json"))
	if err != nil {
		t.Fatal(err)
	}
	runner := &fakeRunner{started: make(chan string, 1), release: make(chan struct{}), result: "done"}
	m := NewManager(runner)
	defer m.Close()
	if err := m.SetDeliveryQueue(queue); err != nil {
		t.Fatal(err)
	}
	task, err := m.Create("open the app")
	if err != nil {
		t.Fatal(err)
	}
	<-runner.started
	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatal(err)
	}
	defer os.Chmod(dir, 0o700)
	close(runner.release)
	time.Sleep(100 * time.Millisecond)
	replacement, err := eventqueue.Open(filepath.Join(t.TempDir(), "events.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := m.SetDeliveryQueue(replacement); err != nil {
		t.Fatal(err)
	}
	waitForStatus(t, m, task.ID, StatusCompleted)
	if pending := replacement.ListPending(); len(pending) != 0 {
		t.Fatalf("the old result was written into the replacement queue: %+v", pending)
	}
}
