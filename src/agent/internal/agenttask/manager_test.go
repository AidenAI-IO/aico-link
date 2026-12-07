package agenttask

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"aico-agent/internal/stream"
)

type fakeRunner struct {
	mu           sync.Mutex
	started      chan string
	release      chan struct{}
	result       string
	err          error
	cancelResult string
}

type recordedRun struct {
	prompt            string
	steerProvider     func(context.Context) (SteerMessage, bool)
	interruptProvider func() <-chan struct{}
	acknowledgeSteer  func(SteerMessage)
}

type steerAwareRunner struct {
	started chan recordedRun
	results chan string
}

func (r *steerAwareRunner) Run(ctx context.Context, _ Task, prompt string) (string, error) {
	r.started <- recordedRun{
		prompt:            prompt,
		steerProvider:     SteerProviderFromContext(ctx),
		interruptProvider: SteerInterruptFromContext(ctx),
		acknowledgeSteer:  SteerAcknowledgerFromContext(ctx),
	}
	select {
	case result := <-r.results:
		return result, nil
	case <-ctx.Done():
		return "", ctx.Err()
	}
}

func (r *fakeRunner) Run(ctx context.Context, _ Task, prompt string) (string, error) {
	if r.started != nil {
		r.started <- prompt
	}
	if r.release != nil {
		select {
		case <-r.release:
		case <-ctx.Done():
			return r.cancelResult, ctx.Err()
		}
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.result, r.err
}

func TestManagerCompletesQueuedTask(t *testing.T) {
	runner := &fakeRunner{started: make(chan string, 1), release: make(chan struct{}), result: "done"}
	manager := newManager(runner, 4, time.Now)
	defer manager.Close()

	task, err := manager.Create("operate the device")
	if err != nil {
		t.Fatal(err)
	}
	if task.Status != StatusQueued {
		t.Fatalf("initial status = %q, want queued", task.Status)
	}
	select {
	case got := <-runner.started:
		if got != task.Prompt {
			t.Fatalf("runner input = %q, want %q", got, task.Prompt)
		}
	case <-time.After(time.Second):
		t.Fatal("task did not start")
	}
	close(runner.release)
	waitForStatus(t, manager, task.ID, StatusCompleted)

	terminal := waitForTerminalTasks(t, manager)
	if len(terminal) != 1 || terminal[0].ID != task.ID || terminal[0].Result != "done" {
		t.Fatalf("terminal tasks = %+v", terminal)
	}
	if terminal[0].Kind != KindGUI {
		t.Fatalf("terminal kind = %q, want gui", terminal[0].Kind)
	}
}

func TestManagerRunsCompatibleKindsTogether(t *testing.T) {
	runner := &fakeRunner{started: make(chan string, 8), release: make(chan struct{})}
	manager := newManager(runner, 8, time.Now)
	defer manager.Close()

	for _, spec := range []struct {
		kind   Kind
		prompt string
	}{
		{KindGUI, "gui-1"},
		{KindRecap, "recap-1"},
		{KindBackground, "bg-1"},
		{KindBackground, "bg-2"},
		{KindGUI, "gui-2"},
		{KindRecap, "recap-2"},
	} {
		if _, err := manager.Submit(Request{Kind: spec.kind, Prompt: spec.prompt}); err != nil {
			t.Fatal(err)
		}
	}

	started := map[string]bool{}
	deadline := time.After(time.Second)
	for len(started) < 4 {
		select {
		case prompt := <-runner.started:
			started[prompt] = true
		case <-deadline:
			t.Fatalf("started %v", started)
		}
	}
	for _, prompt := range []string{"gui-1", "recap-1", "bg-1", "bg-2"} {
		if !started[prompt] {
			t.Fatalf("started %v, missing %s", started, prompt)
		}
	}
	select {
	case prompt := <-runner.started:
		t.Fatalf("incompatible task started early: %q", prompt)
	case <-time.After(30 * time.Millisecond):
	}

	close(runner.release)
	for len(started) < 6 {
		select {
		case prompt := <-runner.started:
			started[prompt] = true
		case <-time.After(time.Second):
			t.Fatalf("remaining tasks stalled, started %v", started)
		}
	}
	if !started["gui-2"] || !started["recap-2"] {
		t.Fatalf("started %v", started)
	}
}

func TestSilentRecapIsNotAnnouncedAndBlocksASecondRecap(t *testing.T) {
	runner := &fakeRunner{started: make(chan string, 1), release: make(chan struct{})}
	manager := newManager(runner, 4, time.Now)
	defer manager.Close()

	task, err := manager.SubmitIfIdle(Request{Kind: KindRecap, Prompt: "consolidate memory", Silent: true})
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-runner.started:
	case <-time.After(time.Second):
		t.Fatal("recap did not start")
	}
	second, err := manager.SubmitIfIdle(Request{Kind: KindRecap, Prompt: "merge notifications", Silent: true})
	if !errors.Is(err, ErrKindBusy) || second.ID != "" {
		t.Fatalf("expected busy kind while running %s, got %+v, err=%v", task.ID, second, err)
	}
	explicit, err := manager.Submit(Request{Kind: KindRecap, Prompt: "drain notifications", Silent: true})
	if err != nil || explicit.ID == task.ID {
		t.Fatalf("expected a separately queued drain, got %+v, err=%v", explicit, err)
	}
	if active := manager.Active(); len(active) != 0 {
		t.Fatalf("silent recaps leaked into Active(): %+v", active)
	}
	if outstanding := manager.Outstanding(); len(outstanding) != 0 {
		t.Fatalf("silent recaps leaked into Outstanding(): %+v", outstanding)
	}
	if err := manager.Reorder(nil); err != nil {
		t.Fatalf("Reorder(nil) failed while silent recap was queued: %v", err)
	}
	if cancelled := manager.CancelAll(); len(cancelled) != 0 {
		t.Fatalf("CancelAll cancelled silent recaps: %+v", cancelled)
	}
	select {
	case prompt := <-runner.started:
		t.Fatalf("second recap started: %q", prompt)
	case <-time.After(30 * time.Millisecond):
	}
	close(runner.release)
	waitForStatus(t, manager, explicit.ID, StatusCompleted)
	completed := waitForStatus(t, manager, task.ID, StatusCompleted)
	if completed.Result != "" && completed.Result != runner.result {
		t.Fatalf("completed = %+v", completed)
	}
	if announced := manager.DrainTerminalTasks(); len(announced) != 0 {
		t.Fatalf("silent recap was announced: %+v", announced)
	}
}

