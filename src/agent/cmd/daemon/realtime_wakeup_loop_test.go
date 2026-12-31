package main

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"aico-agent/internal/agent"
	"aico-agent/internal/agent/realtimevoice"
	"aico-agent/internal/agenttask"
	"aico-agent/internal/eventqueue"
	streamcontract "aico-agent/internal/stream"
	"nhooyr.io/websocket"
)

// loopSessionRecord is one session the wakeup loop ran.
type loopSessionRecord struct {
	route agent.RealtimeAudioRoute
	voice *agent.RealtimeVoiceSession
}

// loopHarness runs the real realtime wakeup loop with a scripted session
// runner instead of a provider and audio devices.
type loopHarness struct {
	t        *testing.T
	server   *agent.Server
	http     *httptest.Server
	tasks    *agenttask.Manager
	sessions chan loopSessionRecord
	// script decides how each session ends: each step returns the error of
	// the next session. A session without a step ends normally.
	mu     sync.Mutex
	script []func() error
	// current is the session the running script step belongs to.
	current *agent.RealtimeVoiceSession
	done    chan struct{}
	signal  chan os.Signal
	// wakeCallback is the loop's MCU/GPIO wakeup callback.
	wakeCallback atomic.Pointer[func()]
}

// wake simulates a wake word or button press.
func (h *loopHarness) wake() {
	h.t.Helper()
	callback := h.wakeCallback.Load()
	if callback == nil {
		h.t.Fatal("the loop installed no wakeup watcher")
	}
	(*callback)()
}

func newLoopHarness(t *testing.T, tasks *agenttask.Manager) *loopHarness {
	t.Helper()
	cfg := agent.DefaultConfig()
	cfg.ConfigDir = t.TempDir()
	cfg.Model.Provider, cfg.Model.Model = "fake", "fake"
	cfg.InputMode, cfg.STT.Provider, cfg.TTS.Provider = "realtime", "", ""
	cfg.QuickCapture.Enabled = new(bool)
	runtime, err := agent.NewRuntime(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { runtime.Close() })
	server := agent.NewServer(runtime, ":0")
	t.Cleanup(server.Close)
	h := &loopHarness{
		t: t, server: server, tasks: tasks,
		http:     httptest.NewServer(server.Handler()),
		sessions: make(chan loopSessionRecord, 8),
		done:     make(chan struct{}),
		signal:   make(chan os.Signal, 1),
	}
	t.Cleanup(h.http.Close)

	oldRunner := realtimeSessionRunner
	realtimeSessionRunner = func(_ agent.Config, _ chan os.Signal, _ *agent.Runtime, _ *agenttask.Manager, _ streamcontract.EventSink, voice *agent.RealtimeVoiceSession, bridges ...*realtimeChatBridge) error {
		if voice.Route() == agent.RealtimeAudioRouteText {
			// Answer the chat request that opened the session, so it does
			// not wake the loop again once the session ends.
			command := <-bridges[0].commands
			sendRealtimeChatEvent(command, agent.RealtimeChatEvent{Type: agent.RealtimeChatEventDone, Response: "ok"})
			close(command.events)
		}
		h.sessions <- loopSessionRecord{route: voice.Route(), voice: voice}
		h.mu.Lock()
		h.current = voice
		var step func() error
		if len(h.script) > 0 {
			step, h.script = h.script[0], h.script[1:]
		}
		h.mu.Unlock()
		if step == nil {
			return nil
		}
		return step()
	}
	t.Cleanup(func() { realtimeSessionRunner = oldRunner })

	go func() {
		defer close(h.done)
		runRealtimeWakeupModeWithServer(cfg, h.signal, server, runtime, tasks, func(callback func()) (wakeupWatcher, error) {
			h.wakeCallback.Store(&callback)
			return idleWakeupWatcher{}, nil
		})
	}()
	t.Cleanup(func() {
		h.signal <- os.Interrupt
		select {
		case <-h.done:
		case <-time.After(2 * time.Second):
			t.Error("wakeup loop did not stop")
		}
	})
	// The loop publishes voice availability and then installs its wakeup
	// watcher; wait for both.
	h.waitStatus(func(s agent.RealtimeVoiceStatus) bool { return s.Available && h.wakeCallback.Load() != nil }, "the loop to start")
	return h
}

func (h *loopHarness) then(steps ...func() error) {
	h.mu.Lock()
	h.script = append(h.script, steps...)
	h.mu.Unlock()
}

func (h *loopHarness) status() agent.RealtimeVoiceStatus {
	resp, err := http.Get(h.http.URL + "/api/realtime/voice")
	if err != nil {
		h.t.Fatal(err)
	}
	defer resp.Body.Close()
	var status agent.RealtimeVoiceStatus
	if err := json.NewDecoder(resp.Body).Decode(&status); err != nil {
		h.t.Fatal(err)
	}
	return status
}

