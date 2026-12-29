package agenttask

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"testing/synctest"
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

func TestReopenStartsRetiredTakeoverContinuationOnce(t *testing.T) {
	path := filepath.Join(t.TempDir(), "events.json")
	open := func() *eventqueue.Queue {
		t.Helper()
		q, err := eventqueue.Open(path)
		if err != nil {
			t.Fatal(err)
		}
		return q
	}
	q := open()
	old := Task{ID: "original", Request: Request{Kind: KindBackground, Prompt: "download statement"}, Takeover: &Takeover{Type: TakeoverUserAction, Instruction: "Sign in."}}
	if err := q.Publish(finishedEvent(old), takeoverEvent(old)); err != nil {
		t.Fatal(err)
	}
	build := func(kind Kind, prompt string) Request {
		return Request{Kind: kind, Prompt: prompt, Material: "runtime context"}
	}
	next := Task{ID: "continuation", CreatedAt: time.Now().UTC(), Request: old.resume("signed in", build)}
	data, err := json.Marshal(continuation{Task: next, Cause: Cause{TurnID: "turn"}})
	if err != nil {
		t.Fatal(err)
	}
	// Reopen the installed snapshot before the original owner could claim it.
	if err := q.WithdrawWithCheckpoint(continuationKey, data, FinishedEventID(old.ID), TakeoverEventID(old.ID)); err != nil {
		t.Fatal(err)
	}
	runner := &fakeRunner{started: make(chan string, 2), result: "done"}
	m := NewManager(runner)
	defer m.Close()
	var recovered Task
	m.SetLifecycleObserver(func(task Task, phase string) {
		if phase == "recovered" {
			recovered = task
		}
	})
	if err := m.AttachDeliveryQueue(open(), build); err != nil {
		t.Fatal(err)
	}
	if recovered.ID != next.ID || !recovered.CreatedAt.Equal(next.CreatedAt) {
		t.Fatal("recovery did not announce the checkpointed task and its original creation time")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	task, err := m.Wait(ctx, next.ID)
	if err != nil || task.Status != StatusCompleted || task.Cause.TurnID != "turn" || task.Resume == nil || task.Resume.TaskID != old.ID {
		t.Fatalf("recovered task = %+v, err = %v", task, err)
	}
	if len(runner.started) != 1 || <-runner.started != next.Resume.Answer {
		t.Fatal("worker did not receive the original answer once")
	}
	reopened := open()
	if reopened.Checkpoints()[continuationKey] != nil || len(reopened.ListPending()) != 1 || reopened.ListPending()[0].ID != FinishedEventID(next.ID) {
		t.Fatal("reopen should only deliver the new result")
	}
}

func TestCommittedAnswerRetriesClaimWithoutReopen(t *testing.T) {
	path := filepath.Join(t.TempDir(), "events.json")
	q, err := eventqueue.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	old := Task{ID: "original", Request: Request{Kind: KindBackground, Prompt: "download statement"}, Takeover: &Takeover{Type: TakeoverUserAction, Instruction: "Sign in."}}
	if err := q.Publish(takeoverEvent(old)); err != nil {
		t.Fatal(err)
	}
	runner := &fakeRunner{started: make(chan string, 2), result: "done"}
	m := NewManager(runner)
	defer m.Close()
	if err := m.SetDeliveryQueue(q); err != nil {
		t.Fatal(err)
	}
	// Block rename after settlement but before the first claim attempt.
	m.SetLifecycleObserver(func(_ Task, phase string) {
		if phase == "queued" {
			if err := os.Rename(path, path+".saved"); err != nil {
				t.Fatal(err)
			}
			if err := os.Mkdir(path, 0700); err != nil {
				t.Fatal(err)
			}
		}
	})
	next, err := m.ContinueTakeover(old.ID, "signed in", Cause{}, func(kind Kind, prompt string) Request {
		return Request{Kind: kind, Prompt: prompt}
	})
	if err != nil || next.Status != StatusQueued || q.Checkpoints()[continuationKey] == nil {
		t.Fatalf("answer not queued for retry: %+v, %v", next, err)
	}
	func() {
		m.mu.Lock()
		defer m.mu.Unlock()
		if len(m.takeRunnableLocked()) != 0 || len(runner.started) != 0 || m.tasks[next.ID].inFlight {
			t.Fatal("dispatched before claim")
		}
		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(path+".saved", path); err != nil {
			t.Fatal(err)
		}
	}()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	task, err := m.Wait(ctx, next.ID)
	if err != nil || task.Status != StatusCompleted || len(runner.started) != 1 || q.Checkpoints()[continuationKey] != nil {
		t.Fatalf("retry did not complete once: %+v, %v", task, err)
	}
}

func TestRecoveryReleasesReplacedWaiters(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m := NewManager(&fakeRunner{})
		defer m.Close()
		m.Suspend()
		task := Task{ID: "continuation", Status: StatusQueued}
		m.mu.Lock()
		m.tasks[task.ID] = &entry{task: task, finishing: true}
		m.mu.Unlock()
		results := make(chan error, 2)
		for range cap(results) {
			go func() { _, err := m.Wait(t.Context(), task.ID); results <- err }()
		}
		synctest.Wait()
		m.mu.Lock()
		m.enqueueLocked(task, true)
		m.mu.Unlock()
		synctest.Wait()
		for range cap(results) {
			select {
			case err := <-results:
				if err != ErrTaskReplaced {
					t.Fatalf("wait returned %v", err)
				}
			default:
				t.Fatal("waiter still blocked after replacement")
			}
		}
	})
}