func TestManagerPrunesOldTerminalTasks(t *testing.T) {
	runner := &fakeRunner{result: "done"}
	manager := newManager(runner, 8, time.Now)
	defer manager.Close()

	total := maxRetainedTerminalTasks + 10
	ids := make([]string, 0, total)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	for range total {
		task, err := manager.Submit(Request{Kind: KindRecap, Prompt: "recap", Silent: true})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := manager.Wait(ctx, task.ID); err != nil {
			t.Fatal(err)
		}
		ids = append(ids, task.ID)
	}
	if _, ok := manager.Query(ids[0]); ok {
		t.Fatalf("oldest terminal task %s was not pruned", ids[0])
	}
	if _, ok := manager.Query(ids[len(ids)-1]); !ok {
		t.Fatalf("newest terminal task %s was pruned", ids[len(ids)-1])
	}
}

func TestManagerWaitCancellationDoesNotCancelTask(t *testing.T) {
	runner := &fakeRunner{started: make(chan string, 1), release: make(chan struct{}), result: "done"}
	manager := NewManager(runner)
	defer manager.Close()
	task, err := manager.Create("work")
	if err != nil {
		t.Fatal(err)
	}
	<-runner.started
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := manager.Wait(ctx, task.ID); !errors.Is(err, context.Canceled) {
		t.Fatalf("wait = %v", err)
	}
	close(runner.release)
	ctx, cancel = context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	for range 2 {
		result, err := manager.Wait(ctx, task.ID)
		if err != nil || result.Status != StatusCompleted || result.Result != "done" {
			t.Fatalf("task=%+v err=%v", result, err)
		}
	}
}

// In-process producers classify failures by the runner's error, not its text.
func TestManagerWaitKeepsTheRunnerError(t *testing.T) {
	cause := errors.New("budget exhausted")
	runner := &fakeRunner{started: make(chan string, 1), err: fmt.Errorf("worker: %w", cause)}
	manager := NewManager(runner)
	defer manager.Close()
	task, err := manager.Create("work")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	result, err := manager.Wait(ctx, task.ID)
	if err != nil || result.Status != StatusFailed || !errors.Is(result.Err, cause) || result.Error != "worker: budget exhausted" {
		t.Fatalf("task=%+v err=%v", result, err)
	}
	encoded, err := json.Marshal(result)
	if err != nil || strings.Contains(string(encoded), `"Err"`) {
		t.Fatalf("encoded task exposes the error value: %s (err=%v)", encoded, err)
	}
}

func TestManagerRecordsTaskKind(t *testing.T) {
	runner := &fakeRunner{started: make(chan string, 4), release: make(chan struct{})}
	manager := newManager(runner, 4, time.Now)
	defer manager.Close()

	gui, err := manager.Create("operate the device")
	if err != nil {
		t.Fatal(err)
	}
	if gui.Kind != KindGUI {
		t.Fatalf("default task = kind %q", gui.Kind)
	}
	select {
	case <-runner.started:
	case <-time.After(time.Second):
		t.Fatal("gui task did not start")
	}

	recap, err := manager.Submit(Request{Kind: KindRecap, Prompt: "merge the notifications"})
	if err != nil {
		t.Fatal(err)
	}
	background, err := manager.CreateKind(KindBackground, "summarize the notes")
	if err != nil {
		t.Fatal(err)
	}
	if recap.Kind != KindRecap {
		t.Fatalf("recap task = %+v", recap)
	}
	if background.Kind != KindBackground {
		t.Fatalf("background task = %+v", background)
	}
	omitted, err := manager.CreateKind("", "tap the button")
	if err != nil || omitted.Kind != KindGUI {
		t.Fatalf("omitted kind = %+v, err = %v", omitted, err)
	}

	if _, err := manager.CreateKind("device", "work"); err == nil {
		t.Fatal("unknown kind accepted")
	}

	updated, err := manager.Update(recap.ID, "merge the new notifications")
	if err != nil {
		t.Fatal(err)
	}
	if updated.Kind != KindRecap || updated.Prompt != "merge the new notifications" {
		t.Fatalf("updated task = %+v", updated)
	}
	stored, ok := manager.Query(background.ID)
	if !ok || stored.Kind != KindBackground {
		t.Fatalf("stored background task = %+v, ok = %v", stored, ok)
	}
}

func TestManagerCancelsRunningTask(t *testing.T) {
	// A cancelled run keeps its account of effects that already happened.
	partial := CancelledResult([]CompletedStep{{Tool: "bridge_clipboard", Input: `{"action":"write"}`, Output: "ok"}})
	runner := &fakeRunner{started: make(chan string, 1), release: make(chan struct{}), cancelResult: partial}
	manager := newManager(runner, 4, time.Now)
	defer manager.Close()

	task, err := manager.Create("long task")
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-runner.started:
	case <-time.After(time.Second):
		t.Fatal("task did not start")
	}
	cancelled, _, err := manager.Cancel(task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if cancelled.Status != StatusCancelling {
		t.Fatalf("cancel status = %q, want cancelling", cancelled.Status)
	}
	waitForStatus(t, manager, task.ID, StatusCancelled)
	terminal := waitForTerminalTasks(t, manager)
	if len(terminal) != 1 || terminal[0].Result != partial ||
		!strings.Contains(partial, "not undone") || !strings.Contains(partial, "bridge_clipboard") {
		t.Fatalf("cancelled result = %+v", terminal)
	}
	if CancelledResult(nil) != "" {
		t.Fatal("a run with no completed steps must report no result")
	}
}

