package agent

import (
	"context"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"aico-agent/internal/agenttask"
	"aico-agent/internal/mcu"
	"aico-agent/internal/routines"
	"nhooyr.io/websocket"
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
	s.bridge = newTestPhoneBridge(t)
	handler := s.Handler()
	for _, tc := range []struct {
		method, origin string
		status         int
	}{
		{http.MethodGet, "", http.StatusMethodNotAllowed},
		{http.MethodPost, "https://other.example", http.StatusForbidden},
		{http.MethodPost, "", http.StatusOK},
		{http.MethodPost, "http://localhost", http.StatusOK},
	} {
		before := time.Now()
		req := httptest.NewRequest(tc.method, "http://localhost/api/keepalive", nil)
		req.Header.Set("Origin", tc.origin)
		res := httptest.NewRecorder()
		handler.ServeHTTP(res, req)
		if res.Code != tc.status {
			t.Fatalf("keepalive %s from %q: %d", tc.method, tc.origin, res.Code)
		}
		check(before.Add(time.Minute), tc.status != http.StatusOK)
		check(time.Now().Add(time.Minute+time.Nanosecond), true)
	}
	s.bridge.noteHTTPPollState("android", "", "active", "", "")
	check(s.bridge.lastForegroundAt.Add(time.Minute), false)
	expired := s.bridge.lastForegroundAt.Add(time.Minute + time.Nanosecond)
	s.bridge.noteHTTPPollState("android", "", "background", "", "true")
	check(expired, true)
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

func TestUserAgentForegroundHeartbeats(t *testing.T) {
	pb := newTestPhoneBridge(t)
	server := httptest.NewServer(http.HandlerFunc(pb.HandleWebSocket))
	defer server.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	// A new connection must not inherit foreground status from an old one.
	pb.noteHTTPPollState("ios", "", "active", "", "")
	conn, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(server.URL, "http"), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close(websocket.StatusNormalClosure, "")
	send := func(msg string) {
		t.Helper()
		if err := conn.Write(ctx, websocket.MessageText, []byte(msg)); err != nil {
			t.Fatal(err)
		}
	}
	beat := func(wantIdle bool) {
		t.Helper()
		since := time.Now()
		send(`{"id":"heartbeat"}`)
		if _, _, err := conn.Read(ctx); err != nil {
			t.Fatal(err)
		}
		if got := pb.foregroundIdleSince(since); got != wantIdle {
			t.Fatalf("foreground idle = %v, want %v", got, wantIdle)
		}
	}
	beat(true)
	send(`{"id":"phone_app_state","data":{"app_state":"active","reported_at":"2099-01-01T00:00:00Z"}}`)
	beat(false)
	// Simulate reports already read on the replaced socket but dispatched late.
	old := new(websocket.Conn)
	pb.handleAppEvent(old, BridgeCommandResponse{ID: "phone_app_state", Data: []byte(`{"app_state":"background"}`)})
	beat(false)
	send(`{"id":"phone_app_state","data":{"app_state":"inactive"}}`)
	beat(true)
	pb.handleAppEvent(old, BridgeCommandResponse{ID: "phone_app_state", Data: []byte(`{"app_state":"active"}`)})
	beat(true)
	send(`{"id":"phone_app_state","data":{"app_state":"background","pip_bridge_enabled":true}}`)
	beat(true)
}