// A continuation whose record could not be removed is still on disk when the
// queue reopens. It must run only if Suspend stopped it, not the user.
func TestReattachRunsOnlyContinuationsTheUserDidNotCancel(t *testing.T) {
	for name, tc := range map[string]struct {
		cancel    func(*Manager, string)
		detached  func(*Manager) // Runs between Suspend and the next queue.
		runs      int
		announced bool
	}{
		"suspended":                {runs: 1, announced: true},
		"cancelled":                {cancel: func(m *Manager, id string) { _, _ = m.CancelUnfinished(id) }, announced: true},
		"stop all":                 {cancel: func(m *Manager, _ string) { m.CancelAll() }},
		"stop all while suspended": {detached: func(m *Manager) { m.CancelAll() }},
	} {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "events.json")
			open := func() *eventqueue.Queue {
				t.Helper()
				q, err := eventqueue.Open(path)
				if err != nil {
					t.Fatal(err)
				}
				return q
			}
			q := open()
			old := Task{ID: "original", Request: Request{Kind: KindBackground, Prompt: "download statement"}, Takeover: &Takeover{Type: TakeoverUserAction, Instruction: "Sign in."}}
			if err := q.Publish(takeoverEvent(old)); err != nil {
				t.Fatal(err)
			}
			runner := &fakeRunner{started: make(chan string, 2), result: "done"}
			m := NewManager(runner)
			defer m.Close()
			if err := m.SetDeliveryQueue(q); err != nil {
				t.Fatal(err)
			}
			// Block every rename once the answer has been accepted.
			blocked := false
			m.SetLifecycleObserver(func(_ Task, phase string) {
				if phase != "queued" || blocked {
					return
				}
				blocked = true
				if err := os.Rename(path, path+".saved"); err != nil {
					t.Error(err)
				}
				if err := os.Mkdir(path, 0700); err != nil {
					t.Error(err)
				}
			})
			build := func(kind Kind, prompt string) Request { return Request{Kind: kind, Prompt: prompt} }
			next, err := m.ContinueTakeover(old.ID, "signed in", Cause{}, build)
			if err != nil {
				t.Fatal(err)
			}
			// The saved record still holds the first goal.
			if _, err := m.Update(next.ID, "download both statements"); err == nil {
				t.Fatal("accepted a goal that a restart would lose")
			}
			if tc.cancel != nil {
				tc.cancel(m, next.ID)
			}
			m.Suspend()
			if tc.detached != nil {
				tc.detached(m)
			}
			if err := os.Remove(path); err != nil {
				t.Fatal(err)
			}
			if err := os.Rename(path+".saved", path); err != nil {
				t.Fatal(err)
			}
			q = open()
			if q.Checkpoints()[continuationKey] == nil {
				t.Fatal("setup: the record was removed while writes were blocked")
			}
			if err := m.AttachDeliveryQueue(q, build); err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			task, err := m.Wait(ctx, next.ID)
			want := StatusCancelled
			if tc.runs > 0 {
				want = StatusCompleted
			}
			if err != nil || task.Status != want || len(runner.started) != tc.runs {
				t.Fatalf("status = %s, runs = %d, err = %v; want %s, %d", task.Status, len(runner.started), err, want, tc.runs)
			}
			reopened := open()
			if reopened.Checkpoints()[continuationKey] != nil {
				t.Fatal("the continuation can still be recovered")
			}
			if got := len(reopened.ListPending()) == 1; got != tc.announced {
				t.Fatalf("announced = %t, want %t", got, tc.announced)
			}
		})
	}
}

// Suspend waits for running work. A claim retried meanwhile must not use up the
// record of a continuation that Suspend already stopped.
func TestClaimRetryDuringSuspendKeepsTheAnswer(t *testing.T) {
	path := filepath.Join(t.TempDir(), "events.json")
	synctest.Test(t, func(t *testing.T) {
		q, err := eventqueue.Open(path)
		if err != nil {
			t.Fatal(err)
		}
		old := Task{ID: "original", Request: Request{Kind: KindBackground, Prompt: "download statement"}, Takeover: &Takeover{Type: TakeoverUserAction, Instruction: "Sign in."}}
		if err := q.Publish(takeoverEvent(old)); err != nil {
			t.Fatal(err)
		}
		release := make(chan struct{})
		m := NewManager(runnerFunc(func(context.Context) { <-release }))
		defer m.Close()
		if err := m.SetDeliveryQueue(q); err != nil {
			t.Fatal(err)
		}
		if _, err := m.Create("slow to stop"); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		// Fail only the first claim, before its rename.
		blocked := false
		m.SetLifecycleObserver(func(_ Task, phase string) {
			if phase == "queued" && !blocked {
				blocked = true
				if err := errors.Join(os.Rename(path, path+".saved"), os.Mkdir(path, 0700)); err != nil {
					t.Error(err)
				}
			}
		})
		if _, err := m.ContinueTakeover(old.ID, "signed in", Cause{}, func(kind Kind, prompt string) Request {
			return Request{Kind: kind, Prompt: prompt}
		}); err != nil {
			t.Fatal(err)
		}
		if err := errors.Join(os.Remove(path), os.Rename(path+".saved", path)); err != nil {
			t.Fatal(err)
		}
		done := make(chan struct{})
		go func() { defer close(done); m.Suspend() }()
		time.Sleep(3 * time.Second)
		close(release)
		<-done
		reopened, err := eventqueue.Open(path)
		if err != nil {
			t.Fatal(err)
		}
		if reopened.Checkpoints()[continuationKey] == nil {
			t.Fatal("the claim retry used up the accepted answer")
		}
	})
}