func (h *loopHarness) waitStatus(ok func(agent.RealtimeVoiceStatus) bool, what string) {
	h.t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for {
		if ok(h.status()) {
			return
		}
		if time.Now().After(deadline) {
			h.t.Fatalf("timed out waiting for %s; status = %+v", what, h.status())
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func (h *loopHarness) post(path, body string) {
	resp, err := http.Post(h.http.URL+path, "application/json", strings.NewReader(body))
	if err != nil {
		h.t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		h.t.Fatalf("POST %s = %s", path, resp.Status)
	}
}

func (h *loopHarness) stop() { h.post("/api/realtime/voice/stop", "") }

// startBrowser opens the voice socket as the Web UI does, and returns a
// function that withdraws the start by disconnecting.
func (h *loopHarness) startBrowser() (withdraw func()) {
	h.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	conn, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(h.http.URL, "http")+"/api/realtime/voice/ws", nil)
	if err != nil {
		h.t.Fatal(err)
	}
	// The server first asks for the microphone. Take that frame before anyone
	// closes the socket: the websocket library stalls the close handshake for
	// five seconds when it races with a server write.
	if _, _, err := conn.Read(ctx); err != nil {
		h.t.Fatal(err)
	}
	return func() { _ = conn.Close(websocket.StatusNormalClosure, "") }
}

func (h *loopHarness) nextSession(what string) loopSessionRecord {
	h.t.Helper()
	select {
	case record := <-h.sessions:
		return record
	case <-time.After(2 * time.Second):
		h.t.Fatalf("no session ran for %s", what)
		return loopSessionRecord{}
	}
}

// noSession fails if any session runs, including one that already started
// and ended before this call.
func (h *loopHarness) noSession(what string) {
	h.t.Helper()
	select {
	case record := <-h.sessions:
		h.t.Fatalf("%s opened a %s session", what, record.route)
	case <-time.After(300 * time.Millisecond):
	}
}

func TestWakeupLoopDeviceActivationDuringWiFiResume(t *testing.T) {
	for _, stop := range []bool{false, true} {
		t.Run(map[bool]string{false: "reconnect", true: "stop"}[stop], func(t *testing.T) {
			h := newLoopHarness(t, nil)
			resume := h.server.BeginWiFiSuspend()
			h.wake()
			h.waitStatus(func(s agent.RealtimeVoiceStatus) bool {
				return s.State == "connecting" && s.Route == agent.RealtimeAudioRouteDevice
			}, "device activation while offline")
			h.noSession("Wi-Fi still offline")
			if stop {
				h.stop()
			}
			resume()
			if !stop {
				if got := h.nextSession("Wi-Fi restored").route; got != agent.RealtimeAudioRouteDevice {
					t.Fatalf("resumed route = %s", got)
				}
			}
			h.noSession("cancelled or duplicate activation")
			h.waitStatus(func(s agent.RealtimeVoiceStatus) bool { return s.State == "idle" }, "voice idle")
		})
	}
}

// A stop pressed while the provider is rotating a session ends voice: the
// loop does not reconnect, and voice returns to idle.
func TestWakeupLoopStopDuringRotationEndsVoice(t *testing.T) {
	h := newLoopHarness(t, nil)
	h.then(func() error {
		h.stop()
		return realtimevoice.ErrSessionRotated
	})

	h.wake()
	if got := h.nextSession("the wake activation").route; got != agent.RealtimeAudioRouteDevice {
		t.Fatalf("first session route = %s, want device", got)
	}
	h.noSession("a stop during rotation")
	h.waitStatus(func(s agent.RealtimeVoiceStatus) bool { return s.State == "idle" }, "voice idle after stop")
}

// A provider rotation continues the same conversation: the browser keeps
// carrying the audio and a mute set before the rotation still applies.
func TestWakeupLoopRotationKeepsBrowserConversation(t *testing.T) {
	h := newLoopHarness(t, nil)
	rotatedDone := make(chan struct{})
	h.then(func() error {
		h.post("/api/realtime/voice/mute", `{"muted":true}`)
		return realtimevoice.ErrSessionRotated
	}, func() error {
		<-rotatedDone
		return nil
	})
	defer h.startBrowser()()

	first := h.nextSession("the browser start")
	second := h.nextSession("the rotated session")
	defer close(rotatedDone)
	if first.route != agent.RealtimeAudioRouteWeb || second.voice != first.voice {
		t.Fatalf("rotation ran %s then %s sessions on different conversations=%t; want one browser conversation",
			first.route, second.route, second.voice != first.voice)
	}
	if !second.voice.Muted() {
		t.Fatal("the microphone mute was lost across the rotation")
	}
}

// A wake word or button press during a conversation must not open the board
// microphone once that conversation ends.
func TestWakeupLoopIgnoresBoardWakeupDuringSession(t *testing.T) {
	h := newLoopHarness(t, nil)
	h.then(func() error {
		h.wake()
		return nil
	})
	defer h.startBrowser()()

	if got := h.nextSession("the browser start").route; got != agent.RealtimeAudioRouteWeb {
		t.Fatalf("first session route = %s, want web", got)
	}
	h.noSession("a board wakeup during a browser session")
	// In standby the same wakeup starts a device session. Presses closer
	// together than the debounce interval are dropped before they reach the
	// loop, so let it pass first.
	h.waitStatus(func(s agent.RealtimeVoiceStatus) bool { return s.State == "idle" }, "voice idle")
	time.Sleep(wakeupDebounceInterval)
	h.wake()
	if got := h.nextSession("a wakeup in standby").route; got != agent.RealtimeAudioRouteDevice {
		t.Fatalf("standby wakeup opened a %s session, want device", got)
	}
}

// A browser start withdrawn before the loop reaches it must not hide a task
// update queued behind it: the update still opens a device session. The
// update finishes while the withdrawn wakeup is being processed, so its
// notification arrives after the loop has already looked at the tasks.
func TestWakeupLoopWithdrawnBrowserStartKeepsTaskUpdate(t *testing.T) {
	tasks := agenttask.NewManager(staticTaskRunner{result: "done"})
	defer tasks.Close()
	h := newLoopHarness(t, tasks)

	finishTask := func() {
		if _, err := tasks.Create("background work"); err != nil {
			t.Error(err)
			return
		}
		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			if pending, _ := tasks.TerminalState(); len(pending) > 0 {
				return
			}
			time.Sleep(time.Millisecond)
		}
		t.Error("task did not finish")
	}
	// The browser start is withdrawn before the loop claims it; the task
	// completes just as the loop processes that withdrawn wakeup.
	// The loop can reach the hook before startBrowser returns, so hand the
	// withdraw function over through a channel.
	withdrawReady := make(chan func(), 1)
	taskFinished := make(chan struct{})
	first := true
	oldClaim := realtimeBeforeClaim
	realtimeBeforeClaim = func() {
		if !first {
			return
		}
		first = false
		withdraw, ok := <-withdrawReady
		if !ok {
			return // The browser start failed, so the test is over.
		}
		withdraw()
		// Wait until the controller has dropped the browser start.
		deadline := time.Now().Add(2 * time.Second)
		for h.server.RealtimeVoicePending() && time.Now().Before(deadline) {
			time.Sleep(time.Millisecond)
		}
		finishTask()
		close(taskFinished)
	}
	t.Cleanup(func() { realtimeBeforeClaim = oldClaim })
	// startBrowser may end the test. Closing the channel then releases the hook,
	// so the loop can stop during cleanup.
	func() {
		defer close(withdrawReady)
		withdrawReady <- h.startBrowser()
	}()
	select {
	case <-taskFinished:
	case <-time.After(5 * time.Second):
		t.Fatal("the withdrawn wakeup was not processed")
	}

	h.noSession("a task update after the browser activation was withdrawn")
}

func TestWakeupLoopPersistedTaskResultWaitsForUser(t *testing.T) {
	queue, err := eventqueue.Open("")
	if err != nil {
		t.Fatal(err)
	}
	tasks := agenttask.NewManager(staticTaskRunner{result: "done"})
	t.Cleanup(tasks.Close)
	if err := tasks.SetDeliveryQueue(queue); err != nil {
		t.Fatal(err)
	}
	h := newLoopHarness(t, tasks)
	changed := queue.Subscribe()
	if _, err := tasks.Create("background work"); err != nil {
		t.Fatal(err)
	}
	select {
	case <-changed:
	case <-time.After(time.Second):
		t.Fatal("task result was not published")
	}
	h.noSession("a persisted task result")
	h.post("/api/chat", `{"message":"hello"}`)
	if got := h.nextSession("the user chat request").route; got != agent.RealtimeAudioRouteText {
		t.Fatalf("user chat opened %s, want text", got)
	}
	if len(queue.ListPending()) != 1 {
		t.Fatal("task result was lost before delivery")
	}
}

// A typed chat message on its own opens a text session: no microphone or
// speaker, and no voice mode in the Web UI. A wake word, button press or
// browser voice start during it ends the text session and opens voice.
func TestWakeupLoopChatOpensTextSessionUntilVoiceIsRequested(t *testing.T) {
	for _, tc := range []struct {
		name  string
		voice func(*loopHarness) (cleanup func())
		route agent.RealtimeAudioRoute
	}{
		{"wake word", func(h *loopHarness) func() { h.wake(); return func() {} }, agent.RealtimeAudioRouteDevice},
		{"browser start", func(h *loopHarness) func() { return h.startBrowser() }, agent.RealtimeAudioRouteWeb},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newLoopHarness(t, nil)
			textStopped := make(chan struct{})
			h.then(func() error {
				// The text session runs until voice is requested.
				<-h.currentSession().StopRequested()
				close(textStopped)
				return nil
			})
			h.post("/api/chat", `{"message":"hello"}`)

			text := h.nextSession("the chat request")
			if text.route != agent.RealtimeAudioRouteText {
				t.Fatalf("chat request opened a %s session, want text", text.route)
			}
			if status := h.status(); status.State != "idle" {
				t.Fatalf("status during a text session = %+v, want idle", status)
			}
			defer tc.voice(h)()
			select {
			case <-textStopped:
			case <-time.After(2 * time.Second):
				t.Fatal("a voice request did not end the text session")
			}
			if got := h.nextSession("the voice request").route; got != tc.route {
				t.Fatalf("voice request opened a %s session, want %s", got, tc.route)
			}
		})
	}
}

