package agent

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"aico-agent/internal/agenttask"
	"aico-agent/internal/mcu"
	"aico-agent/internal/routines"
)

func TestUserAgentDeepSleepNeedsUninterruptedIdle(t *testing.T) {
	runner := &scriptedTaskRunner{runs: make(chan scriptedRun, 1)}
	tasks := agenttask.NewManager(runner)
	defer tasks.Close()
	rt := &Runtime{}
	rt.SetWorkerTasks(tasks)
	s := &Server{runtime: rt}
	awakeSince := time.Now().Add(-time.Hour)
	if s.CanDeepSleep(time.Now(), awakeSince) {
		t.Fatal("cannot rule out scheduled work without the scheduler")
	}
	m, err := routines.Open(filepath.Join(t.TempDir(), "state.json"), mcu.Client{}, rt.runRoutine)
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	rt.routines = m
	check := func(now time.Time, want bool) {
		t.Helper()
		if got := s.CanDeepSleep(now, awakeSince); got != want {
			t.Fatalf("CanDeepSleep(%v) = %v, want %v", now, got, want)
		}
	}
	check(awakeSince.Add(time.Minute), false)
	check(awakeSince.Add(time.Minute+time.Nanosecond), true)
	for _, keep := range []bool{true, false} {
		cfg := rt.ConfigSnapshot()
		cfg.KeepWakeup = keep
		if err := rt.ApplyConfigSnapshot(cfg); err != nil {
			t.Fatal(err)
		}
		check(time.Now().Add(time.Hour), !keep)
	}
	s.SetRealtimeVoiceActivation(func() {})
	for _, withdraw := range []func(*webRealtimeAudio){
		s.releaseWebRealtimeVoice,
		func(*webRealtimeAudio) { s.stopRealtimeVoice() },
	} {
		web := newWebRealtimeAudio(false)
		if err := s.startWebRealtimeVoice(web); err != nil {
			t.Fatal(err)
		}
		check(time.Now().Add(time.Hour), false)
		before := time.Now()
		withdraw(web)
		check(before.Add(time.Minute), false)
		check(time.Now().Add(time.Minute+time.Second), true)
	}
	for _, route := range []RealtimeAudioRoute{RealtimeAudioRouteDevice, RealtimeAudioRouteText} {
		session := s.ClaimRealtimeVoiceSession(Config{}, route)
		check(time.Now().Add(time.Hour), false)
		session.RequestStop()
		check(time.Now().Add(time.Hour), false)
		s.EndRealtimeVoiceSession(session, "")
		check(s.realtimeVoice.lastEnd.Add(time.Minute), false)
		check(s.realtimeVoice.lastEnd.Add(time.Minute+time.Nanosecond), true)
	}

	if !s.registerActiveRun("chat", func() {}) {
		t.Fatal("chat registration failed")
	}
	check(time.Now().Add(time.Hour), false)
	s.unregisterActiveRun("chat")
	check(s.lastRunEnd.Add(time.Minute), false)
	cfg := rt.ConfigSnapshot()
	cfg.SleepIdleMinutes = new(5)
	if err := rt.ApplyConfigSnapshot(cfg); err != nil {
		t.Fatal(err)
	}
	check(s.lastRunEnd.Add(5*time.Minute), false)
	check(s.lastRunEnd.Add(5*time.Minute+time.Nanosecond), true)
	task, err := tasks.Submit(agenttask.Request{Kind: agenttask.KindBackground, Prompt: "lookup"})
	if err != nil {
		t.Fatal(err)
	}
	run := runner.next(t)
	check(time.Now().Add(time.Hour), false)
	beforeFinish := time.Now()
	run.done <- "done"
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	if _, err := tasks.Wait(ctx, task.ID); err != nil {
		t.Fatal(err)
	}
	check(beforeFinish.Add(5*time.Minute), false)
	cfg.SleepIdleMinutes = new(1)
	if err := rt.ApplyConfigSnapshot(cfg); err != nil {
		t.Fatal(err)
	}
	check(time.Now().Add(time.Minute+time.Second), true)
}