func TestManagerMarksRunnerFailure(t *testing.T) {
	manager := newManager(&fakeRunner{err: errors.New("boom")}, 4, time.Now)
	defer manager.Close()
	task, err := manager.Create("fail")
	if err != nil {
		t.Fatal(err)
	}
	got := waitForStatus(t, manager, task.ID, StatusFailed)
	if got.Error != "boom" {
		t.Fatalf("error = %q, want boom", got.Error)
	}
}

func TestManagerCancelsQueuedTaskWithoutRunningIt(t *testing.T) {
	runner := &fakeRunner{started: make(chan string, 2), release: make(chan struct{})}
	manager := newManager(runner, 4, time.Now)
	defer manager.Close()

	first, err := manager.Create("first")
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-runner.started:
	case <-time.After(time.Second):
		t.Fatal("first task did not start")
	}
	second, err := manager.Create("second")
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := manager.Cancel(second.ID); err != nil {
		t.Fatal(err)
	}
	waitForStatus(t, manager, second.ID, StatusCancelled)
	close(runner.release)
	waitForStatus(t, manager, first.ID, StatusCompleted)

	select {
	case prompt := <-runner.started:
		t.Fatalf("cancelled queued task unexpectedly ran: %q", prompt)
	case <-time.After(20 * time.Millisecond):
	}
}

func TestManagerOutstandingTracksInFlightAndUndeliveredWork(t *testing.T) {
	runner := &fakeRunner{started: make(chan string, 2), release: make(chan struct{})}
	manager := newManager(runner, 4, time.Now)
	defer manager.Close()

	first, err := manager.Create("first")
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-runner.started:
	case <-time.After(time.Second):
		t.Fatal("first task did not start")
	}
	second, err := manager.Create("second")
	if err != nil {
		t.Fatal(err)
	}

	// Work in flight is outstanding, newest first, so a caller checking before
	// starting something new sees the duplicate it just created.
	outstanding := manager.Outstanding()
	if len(outstanding) != 2 || outstanding[0].ID != second.ID || outstanding[1].ID != first.ID {
		t.Fatalf("outstanding = %+v, want %s then %s", outstanding, second.ID, first.ID)
	}

	// A finished task stays outstanding until its result has actually been
	// handed to the foreground: the caller must not start the same work again
	// while the result is still on its way.
	close(runner.release)
	waitForStatus(t, manager, first.ID, StatusCompleted)
	waitForStatus(t, manager, second.ID, StatusCompleted)
	if outstanding := manager.Outstanding(); len(outstanding) != 2 {
		t.Fatalf("outstanding before delivery = %+v, want both results", outstanding)
	}

	claimed := manager.DrainTerminalTasks()
	if outstanding := manager.Outstanding(); len(outstanding) != 2 {
		t.Fatalf("outstanding while claimed by foreground = %+v, want both results", outstanding)
	}
	delivering := manager.BeginTaskUpdateDelivery(claimed)
	manager.CompleteTaskUpdateDelivery(delivering)
	if outstanding := manager.Outstanding(); len(outstanding) != 0 {
		t.Fatalf("outstanding after delivery = %+v, want none", outstanding)
	}
}

func TestManagerRestoresUndeliveredTerminalTasks(t *testing.T) {
	manager := newManager(&fakeRunner{result: "done"}, 4, time.Now)
	defer manager.Close()
	task, err := manager.Create("task")
	if err != nil {
		t.Fatal(err)
	}
	waitForStatus(t, manager, task.ID, StatusCompleted)
	terminal := waitForTerminalTasks(t, manager)
	manager.RestoreTerminalTasks(terminal)
	restored := waitForTerminalTasks(t, manager)
	if len(restored) != 1 || restored[0].ID != task.ID {
		t.Fatalf("restored tasks = %+v", restored)
	}
}

func TestManagerCancelSuppressesQueuedTerminalDelivery(t *testing.T) {
	manager := newManager(&fakeRunner{result: "done"}, 4, time.Now)
	defer manager.Close()
	task, err := manager.Create("task")
	if err != nil {
		t.Fatal(err)
	}
	completed := waitForStatus(t, manager, task.ID, StatusCompleted)
	if _, cleared, err := manager.Cancel(task.ID); err != nil {
		t.Fatal(err)
	} else if !cleared {
		t.Fatal("queued terminal delivery was not reported as cleared")
	}
	if got, _ := manager.Query(task.ID); got.Status != StatusCompleted {
		t.Fatalf("cancel changed completed task status to %q", got.Status)
	}
	if deliverable := manager.BeginTaskUpdateDelivery([]Task{completed}); len(deliverable) != 0 {
		t.Fatalf("cancelled terminal delivery is still deliverable: %+v", deliverable)
	}
	if terminal := manager.DrainTerminalTasks(); len(terminal) != 0 {
		t.Fatalf("cancelled terminal delivery remained queued: %+v", terminal)
	}
}

func TestManagerCancelSuppressesClaimedTerminalDelivery(t *testing.T) {
	manager := newManager(&fakeRunner{result: "done"}, 4, time.Now)
	defer manager.Close()
	task, err := manager.Create("task")
	if err != nil {
		t.Fatal(err)
	}
	waitForStatus(t, manager, task.ID, StatusCompleted)
	claimed := waitForTerminalTasks(t, manager)
	if _, cleared, err := manager.Cancel(task.ID); err != nil {
		t.Fatal(err)
	} else if !cleared {
		t.Fatal("claimed terminal delivery was not reported as cleared")
	}
	if deliverable := manager.BeginTaskUpdateDelivery(claimed); len(deliverable) != 0 {
		t.Fatalf("cancelled claimed delivery is still deliverable: %+v", deliverable)
	}
	manager.RestoreTerminalTasks(claimed)
	if terminal := manager.DrainTerminalTasks(); len(terminal) != 0 {
		t.Fatalf("cancelled claimed delivery was restored: %+v", terminal)
	}
}

