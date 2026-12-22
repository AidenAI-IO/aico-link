package routines

import (
	"context"
	"encoding/json"
	"os"
	"testing"
	"time"
)

func systemRoutine(m *Manager, owner string) (Routine, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if i := m.systemIndex(m.state.Routines, owner); i >= 0 {
		return m.state.Routines[i], true
	}
	return Routine{}, false
}

func TestSystemRoutineIsHiddenFromUserOperations(t *testing.T) {
	m, fake, clock := newTestManager(t, nil)
	sys, err := m.SaveSystem(context.Background(), "feed", clock.now().Add(90*time.Second))
	if err != nil {
		t.Fatal(err)
	}
	if sys.Owner != "feed" || sys.ID == "" || sys.Status != "scheduled" {
		t.Fatalf("system routine = %+v", sys)
	}
	if len(fake.sets) != 1 || fake.sets[0] != 90 {
		t.Fatalf("system routine did not arm the MCU timer: %v", fake.sets)
	}
	if items, _ := m.List(); len(items) != 0 {
		t.Fatalf("List exposed system routine: %+v", items)
	}
	if _, err := m.Cancel(context.Background(), sys.ID); err == nil {
		t.Fatal("user cancel reached a system routine")
	}
	if _, err := m.Save(context.Background(), Routine{ID: sys.ID, Task: "steal", SessionID: "s", RunAt: clock.now().Add(time.Hour)}); err == nil {
		t.Fatal("user update reached a system routine")
	}
	got, ok := systemRoutine(m, "feed")
	if !ok || got.ID != sys.ID {
		t.Fatalf("System(feed) = %+v, %v", got, ok)
	}
}

