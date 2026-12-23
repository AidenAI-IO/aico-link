package feed

import (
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
		{"capped daily review waits for retry", RunState{LastTickAt: now, LastFullEvalAt: now.Add(-FullInterval), RecheckAt: now.Add(MinRecheck)}, now.Add(MinRecheck)},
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

func TestRunStateRecheckDue(t *testing.T) {
	now := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	if (RunState{}).RecheckDue(now) || (RunState{RecheckAt: now.Add(time.Minute)}).RecheckDue(now) {
		t.Fatal("recheck due too early")
	}
	if !(RunState{RecheckAt: now}).RecheckDue(now) {
		t.Fatal("recheck not due at its time")
	}
}

func TestClampRecheck(t *testing.T) {
	now := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	for _, tc := range []struct{ in, want time.Time }{
		{now.Add(time.Minute), now.Add(MinRecheck)},
		{now.Add(2 * time.Hour), now.Add(2 * time.Hour)},
		{now.Add(10 * time.Hour), now.Add(MaxRecheck)},
	} {
		if got := ClampRecheck(tc.in, now); !got.Equal(tc.want) {
			t.Fatalf("ClampRecheck(%s) = %s, want %s", tc.in, got, tc.want)
		}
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