func TestManagerCancelDuringTerminalDeliveryPreventsRestore(t *testing.T) {
	manager := newManager(&fakeRunner{result: "done"}, 4, time.Now)
	defer manager.Close()
	task, err := manager.Create("task")
	if err != nil {
		t.Fatal(err)
	}
	waitForStatus(t, manager, task.ID, StatusCompleted)
	claimed := waitForTerminalTasks(t, manager)
	delivering := manager.BeginTaskUpdateDelivery(claimed)
	if len(delivering) != 1 || delivering[0].ID != task.ID {
		t.Fatalf("delivering tasks = %+v, want %s", delivering, task.ID)
	}
	if _, cleared, err := manager.Cancel(task.ID); err != nil {
		t.Fatal(err)
	} else if cleared {
		t.Fatal("delivery already in progress was reported as pending and cleared")
	}
	manager.RestoreTerminalTasks(delivering)
	if terminal := manager.DrainTerminalTasks(); len(terminal) != 0 {
		t.Fatalf("cancelled in-progress delivery was restored: %+v", terminal)
	}
}

func TestManagerCancelSuppressesOnlyMatchingClaimedDelivery(t *testing.T) {
	manager := newManager(&fakeRunner{result: "done"}, 4, time.Now)
	defer manager.Close()
	first, err := manager.Create("first")
	if err != nil {
		t.Fatal(err)
	}
	second, err := manager.Create("second")
	if err != nil {
		t.Fatal(err)
	}
	waitForStatus(t, manager, first.ID, StatusCompleted)
	waitForStatus(t, manager, second.ID, StatusCompleted)
	claimed := waitForTerminalTasks(t, manager)
	if _, _, err := manager.Cancel(first.ID); err != nil {
		t.Fatal(err)
	}
	delivering := manager.BeginTaskUpdateDelivery(claimed)
	if len(delivering) != 1 || delivering[0].ID != second.ID {
		t.Fatalf("deliverable tasks = %+v, want only %s", delivering, second.ID)
	}
}

func TestManagerUpdateQueuedTaskUsesLatestGoal(t *testing.T) {
	runner := &fakeRunner{started: make(chan string, 2), release: make(chan struct{})}
	manager := newManager(runner, 4, time.Now)
	defer manager.Close()
	first, err := manager.Create("block worker")
	if err != nil {
		t.Fatal(err)
	}
	<-runner.started
	task, err := manager.Create("old goal")
	if err != nil {
		t.Fatal(err)
	}
	updated, err := manager.Update(task.ID, "new goal")
	if err != nil {
		t.Fatal(err)
	}
	if updated.Prompt != "new goal" || updated.Status != StatusQueued {
		t.Fatalf("updated task = %+v", updated)
	}
	close(runner.release)
	waitForStatus(t, manager, first.ID, StatusCompleted)
	select {
	case prompt := <-runner.started:
		if prompt != "new goal" {
			t.Fatalf("runner prompt = %q, want new goal", prompt)
		}
	case <-time.After(time.Second):
		t.Fatal("updated queued task did not run")
	}
}

func TestManagerUpdateRunningTaskPublishesSteer(t *testing.T) {
	runner := &steerAwareRunner{started: make(chan recordedRun, 1), results: make(chan string, 1)}
	manager := newManager(runner, 4, time.Now)
	defer manager.Close()
	task, err := manager.Create("old goal")
	if err != nil {
		t.Fatal(err)
	}
	run := <-runner.started
	interrupt := run.interruptProvider()
	if _, err := manager.Update(task.ID, "new goal"); err != nil {
		t.Fatal(err)
	}
	select {
	case <-interrupt:
	case <-time.After(time.Second):
		t.Fatal("update did not interrupt the running task")
	}
	steer, ok := run.steerProvider(context.Background())
	if !ok || !strings.Contains(steer.Content, "new goal") {
		t.Fatalf("steer = %q, ok=%v, want updated goal", steer.Content, ok)
	}
	peekedAgain, ok := run.steerProvider(context.Background())
	if !ok || peekedAgain.ID != steer.ID {
		t.Fatalf("steer was consumed before acknowledgement: first=%+v second=%+v ok=%v", steer, peekedAgain, ok)
	}
	run.acknowledgeSteer(steer)
	if _, ok := run.steerProvider(context.Background()); ok {
		t.Fatal("acknowledged steer remained pending")
	}
	runner.results <- "updated result"
	completed := waitForStatus(t, manager, task.ID, StatusCompleted)
	if completed.Prompt != "new goal" || completed.Result != "updated result" {
		t.Fatalf("completed task = %+v", completed)
	}
}

func TestManagerRunningUpdatesAreLatestWins(t *testing.T) {
	runner := &steerAwareRunner{started: make(chan recordedRun, 1), results: make(chan string, 1)}
	manager := newManager(runner, 4, time.Now)
	defer manager.Close()
	task, err := manager.Create("old goal")
	if err != nil {
		t.Fatal(err)
	}
	run := <-runner.started
	interrupt := run.interruptProvider()
	if _, err := manager.Update(task.ID, "intermediate goal"); err != nil {
		t.Fatal(err)
	}
	if _, err := manager.Update(task.ID, "final goal"); err != nil {
		t.Fatal(err)
	}
	<-interrupt
	steer, ok := run.steerProvider(context.Background())
	if !ok || !strings.Contains(steer.Content, "complete new goal:\nfinal goal") {
		t.Fatalf("latest steer = %q, ok=%v", steer.Content, ok)
	}
	run.acknowledgeSteer(steer)
	runner.results <- "done"
	waitForStatus(t, manager, task.ID, StatusCompleted)
}

type revisionRunner struct {
	started chan string
	release chan struct{}
	mu      sync.Mutex
	runs    int
	first   []bool
	// checkpoint is recorded by the first run; empty models a first run that
	// failed before switching conversations.
	checkpoint string
}

