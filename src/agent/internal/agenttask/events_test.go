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

func TestProgressFollowsAppliedGoalUntilTaskStops(t *testing.T) {
	for _, terminal := range []Status{StatusCompleted, StatusCancelled} {
		t.Run(string(terminal), func(t *testing.T) {
			q, err := eventqueue.Open("")
			if err != nil {
				t.Fatal(err)
			}
			runner := &steerAwareRunner{started: make(chan recordedRun, 1), results: make(chan string, 1)}
			m := NewManager(runner)
			defer m.Close()
			if err := m.SetDeliveryQueue(q); err != nil {
				t.Fatal(err)
			}
			task, err := m.Submit(Request{Prompt: "find the order", AllowCommentary: true})
			if err != nil {
				t.Fatal(err)
			}
			run := <-runner.started
			report := func(text string) { m.recordStep(task.ID, Step{Kind: "progress", Detail: text}) }
			milestone := func() eventqueue.Event {
				t.Helper()
				pending := q.ListPending()
				if len(pending) != 1 || pending[0].Kind != EventProgress {
					t.Fatalf("expected one milestone: %+v", pending)
				}
				return pending[0].Event
			}
			report("searching")
			first := milestone()
			report("found it")
			report("searching")
			if _, ok := m.ResolveProgress(first); ok {
				t.Fatal("repeated text revived a superseded event")
			}
			old := milestone()
			m.recordStep(task.ID, Step{Kind: "progress", Detail: "first order shipped", Announce: true})
			before := q.ListPending()
			if len(before) != 2 {
				t.Fatalf("expected quiet progress and a spoken finding: %+v", before)
			}
			if _, err := m.ApplyDelegation(nil, task.ID, &Request{Prompt: "find a different order", AllowCommentary: true}); err != nil {
				t.Fatal(err)
			}
			report("old goal")
			if _, ok := m.ResolveProgress(before[1].Event); ok {
				t.Fatal("old commentary survived goal revision")
			}
			if _, ok := m.ResolveProgress(old); ok || len(q.ListPending()) != 0 {
				t.Fatal("goal update left obsolete progress deliverable")
			}
			steer, ok := run.steerProvider(t.Context())
			if !ok {
				t.Fatal("missing updated goal")
			}
			run.acknowledgeSteer(steer)
			report("searching")
			current := milestone()
			if got, ok := m.ResolveProgress(current); !ok || got.GoalRevision != 2 || got.Progress != "searching" {
				t.Fatalf("new goal progress = %+v, %v", got, ok)
			}
			if terminal == StatusCancelled {
				m.recordStep(task.ID, Step{Kind: "progress", Detail: "second order shipped", Announce: true})
				if _, _, err := m.Cancel(task.ID); err != nil {
					t.Fatal(err)
				}
			} else {
				runner.results <- "done"
			}
			if got, err := m.Wait(t.Context(), task.ID); err != nil || got.Status != terminal {
				t.Fatalf("terminal = %+v, %v", got, err)
			}
			pending := q.ListPending()
			if _, ok := m.ResolveProgress(current); ok || len(pending) != 1 || pending[0].ID != FinishedEventID(task.ID) {
				t.Fatalf("expected only the terminal outcome: %+v", pending)
			}
		})
	}
}

func TestCancelAllWithdrawsCommentaryDuringFinishRetry(t *testing.T) {
	path := filepath.Join(t.TempDir(), "events.json")
	queue, err := eventqueue.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	// A directory in place of the queue file prevents the terminal rename.
	if err := os.Mkdir(path, 0o700); err != nil {
		t.Fatal(err)
	}
	runner := &fakeRunner{started: make(chan string, 1), release: make(chan struct{}), result: "done"}
	m := NewManager(runner)
	defer m.Close()
	if err := m.SetDeliveryQueue(queue); err != nil {
		t.Fatal(err)
	}
	task, err := m.Submit(Request{Prompt: "check orders", AllowCommentary: true})
	if err != nil {
		t.Fatal(err)
	}
	<-runner.started
	m.recordStep(task.ID, Step{Kind: "progress", Detail: "first order shipped", Announce: true})
	close(runner.release)
	m.runs.Wait()
	pending := queue.ListPending()
	if len(pending) != 1 || pending[0].Kind != EventProgress {
		t.Fatalf("expected only the finding while the finish retries: %+v", pending)
	}
	m.CancelAll()
	if _, ok := m.ResolveProgress(pending[0].Event); ok || len(queue.ListPending()) != 0 {
		t.Fatal("voice stop left commentary pending during finish retry")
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