func TestSystemRoutineUpsertsOneEntryPerOwnerAndSharesCountdown(t *testing.T) {
	m, fake, clock := newTestManager(t, nil)
	saveRoutine(t, m, 120*time.Second, 0)
	first, err := m.SaveSystem(context.Background(), "feed", clock.now().Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	second, err := m.SaveSystem(context.Background(), "feed", clock.now().Add(30*time.Second))
	if err != nil {
		t.Fatal(err)
	}
	if second.ID != first.ID {
		t.Fatalf("SaveSystem created a second entry: %s != %s", second.ID, first.ID)
	}
	m.mu.Lock()
	count := len(m.state.Routines)
	m.mu.Unlock()
	if count != 2 {
		t.Fatalf("routines = %d, want user + one system", count)
	}
	if got := fake.sets[len(fake.sets)-1]; got != 30 {
		t.Fatalf("earliest countdown = %d, want 30 (sets %v)", got, fake.sets)
	}
}

func TestSystemRoutinePastDeadlineIsClampedToTheNextSecond(t *testing.T) {
	m, _, clock := newTestManager(t, nil)
	sys, err := m.SaveSystem(context.Background(), "feed", clock.now().Add(-time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	if !sys.RunAt.After(clock.now()) {
		t.Fatalf("run_at %s is not in the future", sys.RunAt)
	}
}

func TestSystemRoutineWakeCallsHandlerWithoutRunner(t *testing.T) {
	ran := make(chan Routine, 1)
	m, _, clock := newTestManager(t, func(_ context.Context, r Routine) (string, error) { ran <- r; return "", nil })
	woke := make(chan Routine, 1)
	m.HandleSystem("feed", func(r Routine) {
		// The routine is settled before the handler runs, so the owner can
		// schedule its next deadline from inside the callback.
		if _, err := m.SaveSystem(context.Background(), "feed", clock.now().Add(time.Hour)); err != nil {
			t.Errorf("reschedule from handler: %v", err)
		}
		woke <- r
	})
	sys, err := m.SaveSystem(context.Background(), "feed", clock.now().Add(10*time.Second))
	if err != nil {
		t.Fatal(err)
	}
	m.Start()
	clock.add(10 * time.Second)
	m.mu.Lock()
	err = m.consume(wakePage("1", clock.now(), 4))
	m.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	select {
	case got := <-woke:
		if got.ID != sys.ID || got.Owner != "feed" {
			t.Fatalf("handler got %+v", got)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("system handler was not called")
	}
	select {
	case r := <-ran:
		t.Fatalf("user runner ran a system routine: %+v", r)
	default:
	}
	deadline := time.After(3 * time.Second)
	for {
		got, _ := systemRoutine(m, "feed")
		if got.Status == "scheduled" && got.RunAt.Equal(clock.now().Add(time.Hour).UTC()) {
			break
		}
		select {
		case <-deadline:
			t.Fatalf("handler reschedule was lost: %+v", got)
		case <-time.After(time.Millisecond):
		}
	}
}

func TestCancelSystemReleasesTimer(t *testing.T) {
	m, fake, clock := newTestManager(t, nil)
	if _, err := m.SaveSystem(context.Background(), "feed", clock.now().Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	if err := m.CancelSystem(context.Background(), "feed"); err != nil {
		t.Fatal(err)
	}
	if fake.cancels != 1 {
		t.Fatalf("cancels = %d, want 1", fake.cancels)
	}
	if got, ok := systemRoutine(m, "feed"); ok && got.Status == "scheduled" {
		t.Fatalf("system routine still scheduled: %+v", got)
	}
	if err := m.CancelSystem(context.Background(), "missing"); err != nil {
		t.Fatalf("cancelling an absent owner: %v", err)
	}
}

func TestClearRemovesSystemRoutines(t *testing.T) {
	m, _, clock := newTestManager(t, nil)
	if _, err := m.SaveSystem(context.Background(), "feed", clock.now().Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	if err := m.Clear(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, ok := systemRoutine(m, "feed"); ok {
		t.Fatal("Clear kept the system routine")
	}
}

func TestSystemOwnerPersistsAndLegacyRoutinesStayUserOwned(t *testing.T) {
	m, fake, clock := newTestManager(t, nil)
	user := saveRoutine(t, m, time.Hour, 0)
	if _, err := m.SaveSystem(context.Background(), "feed", clock.now().Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(m.path)
	if err != nil {
		t.Fatal(err)
	}
	var raw struct {
		Routines []map[string]any `json:"routines"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		t.Fatal(err)
	}
	for _, r := range raw.Routines {
		if r["id"] == user.ID {
			if _, has := r["owner"]; has {
				t.Fatalf("user routine stored an owner field: %v", r)
			}
		}
	}
	resumed, err := Open(m.path, fake, m.run)
	if err != nil {
		t.Fatal(err)
	}
	defer resumed.Close()
	resumed.now = clock.now
	if items, _ := resumed.List(); len(items) != 1 || items[0].ID != user.ID {
		t.Fatalf("user routines after reload = %+v", items)
	}
	if got, ok := systemRoutine(resumed, "feed"); !ok || got.Owner != "feed" {
		t.Fatalf("system routine after reload = %+v, %v", got, ok)
	}
}

// A firmware without system routines runs them as user routines and writes
// them back without their owner. Opening the state again restores them as
// one hidden deadline per owner instead of listing them to the user.
func TestOpenRestoresSystemRoutinesStrippedByOlderFirmware(t *testing.T) {
	m, fake, clock := newTestManager(t, nil)
	user := saveRoutine(t, m, time.Hour, 0)
	m.Close()
	data, err := os.ReadFile(m.path)
	if err != nil {
		t.Fatal(err)
	}
	var state State
	if err := json.Unmarshal(data, &state); err != nil {
		t.Fatal(err)
	}
	stripped := func(id string, runAt time.Time, status string) Routine {
		return Routine{ID: id, Task: "system:feed", RunAt: runAt, Status: status, Error: "scheduled task session was cleared or replaced"}
	}
	state.Routines = append(state.Routines,
		stripped("old-1", clock.now().Add(-2*time.Hour), "failed"),
		stripped("old-2", clock.now().Add(-time.Hour), "failed"),
		Routine{ID: "current", Owner: "feed", Task: "system:feed", RunAt: clock.now().Add(30 * time.Minute), Status: "scheduled"},
	)
	encoded, err := json.Marshal(state)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(m.path, encoded, 0o600); err != nil {
		t.Fatal(err)
	}

	resumed, err := Open(m.path, fake, m.run)
	if err != nil {
		t.Fatal(err)
	}
	defer resumed.Close()
	resumed.now = clock.now
	if items, _ := resumed.List(); len(items) != 1 || items[0].ID != user.ID {
		t.Fatalf("user routines = %+v, want only the user routine", items)
	}
	if got, ok := systemRoutine(resumed, "feed"); !ok || got.ID != "current" || got.Status != "scheduled" {
		t.Fatalf("System(feed) = %+v, %v, want the scheduled deadline", got, ok)
	}
	resumed.mu.Lock()
	count := len(resumed.state.Routines)
	resumed.mu.Unlock()
	if count != 2 {
		t.Fatalf("routines = %d, want the user routine and one feed deadline", count)
	}
}

func TestOpenRestoresStrippedSystemRoutineAsItsOwnersDeadline(t *testing.T) {
	m, fake, clock := newTestManager(t, nil)
	m.Close()
	runAt := clock.now().Add(time.Hour)
	state := State{Version: 1, Routines: []Routine{{ID: "only", Task: "system:feed", RunAt: runAt, Status: "scheduled"}}}
	encoded, _ := json.Marshal(state)
	if err := os.WriteFile(m.path, encoded, 0o600); err != nil {
		t.Fatal(err)
	}
	resumed, err := Open(m.path, fake, m.run)
	if err != nil {
		t.Fatal(err)
	}
	defer resumed.Close()
	if items, _ := resumed.List(); len(items) != 0 {
		t.Fatalf("user routines = %+v", items)
	}
	if got, ok := systemRoutine(resumed, "feed"); !ok || got.ID != "only" || !got.RunAt.Equal(runAt) {
		t.Fatalf("System(feed) = %+v, %v", got, ok)
	}
}