func (r *revisionRunner) Run(ctx context.Context, _ Task, prompt string) (string, error) {
	r.mu.Lock()
	r.runs++
	run := r.runs
	r.first = append(r.first, FirstRunFromContext(ctx))
	r.mu.Unlock()
	r.started <- prompt
	if _, record := ConversationFromContext(ctx); run == 1 && r.checkpoint != "" {
		record(r.checkpoint)
	}
	if run == 1 {
		select {
		case <-r.release:
		case <-ctx.Done():
			return "", ctx.Err()
		}
		return "stale result", nil
	}
	return "fresh result", nil
}

func TestManagerRerunsWhenUpdateWasNotConsumed(t *testing.T) {
	for _, checkpoint := range []string{"checkpoint", ""} {
		t.Run(fmt.Sprintf("checkpoint=%q", checkpoint), func(t *testing.T) {
			testManagerRerunsWhenUpdateWasNotConsumed(t, checkpoint)
		})
	}
}

func testManagerRerunsWhenUpdateWasNotConsumed(t *testing.T, checkpoint string) {
	runner := &revisionRunner{started: make(chan string, 2), release: make(chan struct{}), checkpoint: checkpoint}
	manager := newManager(runner, 4, time.Now)
	defer manager.Close()
	sink := &phaseSink{}
	manager.SetEventSink(sink)
	task, err := manager.Create("old goal")
	if err != nil {
		t.Fatal(err)
	}
	<-runner.started
	if _, err := manager.Update(task.ID, "new goal"); err != nil {
		t.Fatal(err)
	}
	close(runner.release)
	select {
	case prompt := <-runner.started:
		if !strings.Contains(prompt, "new goal") {
			t.Fatalf("rerun prompt = %q, want updated goal", prompt)
		}
	case <-time.After(time.Second):
		t.Fatal("task did not rerun for the unconsumed update")
	}
	completed := waitForStatus(t, manager, task.ID, StatusCompleted)
	if completed.Result != "fresh result" {
		t.Fatalf("task completed with stale result: %+v", completed)
	}
	// The rerun applied revision 2; observers waiting for it must see goal_applied.
	if applied := sink.appliedRevisions("goal_applied"); len(applied) != 1 || applied[0] != 2 {
		t.Fatalf("goal_applied revisions = %v, want [2]", applied)
	}
	// The rerun continues the recorded checkpoint; without one it must start
	// fresh rather than run in the previous task's conversation.
	runner.mu.Lock()
	first := runner.first
	runner.mu.Unlock()
	if want := checkpoint == ""; len(first) != 2 || !first[0] || first[1] != want {
		t.Fatalf("first-run flags = %v, want [true %t]", first, want)
	}
}

type phaseSink struct {
	mu     sync.Mutex
	events []stream.Event
}

func (s *phaseSink) Emit(_ context.Context, event stream.Event) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.events = append(s.events, event)
	return nil
}

func (s *phaseSink) appliedRevisions(phase string) []uint64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	var revisions []uint64
	for _, event := range s.events {
		if payload, ok := event.Payload.(map[string]any); ok && payload["phase"] == phase {
			revisions = append(revisions, event.Collaboration.AppliedRevision)
		}
	}
	return revisions
}

type userActionRunner struct {
	started        chan string
	releaseHandoff <-chan struct{}
}

func (r *userActionRunner) Run(ctx context.Context, _ Task, prompt string) (string, error) {
	r.started <- prompt
	id, record := ConversationFromContext(ctx)
	if FirstRunFromContext(ctx) {
		if id != "" {
			return "", errors.New("new task inherited a conversation")
		}
	} else if id != "checkpoint:open the app" {
		return "", fmt.Errorf("resumed task has checkpoint %q", id)
	}
	if record == nil {
		return "", errors.New("conversation recorder missing")
	}
	record("checkpoint:" + prompt)
	if prompt == "open the app" {
		handler := UserActionHandlerFromContext(ctx)
		if handler == nil {
			return "", errors.New("user action handler missing")
		}
		handler(UserAction{Reason: "authentication", Details: "Login is required", SuggestedAction: "Sign in on the device"})
		if r.releaseHandoff != nil {
			select {
			case <-r.releaseHandoff:
			case <-ctx.Done():
				return "", ctx.Err()
			}
		}
	}
	return "done", nil
}

func TestManagerPausesAndContinuesAfterUserAction(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		release := make(chan struct{})
		runner := &userActionRunner{started: make(chan string, 4), releaseHandoff: release}
		manager := newManager(runner, 4, time.Now)
		defer manager.Close()

		task, err := manager.Create("open the app")
		if err != nil {
			t.Fatal(err)
		}
		select {
		case prompt := <-runner.started:
			if prompt != task.Prompt {
				t.Fatalf("first prompt = %q, want %q", prompt, task.Prompt)
			}
		case <-time.After(time.Second):
			t.Fatal("task did not start")
		}

		var paused Task
		deadline := time.Now().Add(time.Second)
		for time.Now().Before(deadline) {
			paused, _ = manager.Query(task.ID)
			if paused.Status == StatusRunning && paused.PendingUserAction != nil {
				break
			}
			time.Sleep(time.Millisecond)
		}
		if paused.Status != StatusRunning || paused.PendingUserAction == nil {
			t.Fatalf("paused task = %+v", paused)
		}
		// A background task may run during the pause and must not take the suspended
		// task's checkpoint. Another gui task stays queued until the gui slot is free.
		other, err := manager.CreateKind(KindBackground, "read the weather")
		if err != nil {
			t.Fatal(err)
		}
		<-runner.started
		waitForStatus(t, manager, other.ID, StatusCompleted)
		blocked, err := manager.Create("open the other app")
		if err != nil {
			t.Fatal(err)
		}
		select {
		case prompt := <-runner.started:
			t.Fatalf("gui task started while another gui waits: %q", prompt)
		case <-time.After(30 * time.Millisecond):
		}
		if _, err := manager.Continue(task.ID, "用户已完成登录并回到首页"); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		select {
		case prompt := <-runner.started:
			t.Fatalf("GUI runner started during handoff teardown: %q", prompt)
		default:
		}
		close(release)
		var resumed []string
		for range 2 {
			select {
			case prompt := <-runner.started:
				resumed = append(resumed, prompt)
			case <-time.After(time.Second):
				t.Fatal("paused gui work did not resume")
			}
		}
		if strings.Join(resumed, ",") != "用户已完成登录并回到首页,open the other app" {
			t.Fatalf("resume order = %v", resumed)
		}
		if got := waitForStatus(t, manager, blocked.ID, StatusCompleted); got.Result != "done" {
			t.Fatalf("blocked gui task = %+v", got)
		}
		completed := waitForStatus(t, manager, task.ID, StatusCompleted)
		if completed.Result != "done" || completed.PendingUserAction != nil {
			t.Fatalf("completed task = %+v", completed)
		}
	})
}

