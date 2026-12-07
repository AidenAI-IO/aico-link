package useragent

import (
	"context"
	"errors"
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
