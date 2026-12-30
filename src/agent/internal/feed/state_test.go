package feed

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestRunStateNextEvalAt(t *testing.T) {
	now := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	cases := []struct {
		name  string
		state RunState
		want  time.Time
	}{
		{"never ticked is due now", RunState{}, now},
		{"tick interval after last tick", RunState{LastTickAt: now.Add(-time.Hour)}, now.Add(3 * time.Hour)},
		{"earlier recheck wins", RunState{LastTickAt: now.Add(-time.Hour), RecheckAt: now.Add(time.Hour)}, now.Add(time.Hour)},
		{"later recheck loses", RunState{LastTickAt: now.Add(-3 * time.Hour), RecheckAt: now.Add(2 * time.Hour)}, now.Add(time.Hour)},
		{"overdue tick", RunState{LastTickAt: now.Add(-5 * time.Hour)}, now.Add(-time.Hour)},
		{"late recheck keeps daily deadline", RunState{LastTickAt: now, LastFullEvalAt: now.Add(-23 * time.Hour)}, now.Add(time.Hour)},
		{"capped daily review waits for retry", RunState{LastTickAt: now, LastFullEvalAt: now.Add(-FullInterval), RecheckAt: now.Add(FollowUpDelay)}, now.Add(FollowUpDelay)},
		{"tick ahead of a clock set back is due now", RunState{LastTickAt: now.Add(48 * time.Hour)}, now},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.state.NextEvalAt(now); !got.Equal(tc.want) {
				t.Fatalf("NextEvalAt = %s, want %s", got, tc.want)
			}
		})
	}
}

func TestRunStateFullEvalDue(t *testing.T) {
	now := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	if !(RunState{}).FullEvalDue(now) {
		t.Fatal("first evaluation must be full")
	}
	if (RunState{LastFullEvalAt: now.Add(-23 * time.Hour)}).FullEvalDue(now) {
		t.Fatal("full evaluation due before 24h")
	}
	if !(RunState{LastFullEvalAt: now.Add(-24 * time.Hour)}).FullEvalDue(now) {
		t.Fatal("full evaluation not due after 24h")
	}
	if !(RunState{LastFullEvalAt: now.Add(48 * time.Hour)}).FullEvalDue(now) {
		t.Fatal("full evaluation not due after the clock was set back")
	}
}

func TestDiscoveryQuota(t *testing.T) {
	loc := time.FixedZone("UTC+8", 8*60*60)
	at := time.Date(2026, 12, 20, 15, 0, 0, 0, loc).UTC()
	var state RunState
	for i := range 3 {
		state.RecordDiscovery(at, loc, i == 0)
	}
	dir := t.TempDir()
	if err := SaveState(dir, state); err != nil {
		t.Fatal(err)
	}
	state, err := LoadState(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name         string
		offset       time.Duration
		feed, notify int
	}{
		{"same day", 0, 0, 0},
		{"before cutoff", 5*time.Hour - time.Second, 0, 0},
		{"at cutoff", 5 * time.Hour, 3, 1},
		{"next afternoon", 24 * time.Hour, 3, 1},
		{"minor clock skew", -time.Minute, 0, 0},
		{"clock set back", -time.Hour, 3, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			items, notify := state.DiscoveryQuota(at.Add(tc.offset), loc, false)
			if items != tc.feed || notify != tc.notify {
				t.Fatalf("remaining = (%d, %d), want (%d, %d)", items, notify, tc.feed, tc.notify)
			}
		})
	}
}

func TestDiscoveryQuotaOvernight(t *testing.T) {
	evening := time.Date(2026, 12, 31, 22, 0, 0, 0, time.UTC)
	var state RunState
	state.RecordDiscovery(evening.Add(-3*time.Hour), time.UTC, true)
	if items, notify := state.DiscoveryQuota(evening, time.UTC, true); items != 1 || notify != 1 {
		t.Fatalf("fresh day with less: remaining = (%d, %d)", items, notify)
	}
	state.RecordDiscovery(evening, time.UTC, true)
	morning := evening.Add(2*time.Hour + 10*time.Minute)
	if items, notify := state.DiscoveryQuota(morning, time.UTC, true); items != 0 || notify != 0 {
		t.Fatalf("midnight reopened the quota: remaining = (%d, %d)", items, notify)
	}
	if items, notify := state.DiscoveryQuota(morning, time.UTC, false); items != 2 || notify != 0 {
		t.Fatalf("changing preference lost usage: remaining = (%d, %d)", items, notify)
	}
}

func TestDiscoveryQuotaFromLegacyState(t *testing.T) {
	dir := t.TempDir()
	legacy := []byte(`{"last_discovery_at":"2026-12-20T15:50:00Z","last_full_eval_at":"2026-12-20T15:50:00Z"}`)
	if err := os.WriteFile(filepath.Join(dir, stateFile), legacy, 0600); err != nil {
		t.Fatal(err)
	}
	state, err := LoadState(dir)
	if err != nil {
		t.Fatal(err)
	}
	loc := time.FixedZone("UTC+8", 8*60*60)
	now := time.Date(2026, 12, 21, 0, 10, 0, 0, loc)
	if items, notify := state.DiscoveryQuota(now, loc, false); items != 2 || notify != 0 || state.FullEvalDue(now) {
		t.Fatalf("legacy discovery at 23:50: remaining = (%d, %d), state = %+v", items, notify, state)
	}
	state.RecordDiscovery(now, loc, false)
	if items, notify := state.DiscoveryQuota(now, loc, false); items != 1 || notify != 0 {
		t.Fatalf("legacy usage lost after first update: remaining = (%d, %d)", items, notify)
	}
}

func TestRunStateRecheckDue(t *testing.T) {
	now := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	if (RunState{}).RecheckDue(now) || (RunState{RecheckAt: now.Add(time.Minute)}).RecheckDue(now) {
		t.Fatal("recheck due too early")
	}
	if !(RunState{RecheckAt: now}).RecheckDue(now) {
		t.Fatal("recheck not due at its time")
	}
}

func TestStateRoundTrip(t *testing.T) {
	dir := t.TempDir()
	at := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	want := RunState{Progress: Progress{Cursors: map[string]string{"f": "c"}, Records: map[string]string{"memory:a": "1"}}, LastTickAt: at, Failures: 2, FailedMaterial: "x"}
	if err := SaveState(dir, want); err != nil {
		t.Fatal(err)
	}
	got, err := LoadState(dir)
	if err != nil || got.Cursors["f"] != "c" || got.Records["memory:a"] != "1" || !got.LastTickAt.Equal(at) || got.Failures != 2 {
		t.Fatalf("LoadState = %+v, %v", got, err)
	}
}

func TestFullEvalStaysDueUntilARequestedOneFinishes(t *testing.T) {
	now := time.Date(2026, 12, 21, 10, 0, 0, 0, time.UTC)
	state := RunState{LastFullEvalAt: now.Add(-time.Hour)}
	if state.FullEvalDue(now) {
		t.Fatal("a recent full evaluation is due again")
	}
	state.FullRequested = true
	if !state.FullEvalDue(now) {
		t.Fatal("a requested full evaluation is not due")
	}
}