func TestManagerUpdatePreservesQueuedUserActionContinuation(t *testing.T) {
	const (
		taskID      = "task-paused"
		oldGoal     = "open the app"
		newGoal     = "open settings after login"
		userMessage = "用户已完成登录并回到首页"
	)
	manager := &Manager{
		now: time.Now,
		tasks: map[string]*entry{
			taskID: {
				task:         Task{ID: taskID, Request: Request{Prompt: oldGoal}, Status: StatusRunning},
				nextPrompt:   userMessage,
				resumeQueued: true,
			},
		},
	}

	if _, err := manager.Update(taskID, newGoal); err != nil {
		t.Fatal(err)
	}
	got := manager.tasks[taskID].nextPrompt
	if !strings.HasPrefix(got, userMessage+"\n\n") {
		t.Fatalf("queued prompt lost user-action continuation: %q", got)
	}
	if !strings.Contains(got, "complete new goal:\n"+newGoal) {
		t.Fatalf("queued prompt lost updated goal: %q", got)
	}
}

func TestManagerCancelsPausedUserActionTask(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		runner := &userActionRunner{started: make(chan string, 1)}
		manager := newManager(runner, 4, time.Now)
		defer manager.Close()
		task, err := manager.Create("open the app")
		if err != nil {
			t.Fatal(err)
		}
		<-runner.started
		waitForPendingUserAction(t, manager, task.ID)
		next, err := manager.Create("read the next screen")
		if err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		if queued, _ := manager.Query(next.ID); queued.Status != StatusQueued {
			t.Fatalf("queued GUI ran during pause: %s", queued.Status)
		}
		if _, _, err := manager.Cancel(task.ID); err != nil {
			t.Fatal(err)
		}
		waitForStatus(t, manager, task.ID, StatusCancelled)
		waitForStatus(t, manager, next.ID, StatusCompleted)
	})
}

// A task that paused for a user action and then reached a terminal state must
// not carry the stale action. Otherwise the foreground is told to perform an
// action for finished work, and session teardown misclassifies the terminal
// update as an action request, which silently drops it.
func TestManagerCancelledPausedTaskClearsPendingUserAction(t *testing.T) {
	runner := &userActionRunner{started: make(chan string, 1)}
	manager := newManager(runner, 4, time.Now)
	defer manager.Close()
	task, err := manager.Create("open the app")
	if err != nil {
		t.Fatal(err)
	}
	<-runner.started
	waitForPendingUserAction(t, manager, task.ID)
	cancelled, _, err := manager.Cancel(task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if cancelled.PendingUserAction != nil {
		t.Fatalf("cancel snapshot still carries pending user action: %+v", cancelled.PendingUserAction)
	}
	terminal := waitForTerminalTasks(t, manager)
	if len(terminal) != 1 || terminal[0].Status != StatusCancelled {
		t.Fatalf("terminal = %+v", terminal)
	}
	if terminal[0].PendingUserAction != nil {
		t.Fatalf("terminal task still carries pending user action: %+v", terminal[0].PendingUserAction)
	}
	if queried, _ := manager.Query(task.ID); queried.PendingUserAction != nil {
		t.Fatalf("queried task still carries pending user action: %+v", queried.PendingUserAction)
	}
	// A restored terminal update must stay terminal and stay deliverable.
	manager.RestoreTerminalTasks(terminal)
	restored := waitForTerminalTasks(t, manager)
	if len(restored) != 1 || restored[0].ID != task.ID {
		t.Fatalf("restored = %+v", restored)
	}
	if restored[0].PendingUserAction != nil {
		t.Fatalf("restored task carries pending user action: %+v", restored[0].PendingUserAction)
	}
}

func TestManagerUpdatePausedTaskClearsOldActionAndResumes(t *testing.T) {
	runner := &userActionRunner{started: make(chan string, 2)}
	manager := newManager(runner, 4, time.Now)
	defer manager.Close()
	task, err := manager.Create("open the app")
	if err != nil {
		t.Fatal(err)
	}
	<-runner.started
	waitForPendingUserAction(t, manager, task.ID)
	claimedAction := manager.DrainUserActionTasks()
	updated, err := manager.Update(task.ID, "open settings instead")
	if err != nil {
		t.Fatal(err)
	}
	if updated.PendingUserAction != nil || updated.Prompt != "open settings instead" {
		t.Fatalf("updated paused task = %+v", updated)
	}
	if deliverable := manager.BeginTaskUpdateDelivery(claimedAction); len(deliverable) != 0 {
		t.Fatalf("superseded user action is still deliverable: %+v", deliverable)
	}
	select {
	case prompt := <-runner.started:
		if !strings.Contains(prompt, "complete new goal:\nopen settings instead") {
			t.Fatalf("resumed prompt = %q", prompt)
		}
	case <-time.After(time.Second):
		t.Fatal("updated paused task did not resume")
	}
	completed := waitForStatus(t, manager, task.ID, StatusCompleted)
	if completed.PendingUserAction != nil || completed.Prompt != "open settings instead" {
		t.Fatalf("completed updated task = %+v", completed)
	}
}

func TestManagerTerminalStateDoesNotConsume(t *testing.T) {
	manager := newManager(&fakeRunner{result: "done"}, 4, time.Now)
	defer manager.Close()
	task, err := manager.Create("task")
	if err != nil {
		t.Fatal(err)
	}
	waitForStatus(t, manager, task.ID, StatusCompleted)
	pending, seq := manager.TerminalState()
	if len(pending) != 1 || pending[0].ID != task.ID {
		t.Fatalf("pending = %+v", pending)
	}
	if seq != 1 {
		t.Fatalf("sequence = %d, want 1", seq)
	}
	// Peeking must leave the update for the foreground session to drain.
	if again, _ := manager.TerminalState(); len(again) != 1 {
		t.Fatalf("second peek = %+v", again)
	}
	if terminal := waitForTerminalTasks(t, manager); len(terminal) != 1 {
		t.Fatalf("terminal = %+v", terminal)
	}
	pending, seq = manager.TerminalState()
	if len(pending) != 0 {
		t.Fatalf("pending after drain = %+v", pending)
	}
	if seq != 1 {
		t.Fatalf("sequence after drain = %d, want 1", seq)
	}
}

func TestManagerTerminalTasksUseCompletionTimeThenID(t *testing.T) {
	earlier := time.Date(2026, time.September, 22, 10, 0, 0, 0, time.UTC)
	later := earlier.Add(time.Second)
	manager := &Manager{
		tasks: map[string]*entry{
			"later-b": {task: Task{ID: "later-b", Status: StatusCompleted, CompletedAt: &later}},
			"earlier": {task: Task{ID: "earlier", Status: StatusCompleted, CompletedAt: &earlier}},
			"later-a": {task: Task{ID: "later-a", Status: StatusCompleted, CompletedAt: &later}},
		},
		terminalNotifications: map[string]terminalNotificationState{
			"later-b": terminalNotificationQueued,
			"earlier": terminalNotificationQueued,
			"later-a": terminalNotificationQueued,
		},
	}

	want := []string{"earlier", "later-a", "later-b"}
	assertOrder := func(name string, tasks []Task) {
		t.Helper()
		if len(tasks) != len(want) {
			t.Fatalf("%s() returned %d tasks, want %d: %+v", name, len(tasks), len(want), tasks)
		}
		for i, task := range tasks {
			if task.ID != want[i] {
				t.Fatalf("%s()[%d].ID = %q, want %q; tasks = %+v", name, i, task.ID, want[i], tasks)
			}
		}
	}

	pending, _ := manager.TerminalState()
	assertOrder("TerminalState", pending)
	assertOrder("DrainTerminalTasks", manager.DrainTerminalTasks())
}

func waitForPendingUserAction(t *testing.T, manager *Manager, taskID string) Task {
	t.Helper()
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		if task, ok := manager.Query(taskID); ok && task.PendingUserAction != nil {
			return task
		}
		time.Sleep(time.Millisecond)
	}
	task, _ := manager.Query(taskID)
	t.Fatalf("task did not pause for user action: %+v", task)
	return Task{}
}

