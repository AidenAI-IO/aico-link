package agent

import (
	"context"
	"time"
)

const sleepLookahead = 3 * time.Minute

// CanDeepSleep checks the actual session, not the voice indicator: a text
// session, connection setup and teardown all keep the User Agent awake.
func (s *Server) CanDeepSleep(now, awakeSince time.Time) bool {
	r := s.runtime
	cfg := r.ConfigSnapshot()
	since := now.Add(-time.Duration(cfg.SleepIdleMinutesOrDefault()) * time.Minute)
	if s.closing.Load() || cfg.KeepWakeup || !awakeSince.Before(since) {
		return false
	}
	if r.routines == nil || !r.routines.AllowsSleep(since, now.Add(sleepLookahead)) {
		return false
	}
	tasks := r.WorkerTasks()
	if tasks == nil || !tasks.IdleSince(since) {
		return false
	}
	if _, active := r.ClassicTurnActivity(); active {
		return false
	}
	s.activeRunsMu.Lock()
	idle := len(s.activeRuns) == 0 && s.lastRunEnd.Before(since)
	s.activeRunsMu.Unlock()

	c := &s.realtimeVoice
	c.mu.Lock()
	defer c.mu.Unlock()
	return idle && c.pending == nil && c.active == nil && c.lastEnd.Before(since)
}

// WakeTimerReady requires a live MCU check before suspend preparation, not
// during the final idle check when the MCU has already granted suspend.
func (s *Server) WakeTimerReady(ctx context.Context) bool {
	return s.runtime.routines != nil && s.runtime.routines.WakeTimerReady(ctx)
}

// BeginWiFiSuspend publishes the wait before the power worker disconnects
// Wi-Fi. A wake can reach the voice loop before the worker returns.
func (s *Server) BeginWiFiSuspend() func() {
	c := &s.realtimeVoice
	c.mu.Lock()
	defer c.mu.Unlock()
	c.resuming = make(chan struct{})
	return func() {
		c.mu.Lock()
		defer c.mu.Unlock()
		close(c.resuming)
		c.resuming = nil
	}
}

// WiFiResuming returns nil outside a suspend/reconnect cycle.
func (s *Server) WiFiResuming() <-chan struct{} {
	c := &s.realtimeVoice
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.resuming
}
