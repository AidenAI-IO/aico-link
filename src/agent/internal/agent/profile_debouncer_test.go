package agent

import (
	"context"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

func TestProfileDebouncerCoalescesFastCalls(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var callCount atomic.Int64
		rebuild := func(ctx context.Context) error {
			callCount.Add(1)
			return nil
		}

		d := NewProfileDebouncer(rebuild, 200*time.Millisecond, nil)

		for i := 0; i < 5; i++ {
			d.RequestRebuild()
		}

		time.Sleep(d.interval - time.Nanosecond)
		immediate := callCount.Load()
		if immediate != 1 {
			t.Fatalf("expected exactly 1 immediate rebuild, got %d", immediate)
		}

		time.Sleep(time.Nanosecond)
		synctest.Wait()
		total := callCount.Load()
		if total != 2 {
			t.Fatalf("expected 2 total rebuilds (1 immediate + 1 deferred), got %d", total)
		}

		if d.SkipCount() != 4 {
			t.Fatalf("expected 4 skips, got %d", d.SkipCount())
		}
	})
}

func TestProfileDebouncerFlushDrainsPending(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var callCount atomic.Int64
		rebuild := func(ctx context.Context) error {
			callCount.Add(1)
			return nil
		}

		d := NewProfileDebouncer(rebuild, 10*time.Second, nil)
		for range 5 {
			d.RequestRebuild()
		}

		synctest.Wait()
		if callCount.Load() != 1 {
			t.Fatalf("expected 1 immediate rebuild, got %d", callCount.Load())
		}

		if err := d.Flush(context.Background()); err != nil {
			t.Fatalf("Flush() error = %v", err)
		}

		if callCount.Load() != 2 {
			t.Fatalf("expected 2 rebuilds after flush, got %d", callCount.Load())
		}
	})
}

func TestProfileDebouncerFlushNoopWhenNothingPending(t *testing.T) {
	var callCount atomic.Int64
	rebuild := func(ctx context.Context) error {
		callCount.Add(1)
		return nil
	}

	d := NewProfileDebouncer(rebuild, time.Second, nil)

	if err := d.Flush(context.Background()); err != nil {
		t.Fatalf("Flush() error = %v", err)
	}

	if callCount.Load() != 0 {
		t.Fatalf("expected 0 rebuilds for noop flush, got %d", callCount.Load())
	}
}

func TestProfileDebouncerAllowsRebuildAfterIntervalExpires(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var callCount atomic.Int64
		rebuild := func(ctx context.Context) error {
			callCount.Add(1)
			return nil
		}

		d := NewProfileDebouncer(rebuild, 100*time.Millisecond, nil)

		d.RequestRebuild()
		synctest.Wait()
		if callCount.Load() != 1 {
			t.Fatalf("expected 1 rebuild, got %d", callCount.Load())
		}

		time.Sleep(d.interval)

		d.RequestRebuild()
		synctest.Wait()
		if callCount.Load() != 2 {
			t.Fatalf("expected 2 rebuilds after interval, got %d", callCount.Load())
		}
	})
}