func waitForStatus(t *testing.T, manager *Manager, taskID string, want Status) Task {
	t.Helper()
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		if task, ok := manager.Query(taskID); ok && task.Status == want {
			return task
		}
		time.Sleep(time.Millisecond)
	}
	task, _ := manager.Query(taskID)
	t.Fatalf("task status = %q, want %q", task.Status, want)
	return Task{}
}

func waitForTerminalTasks(t *testing.T, manager *Manager) []Task {
	t.Helper()
	select {
	case <-manager.TerminalNotifications():
		return manager.DrainTerminalTasks()
	case <-time.After(time.Second):
		t.Fatal("terminal task notification timeout")
		return nil
	}
}

func TestManagerReordersQueuedWorkAndRejectsStaleOrders(t *testing.T) {
	runner := &fakeRunner{started: make(chan string, 4), release: make(chan struct{})}
	manager := newManager(runner, 4, time.Now)
	defer manager.Close()

	running, err := manager.Create("running")
	if err != nil {
		t.Fatal(err)
	}
	if got := <-runner.started; got != "running" {
		t.Fatalf("first run = %q", got)
	}
	var queued []Task
	for _, prompt := range []string{"a", "b", "c"} {
		task, err := manager.Create(prompt)
		if err != nil {
			t.Fatal(err)
		}
		queued = append(queued, task)
	}
	for name, order := range map[string][]string{
		"missing task":   {queued[2].ID, queued[0].ID},
		"duplicate task": {queued[2].ID, queued[2].ID, queued[0].ID},
		"running task":   {running.ID, queued[1].ID, queued[0].ID},
	} {
		if err := manager.Reorder(order); !errors.Is(err, ErrStaleOrder) {
			t.Fatalf("%s: Reorder() error = %v, want ErrStaleOrder", name, err)
		}
	}
	if err := manager.Reorder([]string{queued[2].ID, queued[0].ID, queued[1].ID}); err != nil {
		t.Fatal(err)
	}
	var active []string
	for _, task := range manager.Active() {
		active = append(active, task.Prompt)
	}
	if strings.Join(active, ",") != "running,c,a,b" {
		t.Fatalf("Active() order = %v", active)
	}

	close(runner.release)
	var ran []string
	for range queued {
		select {
		case prompt := <-runner.started:
			ran = append(ran, prompt)
		case <-time.After(time.Second):
			t.Fatalf("queued work stalled after %v", ran)
		}
	}
	if strings.Join(ran, ",") != "c,a,b" {
		t.Fatalf("run order = %v, want reordered c,a,b", ran)
	}
}

type steppingRunner struct{}

func (steppingRunner) Run(ctx context.Context, _ Task, _ string) (string, error) {
	record := StepRecorderFromContext(ctx)
	for i := 0; i < maxTimelineSteps; i++ {
		record(Step{Kind: "message", Title: "Agent"})
	}
	return "finished", nil
}

