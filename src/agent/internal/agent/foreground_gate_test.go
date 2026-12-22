package agent

import (
	"context"
	"errors"
	"testing"
	"time"
)

func TestForegroundGateBackgroundWaitsForIdle(t *testing.T) {
	var gate foregroundGate
	gate.begin()
	got := make(chan error, 1)
	go func() {
		_, release, err := gate.background(context.Background())
		if release != nil {
			release()
		}
		got <- err
	}()
	select {
	case err := <-got:
		t.Fatalf("background started during foreground work: %v", err)
	case <-time.After(30 * time.Millisecond):
	}
	gate.end()
	select {
	case err := <-got:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("background did not start after foreground ended")
	}
}

func TestForegroundGateBeginPreemptsBackground(t *testing.T) {
	var gate foregroundGate
	ctx, release, err := gate.background(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	gate.begin()
	defer gate.end()
	select {
	case <-ctx.Done():
	case <-time.After(time.Second):
		t.Fatal("foreground work did not preempt background work")
	}
	if !foregroundPreempted(ctx) {
		t.Fatalf("cause = %v, want foreground preemption", context.Cause(ctx))
	}
}

func TestForegroundGateBackgroundHonoursParentCancel(t *testing.T) {
	var gate foregroundGate
	gate.begin()
	defer gate.end()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, _, err := gate.background(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want canceled", err)
	}
}

func TestForegroundGateReleasedBackgroundIsNotCancelled(t *testing.T) {
	var gate foregroundGate
	ctx, release, err := gate.background(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	release()
	gate.begin()
	gate.end()
	if foregroundPreempted(ctx) {
		t.Fatal("released background context was preempted")
	}
}
