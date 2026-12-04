package agenttask

import (
	"context"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type deliveryStoreStub struct{ prepare func(Task) error }

func (s deliveryStoreStub) Prepare(task Task) error { return s.prepare(task) }
func (deliveryStoreStub) Complete(Task) error       { return nil }
func (deliveryStoreStub) Suppress(string) error     { return nil }

type deliveryRunnerFunc func(context.Context, string) (string, error)

func (f deliveryRunnerFunc) Run(ctx context.Context, prompt string) (string, error) {
	return f(ctx, prompt)
}

func TestDeliveryStoreFailurePreventsDeviceExecution(t *testing.T) {
	var runs atomic.Int32
	m := NewManager(deliveryRunnerFunc(func(context.Context, string) (string, error) { runs.Add(1); return "side effect", nil }))
	defer m.Close()
	m.SetDeliveryStore(deliveryStoreStub{prepare: func(task Task) error {
		if task.Status == StatusRunning {
			return errors.New("checkpoint unavailable")
		}
		return nil
	}}, nil)
	task, err := m.Create("operate device")
	if err != nil {
		t.Fatal(err)
	}
	deadline := time.After(2 * time.Second)
	for {
		current, _ := m.Query(task.ID)
		if current.Status == StatusFailed {
			if runs.Load() != 0 || !strings.Contains(current.Error, "checkpoint unavailable") {
				t.Fatalf("unsafe failed admission: %+v runs=%d", current, runs.Load())
			}
			break
		}
		select {
		case <-deadline:
			t.Fatal("checkpoint failure did not settle")
		case <-time.After(time.Millisecond):
		}
	}
}

func TestDeliveryStoreRetriesOutcomeWithoutReplayingRunner(t *testing.T) {
	var runs atomic.Int32
	var writable atomic.Bool
	failed := make(chan struct{})
	var once sync.Once
	m := NewManager(deliveryRunnerFunc(func(context.Context, string) (string, error) { runs.Add(1); return "completed work", nil }))
	defer m.Close()
	m.SetDeliveryStore(deliveryStoreStub{prepare: func(task Task) error {
		if task.Status.terminal() && !writable.Load() {
			once.Do(func() { close(failed) })
			return errors.New("disk temporarily unavailable")
		}
		return nil
	}}, nil)
	task, err := m.Create("work")
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-failed:
	case <-time.After(time.Second):
		t.Fatal("outcome did not attempt persistence")
	}
	if current, _ := m.Query(task.ID); current.Status.terminal() {
		t.Fatal("outcome exposed before persistence")
	}
	writable.Store(true)
	deadline := time.After(3 * time.Second)
	for {
		current, _ := m.Query(task.ID)
		if current.Status == StatusCompleted {
			if current.Result != "completed work" || runs.Load() != 1 {
				t.Fatalf("retry changed execution: %+v runs=%d", current, runs.Load())
			}
			break
		}
		select {
		case <-deadline:
			t.Fatal("outcome was not retried")
		case <-time.After(time.Millisecond):
		}
	}
}

func TestDeliveryStoreRejectsFailedAndObsoleteHandoffs(t *testing.T) {
	for _, obsolete := range []bool{false, true} {
		t.Run(map[bool]string{false: "write failure", true: "obsolete goal"}[obsolete], func(t *testing.T) {
			entered, release := make(chan struct{}), make(chan struct{})
			published := make(chan error, 1)
			m := NewManager(deliveryRunnerFunc(func(ctx context.Context, prompt string) (string, error) {
				if prompt != "first" {
					return "updated", nil
				}
				close(entered)
				select {
				case <-release:
				case <-ctx.Done():
					return "", ctx.Err()
				}
				err := UserActionPublisherFromContext(ctx)(UserAction{Reason: "manual device action"})
				published <- err
				return "", err
			}))
			defer m.Close()
			m.SetDeliveryStore(deliveryStoreStub{prepare: func(task Task) error {
				if task.PendingUserAction != nil && !obsolete {
					return errors.New("cannot persist confirmation")
				}
				return nil
			}}, nil)
			task, err := m.Create("first")
			if err != nil {
				t.Fatal(err)
			}
			select {
			case <-entered:
			case <-time.After(time.Second):
				t.Fatal("runner did not start")
			}
			if obsolete {
				if _, err := m.Update(task.ID, "replacement goal"); err != nil {
					t.Fatal(err)
				}
			}
			close(release)
			select {
			case err := <-published:
				if err == nil {
					t.Fatal("invalid handoff was accepted")
				}
			case <-time.After(time.Second):
				t.Fatal("handoff did not return")
			}
			if current, _ := m.Query(task.ID); current.PendingUserAction != nil {
				t.Fatal("rejected handoff became visible")
			}
		})
	}
}
