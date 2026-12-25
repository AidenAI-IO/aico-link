package routines

import (
	"context"
	"testing"
	"time"

	"aico-agent/internal/mcu"
)

func TestManagerClearReleasesMCUTimerAndEmptiesState(t *testing.T) {
	m, fake, _ := newTestManager(t, nil)
	saveRoutine(t, m, 60*time.Second, 0)
	saveRoutine(t, m, 120*time.Second, 30)
	if len(fake.sets) == 0 {
		t.Fatal("expected an MCU timer to be armed")
	}
	if err := m.Clear(context.Background()); err != nil {
		t.Fatal(err)
	}
	items, _ := m.List()
	if len(items) != 0 {
		t.Fatalf("routines = %+v, want empty", items)
	}
	if m.state.OwnsTimer || !m.state.TimerDue.IsZero() {
		t.Fatalf("timer ownership remained: owns=%v due=%v", m.state.OwnsTimer, m.state.TimerDue)
	}
	if fake.cancels == 0 {
		t.Fatal("expected MCU timer cancel")
	}
	if _, err := m.Save(context.Background(), Routine{
		Kind: "background", Task: "fresh after clear", SessionID: "s1", RunAt: m.now().Add(time.Minute),
	}); err != nil {
		t.Fatalf("save after clear: %v", err)
	}
}

func TestManagerClearWithNoRoutinesIsNoop(t *testing.T) {
	m, fake, _ := newTestManager(t, nil)
	if err := m.Clear(context.Background()); err != nil {
		t.Fatal(err)
	}
	if fake.cancels != 0 {
		t.Fatalf("cancels = %d, want 0", fake.cancels)
	}
}

func TestManagerClearDuringRunningRoutineDoesNotPanic(t *testing.T) {
	started := make(chan struct{})
	m, _, clock := newTestManager(t, func(ctx context.Context, _ Routine) (string, error) {
		close(started)
		<-ctx.Done()
		return "", ctx.Err()
	})
	saveRoutine(t, m, time.Second, 0)
	clock.add(time.Second)
	m.Start()
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("routine did not start")
	}
	if err := m.Clear(context.Background()); err != nil {
		t.Fatal(err)
	}
	deadline := time.After(3 * time.Second)
	for {
		m.mu.Lock()
		items := append([]Routine(nil), m.state.Routines...)
		activeID := m.activeID
		m.mu.Unlock()
		if len(items) == 0 && activeID == "" {
			return
		}
		select {
		case <-deadline:
			t.Fatalf("routines remained after clear: %+v active=%q", items, activeID)
		case <-time.After(20 * time.Millisecond):
		}
	}
}

type unconfirmedCancelMCU struct {
	*fakeMCU
}

func (f unconfirmedCancelMCU) CancelWakeupTimer(context.Context, string, string) (*mcu.Timer, error) {
	return &mcu.Timer{Active: true}, nil
}

func TestPendingResetCancelsOldTimerBeforeSavingRoutine(t *testing.T) {
	m, fake, _ := newTestManager(t, nil)
	if err := m.commit(State{Version: 1, OwnsTimer: true}); err != nil {
		t.Fatal(err)
	}
	fake.until = m.now().Add(time.Hour)
	m.mcu = unconfirmedCancelMCU{fake}
	ctx := context.Background()
	routine := Routine{Kind: "background", Task: "after reset", SessionID: "new", RunAt: m.now().Add(time.Minute)}
	if _, err := m.Save(ctx, routine); err == nil || !m.OwnsTimer() || len(fake.sets) != 0 {
		t.Fatalf("new schedule accepted before old timer was confirmed inactive: %v", err)
	}
	m.mcu = fake
	if _, err := m.Save(ctx, routine); err != nil {
		t.Fatal(err)
	}
	if fake.cancels != 1 || len(fake.sets) != 1 {
		t.Fatalf("expected old timer cancellation and a new timer, got %d cancels and %v sets", fake.cancels, fake.sets)
	}
}