// currentSession returns the session the running script step belongs to.
func (h *loopHarness) currentSession() *agent.RealtimeVoiceSession {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.current
}

// idleWakeupWatcher stands in for the MCU and GPIO wakeup sources.
type idleWakeupWatcher struct{}

func (idleWakeupWatcher) Start() error { return nil }
func (idleWakeupWatcher) Stop()        {}

func TestUserAgentStandbyNotificationRequiresPhoneSuccess(t *testing.T) {
	q, err := eventqueue.Open("")
	if err != nil {
		t.Fatal(err)
	}
	tasks := agenttask.NewManager(staticTaskRunner{result: "<tts>Drink water.</tts>Drink water!"})
	t.Cleanup(tasks.Close)
	if err := tasks.SetDeliveryQueue(q); err != nil {
		t.Fatal(err)
	}
	h := newLoopHarness(t, tasks)
	poll := func() []agent.BridgeCommand {
		t.Helper()
		resp, err := http.Get(h.http.URL + "/api/phone-bridge/commands?platform=ios&phone_id=test&app_state=background&pip_bridge_enabled=true")
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var page agent.PollCommandsResponse
		if err := json.NewDecoder(resp.Body).Decode(&page); err != nil {
			t.Fatal(err)
		}
		return page.Commands
	}
	poll() // establish a background notification route before publishing
	for _, success := range []bool{true, false} {
		if _, err := tasks.Create("water"); err != nil {
			t.Fatal(err)
		}
		var commands []agent.BridgeCommand
		for deadline := time.Now().Add(3 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
			if commands = poll(); len(commands) != 0 {
				break
			}
		}
		if len(commands) != 1 || commands[0].Type != "notification_send" {
			t.Fatalf("commands=%+v", commands)
		}
		var data struct {
			Body string `json:"body"`
		}
		if err := json.Unmarshal(commands[0].Payload, &data); err != nil || data.Body != "Drink water." {
			t.Fatalf("notification=%s", commands[0].Payload)
		}
		if len(q.ListPending()) != 1 {
			t.Fatal("settled before phone reply")
		}
		changed := q.Subscribe()
		if success {
			h.post("/api/phone-bridge/results", `{"id":"`+commands[0].ID+`","data":{"notification_id":"water"}}`)
			select {
			case <-changed:
			case <-time.After(2 * time.Second):
				t.Fatal("phone success did not settle the result")
			}
			if len(q.ListPending()) != 0 {
				t.Fatal("delivered result still pending")
			}
			resp, err := http.Get(h.http.URL + "/api/conversation")
			if err != nil {
				t.Fatal(err)
			}
			conversation, _ := io.ReadAll(resp.Body)
			resp.Body.Close()
			if !strings.Contains(string(conversation), `"content":"Drink water."`) {
				t.Fatalf("notified result is missing from the conversation: %s", conversation)
			}
		} else {
			h.post("/api/phone-bridge/results", `{"id":"`+commands[0].ID+`","error":{"code":"denied","message":"permission denied"}}`)
			time.Sleep(1100 * time.Millisecond)
			if len(q.ListPending()) != 1 || len(poll()) != 0 {
				t.Fatal("rejected result was lost or resent")
			}
		}
	}
	h.noSession("standby notifications")
	h.wake()
	h.nextSession("user activation")
	if len(newRealtimeTaskEvents(tasks).pending()) != 1 {
		t.Fatal("failed notification not available to foreground")
	}
}