func TestManagerTimelineIsBoundedAndKeyedByCall(t *testing.T) {
	manager := newManager(steppingRunner{}, 4, time.Now)
	defer manager.Close()
	task, err := manager.Create("goal")
	if err != nil {
		t.Fatal(err)
	}
	waitForStatus(t, manager, task.ID, StatusCompleted)
	timeline, ok := manager.Timeline(task.ID)
	if !ok || len(timeline.Steps) != maxTimelineSteps || timeline.Omitted == 0 {
		t.Fatalf("timeline = %d steps, %d omitted", len(timeline.Steps), timeline.Omitted)
	}
	if last := timeline.Steps[len(timeline.Steps)-1]; last.Title != "Completed" || last.Detail != "finished" {
		t.Fatalf("last step = %+v", last)
	}

	// A fresh run shows the tool call replaced by its result, with a bounded detail.
	short := newManager(runnerFunc(func(ctx context.Context) {
		record := StepRecorderFromContext(ctx)
		record(Step{ID: "call-1", Kind: "tool", Title: "screenshot", Status: "running"})
		record(Step{ID: "call-1", Kind: "tool", Title: "screenshot", Status: "done", Detail: strings.Repeat("x", maxTimelineToolResultRunes+50)})
	}), 4, time.Now)
	defer short.Close()
	task, _ = short.Create("goal")
	waitForStatus(t, short, task.ID, StatusCompleted)
	timeline, _ = short.Timeline(task.ID)
	var tools []Step
	for _, step := range timeline.Steps {
		if step.Kind == "tool" {
			tools = append(tools, step)
		}
	}
	if len(tools) != 1 || tools[0].Status != "done" || tools[0].Detail != strings.Repeat("x", maxTimelineToolResultRunes)+"…" {
		t.Fatalf("tool steps = %+v", tools)
	}
}

type runnerFunc func(context.Context)

func (f runnerFunc) Run(ctx context.Context, _ Task, _ string) (string, error) {
	f(ctx)
	return "", nil
}

// Stopping everything cancels the running task and the queued one, and the
// foreground is not told about either: the user asked for the work to stop.
func TestManagerCancelAllStopsWorkSilently(t *testing.T) {
	runner := &fakeRunner{started: make(chan string, 2), release: make(chan struct{})}
	manager := newManager(runner, 4, time.Now)
	defer manager.Close()

	running, err := manager.Create("running")
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-runner.started:
	case <-time.After(time.Second):
		t.Fatal("task did not start")
	}
	queued, err := manager.Create("queued")
	if err != nil {
		t.Fatal(err)
	}

	if cancelled := manager.CancelAll(); len(cancelled) != 2 {
		t.Fatalf("cancelled %d tasks, want 2", len(cancelled))
	}
	waitForStatus(t, manager, running.ID, StatusCancelled)
	waitForStatus(t, manager, queued.ID, StatusCancelled)
	if pending, _ := manager.TerminalState(); len(pending) != 0 {
		t.Fatalf("stopped tasks would be announced: %+v", pending)
	}
	select {
	case prompt := <-runner.started:
		t.Fatalf("queued task ran after stop: %q", prompt)
	case <-time.After(20 * time.Millisecond):
	}
}

// A stop that arrives after the run asked for the user but before it returned
// must still stop that run; otherwise the worker stays blocked on it.
func TestManagerCancelDuringHandoffStopsActiveRun(t *testing.T) {
	asked := make(chan struct{})
	returned := make(chan error, 1)
	manager := newManager(runnerFunc(func(ctx context.Context) {
		UserActionHandlerFromContext(ctx)(UserAction{Reason: "pay"})
		close(asked)
		<-ctx.Done()
		returned <- ctx.Err()
	}), 4, time.Now)
	defer manager.Close()

	task, err := manager.Create("order")
	if err != nil {
		t.Fatal(err)
	}
	<-asked
	if _, _, err := manager.Cancel(task.ID); err != nil {
		t.Fatal(err)
	}
	select {
	case <-returned:
	case <-time.After(time.Second):
		t.Fatal("the run was not stopped")
	}
	waitForStatus(t, manager, task.ID, StatusCancelled)
}

// A finished task never runs again, so it drops the worker system prompt,
// which can be tens of kilobytes, along with its material.
func TestFinishedTaskDropsItsSystemPrompt(t *testing.T) {
	runner := &fakeRunner{started: make(chan string, 1), result: "done"}
	manager := NewManager(runner)
	defer manager.Close()
	task, err := manager.Submit(Request{Kind: KindGUI, Prompt: "open settings", SystemPrompt: strings.Repeat("rules ", 1000), Material: "private", Tools: NamedTools("shell")})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	done, err := manager.Wait(ctx, task.ID)
	if err != nil || done.Status != StatusCompleted {
		t.Fatalf("task=%+v err=%v", done, err)
	}
	queried, _ := manager.Query(task.ID)
	for _, got := range []Task{done, queried} {
		if got.SystemPrompt != "" || got.Material != "" || got.Prompt != "open settings" || len(got.Tools) != 1 || got.Tools[0].Name() != "shell" {
			t.Fatalf("finished task kept execution details or lost its goal: %+v", got.Request)
		}
	}
}

func TestCommitTaskUpdateRejectsCancellationWhileRunnerIsStillStopping(t *testing.T) {
	published, release := make(chan struct{}), make(chan struct{})
	manager := NewManager(durableActionTestRunner(func(ctx context.Context, _ string) (string, error) {
		UserActionHandlerFromContext(ctx)(UserAction{ID: "action", Reason: "login"})
		close(published)
		<-release
		return "", ctx.Err()
	}))
	defer manager.Close()
	defer close(release)
	task, err := manager.Create("login")
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-published:
	case <-time.After(time.Second):
		t.Fatal("no action request")
	}
	snapshot, _ := manager.Query(task.ID)
	commits := 0
	if committed, err := manager.CommitTaskUpdate(snapshot, func() error { commits++; return nil }); err != nil || !committed {
		t.Fatalf("current running snapshot rejected: %v %v", committed, err)
	}
	if _, _, err := manager.Cancel(task.ID); err != nil {
		t.Fatal(err)
	}
	if committed, err := manager.CommitTaskUpdate(snapshot, func() error { commits++; return nil }); err != nil || committed {
		t.Fatalf("cancelled action committed: %v %v", committed, err)
	}
	if commits != 1 {
		t.Fatal("stale callback was invoked")
	}
}
