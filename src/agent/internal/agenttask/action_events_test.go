package agenttask

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"aico-agent/internal/eventqueue"
)

type checkpointActionRunner struct {
	resumed chan string
}

func (r checkpointActionRunner) Run(ctx context.Context, _ Task, prompt string) (string, error) {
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

func (r *contextBoundActionRunner) ValidateBackendContext(_ string, sessionID string) error {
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

type durableActionTestRunner func(context.Context, string) (string, error)

func (r durableActionTestRunner) Run(ctx context.Context, _ Task, prompt string) (string, error) {
	return r(ctx, prompt)
}

func TestLatePromptCompletionDoesNotRestoreCancelledTask(t *testing.T) {
	path := filepath.Join(t.TempDir(), "events.json")
	q, err := eventqueue.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	m := NewManager(durableActionTestRunner(func(ctx context.Context, _ string) (string, error) {
		return "", UserActionPublisherFromContext(ctx)(UserAction{Reason: "authentication"})
	}))
	defer m.Close()
	if err := m.SetDeliveryQueue(q); err != nil {
		t.Fatal(err)
	}
	task, err := m.Create("sign in")
	if err != nil {
		t.Fatal(err)
	}
	waiting := waitForPendingUserAction(t, m, task.ID)
	if _, _, err := m.Cancel(task.ID); err != nil {
		t.Fatal(err)
	}
	waitForStatus(t, m, task.ID, StatusCancelled)
	if err := m.MarkActionPrompted(task.ID, waiting.PendingUserAction.ID); err != nil {
		t.Fatal(err)
	}
	m.Close()

	q, err = eventqueue.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	restarted := NewManager(nil)
	defer restarted.Close()
	if err := restarted.SetDeliveryQueue(q); err != nil {
		t.Fatal(err)
	}
	got, ok := restarted.Query(task.ID)
	if !ok || got.Status != StatusCancelled || got.PendingUserAction != nil {
		t.Fatalf("restored task = %+v, found = %t", got, ok)
	}
}

func TestShutdownPreservesConfirmedActionWhileOriginalRunFinishes(t *testing.T) {
	for _, explicitlyCancel := range []bool{false, true} {
		name := "shutdown"
		if explicitlyCancel {
			name = "explicit cancellation before shutdown"
		}
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "events.json")
			resumed := make(chan string, 1)
			open := func(runner Runner) (*Manager, *eventqueue.Queue) {
				t.Helper()
				q, err := eventqueue.Open(path)
				if err != nil {
					t.Fatal(err)
				}
				m := NewManager(runner)
				t.Cleanup(m.Close)
				if err := m.SetDeliveryQueue(q); err != nil {
					t.Fatal(err)
				}
				return m, q
			}
			m, q := open(durableActionTestRunner(func(ctx context.Context, _ string) (string, error) {
				if err := UserActionPublisherFromContext(ctx)(UserAction{Reason: "authentication"}); err != nil {
					return "", err
				}
				<-ctx.Done()
				return "", ctx.Err()
			}))
			task, err := m.Create("sign in")
			if err != nil {
				t.Fatal(err)
			}
			waiting := waitForPendingUserAction(t, m, task.ID)
			actionID := waiting.PendingUserAction.ID
			if _, err := m.ContinueAction(task.ID, actionID, waiting.GoalRevision, "signed in"); err != nil {
				t.Fatal(err)
			}
			if err := q.Ack(actionID); err != nil {
				t.Fatal(err)
			}
			updated, err := m.Update(task.ID, "verify the account")
			if err != nil {
				t.Fatal(err)
			}
			if explicitlyCancel {
				if _, _, err := m.Cancel(task.ID); err != nil {
					t.Fatal(err)
				}
			}
			m.Close()

			restarted, _ := open(durableActionTestRunner(func(_ context.Context, prompt string) (string, error) {
				resumed <- prompt
				return "done", nil
			}))
			if explicitlyCancel {
				got, ok := restarted.Query(task.ID)
				if !ok || got.Status != StatusCancelled {
					t.Fatalf("restored explicitly cancelled task = %+v, found = %t", got, ok)
				}
				return
			}
			select {
			case prompt := <-resumed:
				want := "signed in\n\n" + formatUpdatedTaskPrompt(task.Prompt, updated.Prompt)
				if prompt != want {
					t.Fatalf("resume prompt = %q, want %q", prompt, want)
				}
				got := waitForStatus(t, restarted, task.ID, StatusCompleted)
				if got.Prompt != updated.Prompt || got.GoalRevision != updated.GoalRevision {
					t.Fatalf("resumed goal = %q at revision %d, want %q at revision %d", got.Prompt, got.GoalRevision, updated.Prompt, updated.GoalRevision)
				}
			case <-time.After(time.Second):
				t.Fatal("confirmed task did not resume after restart")
			}
		})
	}
}

// Suspending the shared manager does what closing a per-session manager did,
// while the manager and its silent work keep running: a waiting action stays
// in its checkpoint for the next queue, and other visible work is cancelled
// with its outcome recorded before the queue is released.
func TestSuspendReleasesTheQueueAndKeepsWaitingActions(t *testing.T) {
	path := filepath.Join(t.TempDir(), "events.json")
	queue, err := eventqueue.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	runner := checkpointActionRunner{resumed: make(chan string, 1)}
	m := NewManager(runner)
	defer m.Close()
	if err := m.SetDeliveryQueue(queue); err != nil {
		t.Fatal(err)
	}
	changed := queue.Subscribe()
	paused, err := m.Create("open the app")
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-changed:
	case <-time.After(time.Second):
		t.Fatal("action was not published")
	}
	blocking := &fakeRunner{started: make(chan string, 1), release: make(chan struct{})}
	m.SetRunner(blocking)
	running, err := m.Submit(Request{Kind: KindBackground, Prompt: "long work"})
	if err != nil {
		t.Fatal(err)
	}
	<-blocking.started
	recap, err := m.Submit(Request{Kind: KindRecap, Prompt: "recap", Silent: true})
	if err != nil {
		t.Fatal(err)
	}
	<-blocking.started

	m.Suspend()
	if m.DeliveryQueue() != nil {
		t.Fatal("queue still attached")
	}
	if task, _ := m.Query(running.ID); task.Status != StatusCancelled {
		t.Fatalf("visible work after suspend = %s", task.Status)
	}
	if _, ok := m.Query(paused.ID); ok {
		t.Fatal("a waiting action stayed in memory instead of its checkpoint")
	}
	if task, _ := m.Query(recap.ID); task.Status != StatusRunning {
		t.Fatalf("silent work after suspend = %s", task.Status)
	}
	close(blocking.release)
	if _, err := m.Create("still accepting work"); err != nil {
		t.Fatalf("suspended manager rejected work: %v", err)
	}

	reopened, err := eventqueue.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	var cancelledRecorded bool
	for _, event := range reopened.ListPending() {
		if task, ok := DecodeFinished(event.Event); ok && task.ID == running.ID && task.Status == StatusCancelled {
			cancelledRecorded = true
		}
	}
	if !cancelledRecorded {
		t.Fatal("the cancelled outcome was not recorded before the queue was released")
	}
	m.SetRunner(runner)
	if err := m.SetDeliveryQueue(reopened); err != nil {
		t.Fatal(err)
	}
	if task, ok := m.Query(paused.ID); !ok || task.PendingUserAction == nil {
		t.Fatalf("waiting action was not restored: %+v ok=%t", task, ok)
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
