package agenttask

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sync"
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
// while the manager stays open for the next queue: a waiting action stays in
// its checkpoint, all other work is cancelled, silent recaps included, with
// visible outcomes recorded before the queue is released, and nothing starts
// until a queue is attached again.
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
	if task, _ := m.Query(recap.ID); task.Status != StatusCancelled {
		t.Fatalf("silent work after suspend = %s", task.Status)
	}
	close(blocking.release)
	queued, err := m.Submit(Request{Kind: KindRecap, Prompt: "recap after clear", Silent: true})
	if err != nil {
		t.Fatalf("suspended manager rejected work: %v", err)
	}
	// Wait until the dispatcher processes the submit signal and settles idle
	// while suspended, then confirm the queued task never started.
	waitDispatcherIdle := func() {
		t.Helper()
		deadline := time.Now().Add(time.Second)
		for len(m.pendingChanged) > 0 {
			if time.Now().After(deadline) {
				t.Fatal("dispatcher did not drain pending signal")
			}
			time.Sleep(time.Millisecond)
		}
	}
	waitDispatcherIdle()
	m.signalPending()
	waitDispatcherIdle()
	m.runs.Wait()
	if task, ok := m.Query(queued.ID); !ok || task.Status != StatusQueued {
		t.Fatalf("suspended task status = %+v ok=%t, want queued", task, ok)
	}
	select {
	case prompt := <-blocking.started:
		t.Fatalf("%q started while the manager was suspended", prompt)
	default:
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
	if err := m.SetDeliveryQueue(reopened); err != nil {
		t.Fatal(err)
	}
	if task, ok := m.Query(paused.ID); !ok || task.PendingUserAction == nil {
		t.Fatalf("waiting action was not restored: %+v ok=%t", task, ok)
	}
	waitForStatus(t, m, queued.ID, StatusCompleted)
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

type taskActionRunner func(context.Context, Task, string) (string, error)

func (r taskActionRunner) Run(ctx context.Context, task Task, prompt string) (string, error) {
	return r(ctx, task, prompt)
}

// A runner that published its action is still tearing down. Suspend waits for
// it before the task leaves memory, so the checkpoint restored on reattach
// never runs beside the original runner.
func TestSuspendWaitsForARunnerStillLeavingItsAction(t *testing.T) {
	path := filepath.Join(t.TempDir(), "events.json")
	queue, err := eventqueue.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	published, release := make(chan struct{}), make(chan struct{})
	releaseRunner := sync.OnceFunc(func() { close(release) })
	m := NewManager(durableActionTestRunner(func(ctx context.Context, _ string) (string, error) {
		if err := UserActionPublisherFromContext(ctx)(UserAction{Reason: "authentication"}); err != nil {
			return "", err
		}
		close(published)
		<-release
		return "", nil
	}))
	defer m.Close()
	// Deferred calls run last-in first-out: release before Close waits.
	defer releaseRunner()
	if err := m.SetDeliveryQueue(queue); err != nil {
		t.Fatal(err)
	}
	task, err := m.Create("sign in")
	if err != nil {
		t.Fatal(err)
	}
	<-published
	suspended := make(chan struct{})
	go func() { m.Suspend(); close(suspended) }()
	select {
	case <-suspended:
		t.Fatal("Suspend released the task while its runner was still running")
	case <-time.After(150 * time.Millisecond):
	}
	releaseRunner()
	select {
	case <-suspended:
	case <-time.After(3 * time.Second):
		t.Fatal("Suspend did not finish after the runner returned")
	}
	if _, ok := m.Query(task.ID); ok {
		t.Fatal("the waiting task stayed in memory instead of its checkpoint")
	}
	reopened, err := eventqueue.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := m.SetDeliveryQueue(reopened); err != nil {
		t.Fatal(err)
	}
	if got, ok := m.Query(task.ID); !ok || got.PendingUserAction == nil {
		t.Fatalf("waiting action was not restored: %+v ok=%t", got, ok)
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

// A paused task keeps its explicit definition across a restart; the public
// task view still omits the system prompt.
func TestWaitingActionKeepsTheTaskDefinition(t *testing.T) {
	path := filepath.Join(t.TempDir(), "events.json")
	resumed := make(chan Task, 1)
	runner := taskActionRunner(func(ctx context.Context, task Task, prompt string) (string, error) {
		if prompt == "open the app" {
			return "", UserActionPublisherFromContext(ctx)(UserAction{Reason: "authentication"})
		}
		resumed <- task
		return "done", nil
	})
	open := func() *Manager {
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
		return m
	}
	m := open()
	task, err := m.Submit(Request{Kind: KindGUI, Prompt: "open the app", SystemPrompt: "custom agent", MaxIterations: 7, MaxTokens: 900})
	if err != nil {
		t.Fatal(err)
	}
	waiting := waitForPendingUserAction(t, m, task.ID)
	m.Close()
	m = open()
	if _, err := m.ContinueAction(task.ID, waiting.PendingUserAction.ID, waiting.GoalRevision, "signed in"); err != nil {
		t.Fatal(err)
	}
	select {
	case got := <-resumed:
		if got.SystemPrompt != "custom agent" || got.MaxIterations != 7 || got.MaxTokens != 900 {
			t.Fatalf("restored definition = %q iterations=%d tokens=%d", got.SystemPrompt, got.MaxIterations, got.MaxTokens)
		}
	case <-time.After(time.Second):
		t.Fatal("restored task did not resume")
	}
}

// A caller already waiting on a task that Suspend left to its checkpoint is
// woken when the restored task completes.
func TestWaitFollowsATaskRestoredFromItsCheckpoint(t *testing.T) {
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
	task, err := m.Create("open the app")
	if err != nil {
		t.Fatal(err)
	}
	waiting := waitForPendingUserAction(t, m, task.ID)
	result := make(chan Task, 1)
	go func() {
		got, _ := m.Wait(context.Background(), task.ID)
		result <- got
	}()
	deadline := time.Now().Add(time.Second)
	for {
		m.mu.RLock()
		registered := m.tasks[task.ID] != nil && m.tasks[task.ID].done != nil
		m.mu.RUnlock()
		if registered {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("Wait did not register completion channel before Suspend")
		}
		time.Sleep(time.Millisecond)
	}
	m.Suspend()
	reopened, err := eventqueue.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := m.SetDeliveryQueue(reopened); err != nil {
		t.Fatal(err)
	}
	if _, err := m.ContinueAction(task.ID, waiting.PendingUserAction.ID, waiting.GoalRevision, "signed in"); err != nil {
		t.Fatal(err)
	}
	select {
	case got := <-result:
		if got.Status != StatusCompleted {
			t.Fatalf("waiter saw %+v, want the restored task's completion", got)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("the waiter was not woken by the restored task")
	}
}

// A failed queue restore keeps dispatch paused and preserves released waiters
// so a subsequent valid attach can still restore and complete the task.
func TestFailedSetDeliveryQueueKeepsPausedAndPreservesWaiters(t *testing.T) {
	dir := t.TempDir()
	goodPath := filepath.Join(dir, "good.json")
	goodQueue, err := eventqueue.Open(goodPath)
	if err != nil {
		t.Fatal(err)
	}
	m := NewManager(checkpointActionRunner{resumed: make(chan string, 2)})
	defer m.Close()
	if err := m.SetDeliveryQueue(goodQueue); err != nil {
		t.Fatal(err)
	}
	task, err := m.Create("open the app")
	if err != nil {
		t.Fatal(err)
	}
	waiting := waitForPendingUserAction(t, m, task.ID)
	waitResult := make(chan struct {
		task Task
		err  error
	}, 1)
	go func() {
		got, waitErr := m.Wait(context.Background(), task.ID)
		waitResult <- struct {
			task Task
			err  error
		}{got, waitErr}
	}()
	deadline := time.Now().Add(time.Second)
	for {
		m.mu.RLock()
		registered := m.tasks[task.ID] != nil && m.tasks[task.ID].done != nil
		m.mu.RUnlock()
		if registered {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("Wait did not register completion channel")
		}
		time.Sleep(time.Millisecond)
	}
	m.Suspend()
	queued, err := m.Submit(Request{Kind: KindRecap, Prompt: "recap while paused", Silent: true})
	if err != nil {
		t.Fatal(err)
	}
	badQueue, err := eventqueue.Open(filepath.Join(dir, "bad.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := badQueue.PublishWithCheckpoint(eventqueue.Event{ID: "bad", Kind: EventUserAction, Version: 1, Payload: json.RawMessage(`{}`)}, actionCheckpointPrefix+"broken", json.RawMessage(`{}`)); err != nil {
		t.Fatal(err)
	}
	if err := m.SetDeliveryQueue(badQueue); err == nil {
		t.Fatal("malformed checkpoint did not fail SetDeliveryQueue")
	}
	m.mu.RLock()
	stillPaused := m.paused
	waitersKept := m.releasedWaits[task.ID] != nil
	m.mu.RUnlock()
	if !stillPaused || !waitersKept {
		t.Fatalf("after failed restore: paused=%t waitersKept=%t, want both true", stillPaused, waitersKept)
	}
	if got, _ := m.Query(queued.ID); got.Status != StatusQueued {
		t.Fatalf("queued recap started after failed restore: %s", got.Status)
	}
	reopened, err := eventqueue.Open(goodPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := m.SetDeliveryQueue(reopened); err != nil {
		t.Fatal(err)
	}
	if _, err := m.ContinueAction(task.ID, waiting.PendingUserAction.ID, waiting.GoalRevision, "signed in"); err != nil {
		t.Fatal(err)
	}
	select {
	case got := <-waitResult:
		if got.err != nil || got.task.Status != StatusCompleted {
			t.Fatalf("waiter after recovery = %+v err=%v, want completed", got.task, got.err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("waiter was not woken after valid queue attach")
	}
}
