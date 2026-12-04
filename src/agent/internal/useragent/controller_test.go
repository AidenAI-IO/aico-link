package useragent

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

func TestControllerCancellationRetainsAdmissionAndModeUntilSettled(t *testing.T) {
	c := New[string, string](Classic)
	started, cancelled, release := make(chan struct{}), make(chan struct{}), make(chan struct{})
	var releaseOnce sync.Once
	releaseEngine := func() { releaseOnce.Do(func() { close(release) }) }
	submitCtx, cancelSubmit := context.WithCancel(context.Background())
	t.Cleanup(func() { cancelSubmit(); releaseEngine(); c.Close() })
	wait := func(ch <-chan struct{}, name string) {
		t.Helper()
		select {
		case <-ch:
		case <-time.After(2 * time.Second):
			t.Fatalf("timed out waiting for %s", name)
		}
	}
	c.Bind(Classic, EngineFunc[string, string](func(ctx context.Context, _ string) (string, error) {
		close(started)
		<-ctx.Done()
		close(cancelled)
		<-release
		return "", ctx.Err()
	}))
	c.Bind(Realtime, EngineFunc[string, string](func(_ context.Context, input string) (string, error) { return "realtime:" + input, nil }))
	done := make(chan error, 1)
	go func() { _, err := c.Submit(submitCtx, "first", false); done <- err }()
	wait(started, "engine start")
	c.Interrupt()
	wait(cancelled, "engine cancellation")
	if _, err := c.Submit(context.Background(), "second", false); !errors.Is(err, ErrBusy) {
		t.Fatalf("new input admitted before cancel acknowledgement: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if err := c.SetMode(ctx, Realtime); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("switch did not wait for cancellation: %v", err)
	}
	mode, epoch := c.Snapshot()
	if mode != Classic || epoch != 1 {
		t.Fatalf("failed switch changed state: %s/%d", mode, epoch)
	}
	releaseEngine()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatal(err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for cancelled submission to settle")
	}
	if err := c.SetMode(context.Background(), Realtime); err != nil {
		t.Fatal(err)
	}
	if got, err := c.Submit(context.Background(), "next", false); err != nil || got != "realtime:next" {
		t.Fatalf("new engine: %q %v", got, err)
	}
	c.Close()
	if _, err := c.Submit(context.Background(), "closed", false); !errors.Is(err, ErrClosed) {
		t.Fatal(err)
	}
}

func TestInboxDeliveryRulesSurviveRestartAndRejectStaleConfirmation(t *testing.T) {
	path := filepath.Join(t.TempDir(), "inbox.json")
	i, err := OpenInbox[string](path)
	if err != nil {
		t.Fatal(err)
	}
	for _, class := range []DeliveryClass{AgentNotice, UserNotice, UserConfirm} {
		e := DomainEvent[string]{ID: string(class), OccurredAt: time.Now(), Source: "test", Type: "task.finished", Class: class, Payload: "result", ConfirmationToken: "current"}
		if err := i.Publish(e); err != nil {
			t.Fatal(err)
		}
		if err := i.Publish(e); err != nil {
			t.Fatalf("idempotent publish: %v", err)
		}
		e.Payload = "conflicting"
		if err := i.Publish(e); err == nil {
			t.Fatal("conflicting event ID accepted")
		}
		if err := i.CommitContext(e.ID); err != nil {
			t.Fatal(err)
		}
	}
	if err := i.Complete(string(UserNotice), true, false); err == nil {
		t.Fatal("unplayed audio marked delivered")
	}
	if err := i.Complete(string(UserConfirm), true, true); err != nil {
		t.Fatal(err)
	}
	i, err = OpenInbox[string](path)
	if err != nil {
		t.Fatal(err)
	}
	if len(i.Pending()) != 2 {
		t.Fatalf("required delivery was lost: %#v", i.Pending())
	}
	if err := i.Resolve(string(UserConfirm), "old"); err == nil {
		t.Fatal("stale confirmation accepted")
	}
	if err := i.Resolve(string(UserConfirm), "current"); err != nil {
		t.Fatal(err)
	}
	if err := i.Resolve(string(UserConfirm), "current"); err == nil {
		t.Fatal("duplicate confirmation accepted")
	}
	if err := i.ResetContext(); err != nil {
		t.Fatal(err)
	}
	if err := i.Complete(string(UserNotice), false, false); err == nil {
		t.Fatal("cleared context receipt accepted")
	}
	if err := i.CommitContext(string(UserNotice)); err != nil {
		t.Fatal(err)
	}
	if err := i.Complete(string(UserNotice), false, false); err != nil {
		t.Fatal(err)
	}
}

func TestControllerCandidateModeIsInvisibleUntilCommit(t *testing.T) {
	c := New[string, string](Classic)
	finish, err := c.PrepareMode(context.Background(), Realtime)
	if err != nil {
		t.Fatal(err)
	}
	if mode, _ := c.Snapshot(); mode != Classic {
		t.Fatal("candidate became effective before commit")
	}
	if _, err := c.Submit(context.Background(), "during preparation", false); !errors.Is(err, ErrBusy) {
		t.Fatal(err)
	}
	finish(false)
	if mode, epoch := c.Snapshot(); mode != Classic || epoch != 1 {
		t.Fatal("rollback changed engine identity")
	}
	finish, err = c.PrepareMode(context.Background(), Realtime)
	if err != nil {
		t.Fatal(err)
	}
	finish(true)
	finish(true)
	if mode, epoch := c.Snapshot(); mode != Realtime || epoch != 2 {
		t.Fatal("candidate did not commit exactly once")
	}
}

func TestControllerExpiredPreparationCannotCommit(t *testing.T) {
	c := New[string, string](Classic)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	for range 100 {
		if _, err := c.PrepareMode(ctx, Realtime); !errors.Is(err, context.Canceled) {
			t.Fatalf("expired mode preparation succeeded: %v", err)
		}
	}
	if mode, epoch := c.Snapshot(); mode != Classic || epoch != 1 {
		t.Fatal("expired switch changed effective mode")
	}
}

func TestInboxFailedReplacementKeepsPreviousObligation(t *testing.T) {
	path := filepath.Join(t.TempDir(), "inbox.json")
	i, err := OpenInbox[string](path)
	if err != nil {
		t.Fatal(err)
	}
	old := DomainEvent[string]{ID: "old", OccurredAt: time.Now(), Source: "worker", Type: "task.user_action", Class: UserConfirm, Payload: "old", ConfirmationToken: "token"}
	if err := i.Publish(old); err != nil {
		t.Fatal(err)
	}
	blocked := filepath.Join(filepath.Dir(path), "directory")
	if err := os.Mkdir(blocked, 0700); err != nil {
		t.Fatal(err)
	}
	i.path = blocked
	replacement := DomainEvent[string]{ID: "new", OccurredAt: time.Now(), Source: "worker", Type: "task.failed", Class: UserNotice, Payload: "interrupted"}
	if err := i.Replace(replacement, func(DomainEvent[string]) bool { return true }); err == nil {
		t.Fatal("invalid replacement destination succeeded")
	}
	if pending := i.Pending(); len(pending) != 1 || pending[0].ID != "old" {
		t.Fatal("failed replacement retired old notice")
	}
	i.path = path
	if err := i.Replace(replacement, func(DomainEvent[string]) bool { return true }); err != nil {
		t.Fatal(err)
	}
	reopened, err := OpenInbox[string](path)
	if err != nil {
		t.Fatal(err)
	}
	if pending := reopened.Pending(); len(pending) != 1 || pending[0].ID != "new" {
		t.Fatal("atomic replacement did not persist")
	}
}

func TestControllerRejectsWrongEngineAndCancelledInputAtAdmission(t *testing.T) {
	c := New[string, string](Realtime)
	calls := 0
	c.Bind(Classic, EngineFunc[string, string](func(context.Context, string) (string, error) { calls++; return "wrong engine", nil }))
	_, epoch := c.Snapshot()
	if err := c.SetMode(context.Background(), Classic); err != nil {
		t.Fatal(err)
	}
	if _, err := c.SubmitExpected(context.Background(), "old realtime request", Realtime, epoch); !errors.Is(err, ErrUnavailable) {
		t.Fatal("stale engine request was admitted")
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	for range 100 {
		if _, err := c.Submit(ctx, "cancelled", false); !errors.Is(err, context.Canceled) {
			t.Fatal(err)
		}
	}
	if calls != 0 {
		t.Fatal("wrong engine or cancelled input executed")
	}
}

func TestInboxDirectorySyncFailureKeepsInstalledSnapshotRetryable(t *testing.T) {
	path := filepath.Join(t.TempDir(), "inbox.json")
	inbox, err := OpenInbox[string](path)
	if err != nil {
		t.Fatal(err)
	}
	attempts := 0
	inbox.syncDirectory = func(string) error {
		attempts++
		if attempts == 1 {
			return errors.New("directory sync failed")
		}
		return nil
	}
	event := DomainEvent[string]{ID: "result", OccurredAt: time.Now(), Source: "worker", Type: "task.finished", Class: UserNotice, Payload: "done"}
	if err := inbox.Publish(event); err == nil {
		t.Fatal("directory sync failure was hidden")
	}
	if len(inbox.Pending()) != 1 {
		t.Fatal("installed snapshot was rolled back after rename")
	}
	reopened, err := OpenInbox[string](path)
	if err != nil || len(reopened.Pending()) != 1 {
		t.Fatalf("replacement missing: %v", err)
	}
	if err := inbox.Publish(event); err != nil {
		t.Fatal(err)
	}
	if attempts != 2 || inbox.unsynced {
		t.Fatal("idempotent republication did not retry the directory sync")
	}
}
