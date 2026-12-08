package agent

import (
	"aico-agent/internal/stream"
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"aico-agent/internal/agent/messages"
)

func TestLiveActivityManagerLifecycle(t *testing.T) {
	manager := NewLiveActivityManager(LiveActivityConfig{}, "en-US", newTestLogger())
	if manager == nil {
		t.Fatal("NewLiveActivityManager() = nil")
	}
	state := manager.StartTask("req-1", "Open Settings and enable Wi-Fi")
	if state == nil || state.Status != LiveActivityStatusRunning || state.Locale != "en-US" || !state.CanStop || state.Progress <= 0 {
		t.Fatalf("StartTask() state = %#v", state)
	}
	state = manager.CompleteTask("req-1", "Wi-Fi is on")
	want := LiveActivityDisplay{Stage: LiveActivityStageCompleted, Title: "Task completed", Short: "Done", Detail: "Wi-Fi is on"}
	if state == nil || state.Status != LiveActivityStatusCompleted || state.Display != want || state.CanStop || state.Progress != 1 || state.EndedAt == nil {
		t.Fatalf("CompleteTask() state = %#v", state)
	}
}

func TestLiveActivityManagerDisablingCancelsAllRunningTasks(t *testing.T) {
	manager := NewLiveActivityManager(LiveActivityConfig{}, "en-US", newTestLogger())
	manager.StartTask("req-1", "First task")
	manager.StartTask("req-2", "Second task")

	manager.Reconfigure(LiveActivityConfig{Enabled: new(bool)}, "en-US")

	for _, requestID := range []string{"req-1", "req-2"} {
		state := manager.Snapshot(requestID)
		if state == nil || state.Status != LiveActivityStatusCanceled || state.Display.Stage != LiveActivityStageCanceled {
			t.Fatalf("state[%s] = %#v, want canceled", requestID, state)
		}
	}
}

// One run through the board's display rules: every event leaves the phone a
// stage, its words, and the timer the stage needs.
func TestLiveActivityDisplayFollowsTheRun(t *testing.T) {
	manager := NewLiveActivityManager(LiveActivityConfig{}, "en-US", newTestLogger())
	manager.StartTask("req", "Send the report")
	base := time.Now().Add(-time.Minute)
	at := func(seconds int) time.Time { return base.Add(time.Duration(seconds) * time.Second) }
	notConnected := `{"ok":false,"error":"phone bridge not connected"}`

	steps := []struct {
		name   string
		event  RunEvent
		want   LiveActivityDisplay
		timer  time.Time // zero: no timer
		status string
	}{
		{
			name:  "model request",
			event: RunEvent{Type: runEventModelTurnStart, Timestamp: at(1)},
			want:  LiveActivityDisplay{Stage: LiveActivityStageThinking, Title: "Thinking", Short: "Think", Detail: "Analyzing the task and preparing the next step"},
			timer: at(1),
		},
		{
			name:  "reasoning keeps the model timer",
			event: RunEvent{Type: runEventReasoningDelta, ReasoningContent: "The report is in Mail", Timestamp: at(2)},
			want:  LiveActivityDisplay{Stage: LiveActivityStageThinking, Title: "Thinking", Short: "Think", Detail: "Analyzing the task and preparing the next step"},
			timer: at(1),
		},
		{
			name:  "tap",
			event: RunEvent{Type: runEventToolCall, ToolName: "touch_gesture", ToolInput: `{"type":"tap"}`, Timestamp: at(3)},
			want:  LiveActivityDisplay{Stage: LiveActivityStageActing, Title: "Working", Short: "Tap", Detail: "Tapping the screen", ToolLabel: "Touch"},
			timer: at(3),
		},
		{
			name:  "screen read after the tap",
			event: RunEvent{Type: runEventToolProgress, ProgressKey: toolProgressReadScreen, Timestamp: at(4)},
			want:  LiveActivityDisplay{Stage: LiveActivityStageObserving, Title: "Checking screen", Short: "Screen", Detail: "Reading the screen after the action", ToolLabel: "Touch"},
			timer: at(4),
		},
		{
			name:  "tap done",
			event: RunEvent{Type: "tool_result", ToolName: "touch_gesture", Timestamp: at(5)},
			want:  LiveActivityDisplay{Stage: LiveActivityStageActing, Title: "Working", Short: "Touch", Detail: "Action sent; checking result", ToolLabel: "Touch"},
		},
		{
			name:  "app search names the tool in words",
			event: RunEvent{Type: runEventToolCall, ToolName: toolSearchLaunchApp, ToolInput: `{"query":"Mail"}`, Timestamp: at(6)},
			want:  LiveActivityDisplay{Stage: LiveActivityStageActing, Title: "Working", Short: "Open app", Detail: "Finding and opening the app", ToolLabel: "Find and open app"},
			timer: at(6),
		},
		{
			name:  "accepted launch waits for the screen",
			event: RunEvent{Type: "tool_result", ToolName: toolSearchLaunchApp, Timestamp: at(7)},
			want:  LiveActivityDisplay{Stage: LiveActivityStageObserving, Title: "Checking screen", Short: "Screen", Detail: "Launch requested; checking the target screen", ToolLabel: "Find and open app"},
		},
		{
			name:  "link",
			event: RunEvent{Type: runEventToolCall, ToolName: toolOpenURL, ToolInput: `{"url":"https://example.com"}`, Timestamp: at(8)},
			want:  LiveActivityDisplay{Stage: LiveActivityStageActing, Title: "Working", Short: "Link", Detail: "Opening example.com", ToolLabel: "Open link"},
			timer: at(8),
		},
		{
			name:  "progress in the same stage keeps the tool timer",
			event: RunEvent{Type: runEventToolProgress, ProgressKey: toolProgressBrowserSearch, Timestamp: at(9)},
			want:  LiveActivityDisplay{Stage: LiveActivityStageActing, Title: "Working", Short: "Link", Detail: "Opening the browser through system search", ToolLabel: "Open link"},
			timer: at(8),
		},
		{
			name:  "tool outside the catalog",
			event: RunEvent{Type: runEventToolCall, ToolName: "mcp_ticket_lookup", Timestamp: at(10)},
			want:  LiveActivityDisplay{Stage: LiveActivityStageActing, Title: "Working", Short: "Tool", Detail: "Using a tool", ToolLabel: "Use tool"},
			timer: at(10),
		},
		{
			name:  "clipboard",
			event: RunEvent{Type: runEventToolCall, ToolName: toolBridgeClipboard, ToolInput: `{"action":"read"}`, Timestamp: at(11)},
			want:  LiveActivityDisplay{Stage: LiveActivityStageActing, Title: "Working", Short: "Clipboard", Detail: "Reading clipboard", ToolLabel: "Clipboard"},
			timer: at(11),
		},
		{
			name:   "closed app asks for Aico App",
			event:  RunEvent{Type: "tool_result", ToolName: toolBridgeClipboard, Content: notConnected, Timestamp: at(12)},
			want:   LiveActivityDisplay{Stage: LiveActivityStageWaitingApp, Title: "Open Aico App", Short: "Open app", Detail: "Open Aico App to continue"},
			status: LiveActivityStatusNeedsApp,
		},
		{
			name:   "the model's next request keeps the prompt",
			event:  RunEvent{Type: runEventModelTurnStart, Timestamp: at(13)},
			want:   LiveActivityDisplay{Stage: LiveActivityStageWaitingApp, Title: "Open Aico App", Short: "Open app", Detail: "Open Aico App to continue"},
			status: LiveActivityStatusNeedsApp,
		},
		{
			name:  "screenshot",
			event: RunEvent{Type: runEventToolCall, ToolName: "screenshot", Timestamp: at(14)},
			want:  LiveActivityDisplay{Stage: LiveActivityStageObserving, Title: "Checking screen", Short: "Screen", Detail: "Checking the screen", ToolLabel: "Look at screen"},
			timer: at(14),
		},
		{
			name:  "a failed tool shows no error text",
			event: RunEvent{Type: "tool_result", ToolName: "screenshot", IsError: true, Content: "capture of 4111 1111 timed out", Timestamp: at(15)},
			want:  LiveActivityDisplay{Stage: LiveActivityStageRecovering, Title: "Action blocked", Short: "Blocked", Detail: "Problem: Look at screen", ToolLabel: "Look at screen"},
		},
		{
			name:  "plan",
			event: RunEvent{Type: "role_output", Role: "agent", Content: `{"plan":["Open Maps","Search restaurant"]}`, Timestamp: at(16)},
			want:  LiveActivityDisplay{Stage: LiveActivityStageThinking, Title: "Thinking", Short: "Think", Detail: "Planning: Open Maps"},
			timer: at(16),
		},
		{
			name:  "an answer shows only its spoken text",
			event: RunEvent{Type: "role_output", Role: "task", Content: "<tts>One new message</tts>\n\nFrom the billing office", Timestamp: at(17)},
			want:  LiveActivityDisplay{Stage: LiveActivityStageAnswering, Title: "Preparing results", Short: "Summarize", Detail: "One new message"},
		},
	}
	for _, step := range steps {
		state := manager.UpdateFromRunEvent("req", step.event)
		if state == nil {
			t.Fatalf("%s: state = nil", step.name)
		}
		got := state.Display
		got.TimerStartedAt = nil
		if got != step.want {
			t.Errorf("%s: display = %+v, want %+v", step.name, got, step.want)
		}
		if timer := state.Display.TimerStartedAt; (timer == nil) != step.timer.IsZero() || (timer != nil && !timer.Equal(step.timer)) {
			t.Errorf("%s: timer = %v, want %v", step.name, timer, step.timer)
		}
		if status := firstNonEmptyString([]string{step.status, LiveActivityStatusRunning}); state.Status != status {
			t.Errorf("%s: status = %q, want %q", step.name, state.Status, status)
		}
	}
}

func TestLiveActivityDisplayUsesTheAgentLanguage(t *testing.T) {
	manager := NewLiveActivityManager(LiveActivityConfig{}, "zh-CN", newTestLogger())
	manager.StartTask("req", "预订餐厅")

	state := manager.UpdateFromRunEvent("req", RunEvent{Type: runEventToolCall, ToolName: toolOpenApp, ToolInput: `{"app":"地图"}`})
	want := LiveActivityDisplay{Stage: LiveActivityStageActing, Title: "操作中", Short: "打开应用", Detail: "正在打开地图", ToolLabel: "打开应用"}
	if got := state.Display; got.TimerStartedAt == nil || state.Locale != "zh-CN" {
		t.Fatalf("zh state = %#v", state)
	} else if got.TimerStartedAt = nil; got != want {
		t.Fatalf("zh display = %+v, want %+v", got, want)
	}
	state = manager.UpdateFromRunEvent("req", RunEvent{Type: runEventToolProgress, ProgressKey: toolProgressOpenTargetApp})
	if state.Display.Short != "跳转" || state.Display.Detail != "即将跳转，正在打开目标应用" {
		t.Fatalf("zh progress = %+v", state.Display)
	}

	manager.Reconfigure(LiveActivityConfig{}, "en-US")
	state = manager.UpdateFromRunEvent("req", RunEvent{Type: runEventToolCall, ToolName: "screenshot"})
	if state.Locale != "en-US" || state.Display.Detail != "Checking the screen" || state.Display.ToolLabel != "Look at screen" {
		t.Fatalf("display after switching to English = %#v", state)
	}
}

func TestLiveActivityOpenURLDetailFollowsTheScheme(t *testing.T) {
	tests := map[string]string{
		"https://example.com/path?token=secret":   "Opening example.com",
		"sms:+15551234567?body=hello":             "Opening message composer",
		"mailto:user@example.com?subject=hello":   "Opening email composer",
		"tel:+15551234567":                        "Opening phone",
		"shortcuts://run-shortcut?name=Commuting": "Opening link",
	}
	manager := NewLiveActivityManager(LiveActivityConfig{}, "en-US", newTestLogger())
	manager.StartTask("req", "Open a link")
	for url, want := range tests {
		state := manager.UpdateFromRunEvent("req", RunEvent{Type: runEventToolCall, ToolName: toolOpenURL, ToolInput: jsonString(map[string]string{"url": url})})
		if state.Display.Detail != want {
			t.Errorf("open_url %s: detail = %q, want %q", url, state.Display.Detail, want)
		}
	}
}

func TestLiveActivityManagerKeepsHumanHandoffVisible(t *testing.T) {
	manager := NewLiveActivityManager(LiveActivityConfig{}, "en-US", newTestLogger())
	manager.StartTask("req-handoff", "Complete login")
	handoff := `{"reason":"verification_code","details":"A verification code is required","suggested_action":"请在手机上输入验证码"}`

	for _, event := range []RunEvent{
		{Type: runEventToolCall, ToolName: toolUserActionStep, ToolInput: handoff},
		{Type: "tool_result", ToolName: toolUserActionStep, Content: `{"status":"HUMAN_HANDOFF_REQUESTED","suggested_action":"请在手机上输入验证码"}`},
		{Type: runEventModelTurnStart},
		{Type: "assistant_output", Role: "assistant", Content: "Please enter the code"},
	} {
		state := manager.UpdateFromRunEvent("req-handoff", event)
		if state.Status != LiveActivityStatusNeedsApp || state.Display.Stage != LiveActivityStageWaitingUser ||
			state.Display.Detail != "请在手机上输入验证码" || state.ShowsProgress || state.Display.TimerStartedAt != nil {
			t.Fatalf("after %s: state = %#v, want takeover instructions", event.Type, state)
		}
	}

	state := manager.CompleteTask("req-handoff", "请在手机上输入验证码")
	if state.Status != LiveActivityStatusNeedsApp || state.Display.Stage != LiveActivityStageWaitingUser || state.CanStop || state.EndedAt != nil {
		t.Fatalf("handoff completion = %#v, want paused non-terminal state", state)
	}

	// A rejected request does not make the task wait for the user.
	manager.StartTask("req-rejected", "Complete login")
	manager.UpdateFromRunEvent("req-rejected", RunEvent{Type: runEventToolCall, ToolName: toolUserActionStep, ToolInput: `{"details":""}`})
	manager.UpdateFromRunEvent("req-rejected", RunEvent{Type: "tool_result", ToolName: toolUserActionStep, IsError: true, Content: "details is required"})
	if state := manager.CompleteTask("req-rejected", "Done"); state.Status != LiveActivityStatusCompleted {
		t.Fatalf("rejected handoff completion = %#v, want completed", state)
	}
}

// The phone draws catalog words as given, so each must exist in both Agent
// languages and the compact word must fit the compact Dynamic Island.
func TestLiveActivityCatalogWordsFitThePhone(t *testing.T) {
	for name := range builtInToolSpecMetadata {
		if _, ok := liveActivityTools[name]; !ok {
			t.Errorf("built-in tool %s has no display definition", name)
		}
	}
	stages := map[string]bool{}
	for stage, words := range liveActivityStages {
		stages[stage] = true
		checkLiveActivityWords(t, "stage "+stage, words.title, words.short)
	}
	for name, tool := range liveActivityTools {
		if !stages[tool.stage] {
			t.Errorf("tool %s: unknown stage %q", name, tool.stage)
		}
		checkLiveActivityWords(t, "tool "+name, tool.label, tool.step, tool.short)
	}
	checkLiveActivityWords(t, "phone words", liveActivityConnectingDetail, liveActivityConnectedDetail,
		liveActivityDisconnectedDetail, liveActivityVoiceActive, liveActivityEndVoice, liveActivityEndingVoice,
		liveActivityStopTask, liveActivityVoiceSpeaking.title, liveActivityVoiceSpeaking.short)
	checkLiveActivityWords(t, "unknown tool", liveActivityUnknownTool.label, liveActivityUnknownTool.step, liveActivityUnknownTool.short)
	for key, step := range liveActivityProgressSteps {
		if !stages[step.stage] {
			t.Errorf("progress %s: unknown stage %q", key, step.stage)
		}
		checkLiveActivityWords(t, "progress "+key, step.detail, step.short)
	}
}

// checkLiveActivityWords checks that each copy has both languages and that the
// last one, the compact word, fits.
func checkLiveActivityWords(t *testing.T, name string, words ...liveActivityCopy) {
	t.Helper()
	for _, w := range words {
		if strings.TrimSpace(w.zh) == "" || strings.TrimSpace(w.en) == "" {
			t.Errorf("%s: missing a language in %+v", name, w)
		}
	}
	short := words[len(words)-1]
	if len([]rune(short.zh)) > liveActivityShortMaxZH || len([]rune(short.en)) > liveActivityShortMaxEN {
		t.Errorf("%s: compact word %+v is too long", name, short)
	}
}

func TestServerLabelsChatToolsInTheAgentLanguage(t *testing.T) {
	server := &Server{liveActivity: NewLiveActivityManager(LiveActivityConfig{}, "zh-CN", newTestLogger())}
	searchLabel := liveActivityToolFor(toolSearchLaunchApp).label.in("zh-CN")
	for tool, want := range map[string]string{toolSearchLaunchApp: searchLabel, "mcp_ticket_lookup": liveActivityUnknownTool.label.in("zh-CN"), "": ""} {
		if got := server.withToolLabel(Message{Type: runEventToolCall, ToolName: tool}).ToolLabel; got != want {
			t.Errorf("tool %q: label = %q, want %q", tool, got, want)
		}
	}
	server.runtime = &Runtime{config: Config{Locale: "zh-CN"}}
	server.liveActivity = nil
	if got := server.withToolLabel(Message{ToolName: toolSearchLaunchApp}).ToolLabel; got != searchLabel {
		t.Errorf("Live Activity disabled: chat label = %q", got)
	}
}

func TestLiveActivityKeepsScreenAnalysisVisible(t *testing.T) {
	manager := NewLiveActivityManager(LiveActivityConfig{}, "en-US", newTestLogger())
	manager.StartTask("screen", "Check screen")
	manager.UpdateFromRunEvent("screen", RunEvent{Type: runEventModelTurnStart, ObservingScreen: true})
	state := manager.UpdateFromRunEvent("screen", RunEvent{Type: runEventReasoningDelta, ReasoningContent: "private reasoning"})
	if state.Display.Stage != LiveActivityStageObserving || strings.Contains(state.Display.Detail, "private") {
		t.Fatalf("screen analysis = %+v", state.Display)
	}
	state = manager.UpdateFromRunEvent("screen", RunEvent{Type: runEventModelTurnStart})
	if state.Display.Stage != LiveActivityStageThinking {
		t.Fatalf("text-only model turn = %+v", state.Display)
	}
}

func TestModelInputObservesScreen(t *testing.T) {
	for _, tc := range []struct {
		name        string
		attachments []messages.Attachment
		want        bool
	}{
		{name: "text input"},
		{name: "user photo", attachments: []messages.Attachment{{MIMEType: "image/png", FilePath: "photo.png"}}},
		{name: "screen observation", attachments: []messages.Attachment{{MIMEType: "image/jpeg", Source: messages.AttachmentSourceScreenshotObservation}}, want: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := modelInputObservesScreen([]messages.Message{{Role: messages.MessageRoleState, Attachments: tc.attachments}}); got != tc.want {
				t.Errorf("observes screen = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestLiveActivityManagerSnapshotActive(t *testing.T) {
	manager := NewLiveActivityManager(LiveActivityConfig{}, "en-US", newTestLogger())
	manager.StartTask("req-1", "First task")
	if active := manager.SnapshotActive(); active == nil || active.RequestID != "req-1" {
		t.Fatalf("active state = %#v, want req-1", active)
	}
	manager.CompleteTask("req-1", "Done")
	if active := manager.SnapshotActive(); active == nil || active.RequestID != "req-1" || active.Status != LiveActivityStatusCompleted {
		t.Fatalf("active terminal state = %#v, want completed req-1", active)
	}

	// Of two running activities, whichever ends first must not hide the other
	// one's stop control, with no event in between to reselect it.
	for _, endFirst := range []string{"older", "newer"} {
		manager := NewLiveActivityManager(LiveActivityConfig{}, "en-US", newTestLogger())
		manager.StartTask("older", "Chat")
		manager.StartTask("newer", "Background task")
		if active := manager.SnapshotActive(); active == nil || active.RequestID != "newer" {
			t.Fatalf("active state = %#v, want newer", active)
		}
		manager.CancelTask(endFirst)
		running := map[string]string{"older": "newer", "newer": "older"}[endFirst]
		if active := manager.SnapshotActive(); active == nil || active.RequestID != running || !active.CanStop {
			t.Fatalf("%s ended first: active state = %#v, want running %s", endFirst, active, running)
		}
	}
}

func TestLiveActivityCompletedRetentionExpiresAndWakesPhone(t *testing.T) {
	for _, replacement := range []string{"none", "new task", "restarted task"} {
		t.Run(replacement, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				manager := NewLiveActivityManager(LiveActivityConfig{}, "en-US", newTestLogger())
				// Observe wake enqueueing without starting the permanent notifier.
				manager.localNotifyQueue = make(chan struct{}, 1)
				manager.SetVoiceActive(true)
				manager.StartTask("first", "First task")
				manager.CompleteTask("first", "<tts>Done</tts>\n\nThe full written answer")
				<-manager.localNotifyQueue
				if state := manager.Snapshot("first"); state.Display.Detail != "Done" {
					t.Fatalf("result detail = %q, want the spoken summary without markup", state.Display.Detail)
				}
				time.Sleep(liveActivityCompletedRetention - time.Nanosecond)
				if state := manager.SnapshotCurrentForPhone(""); state.Status != LiveActivityStatusCompleted {
					t.Fatalf("result expired early: %+v", state)
				}
				wantID := "aico_standby"
				if replacement != "none" {
					wantID = "second"
					if replacement == "restarted task" {
						wantID = "first"
					}
					manager.StartTask(wantID, "Next task")
					if state := manager.SnapshotCurrentForPhone(""); state.RequestID != wantID || !state.CanStop {
						t.Fatalf("new work did not replace the retained result: %+v", state)
					}
					<-manager.localNotifyQueue
				}
				time.Sleep(time.Nanosecond)
				synctest.Wait()
				state := manager.SnapshotCurrentForPhone("")
				if state.RequestID != wantID || !state.VoiceActive {
					t.Fatalf("expired completion replaced current task or voice: %+v", state)
				}
				select {
				case <-manager.localNotifyQueue:
					if replacement == "restarted task" {
						t.Fatal("old completion cleanup changed a restarted task")
					}
				default:
					if replacement != "restarted task" {
						t.Fatal("completion expiry did not wake the phone")
					}
				}
			})
		})
	}
}

func TestLiveActivityManagerSnapshotActiveForPhone(t *testing.T) {
	manager := NewLiveActivityManager(LiveActivityConfig{}, "en-US", newTestLogger())
	manager.StartTask("req-phone-a", "First phone", "phone-a")
	manager.StartTask("req-phone-b", "Second phone", "phone-b")

	active := manager.SnapshotActiveForPhone("phone-a")
	if active == nil || active.RequestID != "req-phone-a" || active.PhoneID != "phone-a" {
		t.Fatalf("active state for phone-a = %#v, want req-phone-a", active)
	}

	active = manager.SnapshotActiveForPhone("phone-b")
	if active == nil || active.RequestID != "req-phone-b" || active.PhoneID != "phone-b" {
		t.Fatalf("active state for phone-b = %#v, want req-phone-b", active)
	}

	if active := manager.SnapshotActiveForPhone("phone-missing"); active != nil {
		t.Fatalf("active state for missing phone = %#v, want nil", active)
	}
}

func TestLiveActivityManagerSnapshotActiveForPhoneIncludesUnscopedLocalTask(t *testing.T) {
	manager := NewLiveActivityManager(LiveActivityConfig{}, "en-US", newTestLogger())
	manager.StartTask("req-local", "Hardware initiated task")

	active := manager.SnapshotActiveForPhone("phone-a")
	if active == nil || active.RequestID != "req-local" || active.PhoneID != "" {
		t.Fatalf("active unscoped state = %#v, want req-local", active)
	}
}

func TestLiveActivityManagerCoalescesLocalBLEWake(t *testing.T) {
	manager := NewLiveActivityManager(LiveActivityConfig{}, "en-US", newTestLogger())
	started := make(chan struct{}, 1)
	release := make(chan struct{})
	reasons := make(chan string, 4)
	manager.SetLocalUpdateNotifier(func(ctx context.Context, reason string) error {
		reasons <- reason
		select {
		case started <- struct{}{}:
		default:
		}
		select {
		case <-release:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	})

	manager.StartTask("req-1", "Open Settings")
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("local BLE notifier did not start")
	}
	for i := 0; i < 10; i++ {
		manager.UpdateFromRunEvent("req-1", RunEvent{
			Type:      runEventToolCall,
			ToolName:  "screenshot",
			Timestamp: time.Now(),
		})
	}
	manager.CompleteTask("req-1", "Done")
	close(release)

	deadline := time.After(2 * time.Second)
	for len(reasons) < 2 {
		select {
		case <-deadline:
			t.Fatalf("local BLE wake count = %d, want coalesced trailing update", len(reasons))
		default:
			time.Sleep(10 * time.Millisecond)
		}
	}
	if first, second := <-reasons, <-reasons; first != "live_activity" || second != "live_activity" {
		t.Fatalf("local BLE reasons = %q, %q", first, second)
	}
	time.Sleep(100 * time.Millisecond)
	if extra := len(reasons); extra != 0 {
		t.Fatalf("local BLE notifier emitted %d uncoalesced extra wake(s)", extra)
	}
}

func TestServerLiveActivityRegistrationRouteRemoved(t *testing.T) {
	server := &Server{logger: newTestLogger()}
	req := httptest.NewRequest(http.MethodPost, "/api/live-activity/registrations", nil)
	rec := httptest.NewRecorder()

	server.Handler().ServeHTTP(rec, req)

	if rec.Code != http.StatusNotFound {
		t.Fatalf("registration status = %d body=%s, want 404", rec.Code, rec.Body.String())
	}
}

func TestServerLiveActivityStatus(t *testing.T) {
	server := &Server{logger: newTestLogger(), liveActivity: NewLiveActivityManager(LiveActivityConfig{}, "en-US", newTestLogger())}
	server.liveActivity.StartTask("req-1", "Do a task")

	statusReq := liveActivityLoopbackRequest("/api/live-activity/status?request_id=%20req-1%20")
	statusRec := httptest.NewRecorder()
	server.handleLiveActivityStatus(statusRec, statusReq)
	if statusRec.Code != http.StatusOK {
		t.Fatalf("status code = %d body=%s", statusRec.Code, statusRec.Body.String())
	}
	var statusResp struct {
		Status       string            `json:"status"`
		LiveActivity LiveActivityState `json:"live_activity"`
	}
	if err := json.NewDecoder(statusRec.Body).Decode(&statusResp); err != nil {
		t.Fatalf("decode status response: %v", err)
	}
	if statusResp.Status != "ok" || statusResp.LiveActivity.RequestID != "req-1" {
		t.Fatalf("unexpected status response: %#v", statusResp)
	}
}

func TestServerLiveActivityCurrent(t *testing.T) {
	server := &Server{logger: newTestLogger(), liveActivity: NewLiveActivityManager(LiveActivityConfig{}, "en-US", newTestLogger())}
	server.liveActivity.StartTask("req-1", "Do a task")

	req := liveActivityLoopbackRequest("/api/live-activity/current")
	rec := httptest.NewRecorder()
	server.handleLiveActivityCurrent(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status code = %d body=%s", rec.Code, rec.Body.String())
	}
	var resp struct {
		Status       string            `json:"status"`
		LiveActivity LiveActivityState `json:"live_activity"`
	}
	if err := json.NewDecoder(rec.Body).Decode(&resp); err != nil {
		t.Fatalf("decode current response: %v", err)
	}
	if resp.Status != "ok" || resp.LiveActivity.RequestID != "req-1" || resp.LiveActivity.Display.Stage != LiveActivityStageThinking {
		t.Fatalf("unexpected current response: %#v", resp)
	}
}

func TestServerBridgeStatusWithoutBridge(t *testing.T) {
	server := &Server{logger: newTestLogger(),
		runtime: &Runtime{
			config: Config{
				Device: DeviceConfig{DeviceType: "Android"},
			},
		},
	}
	req := httptest.NewRequest(http.MethodGet, "/api/phone-bridge/status", nil)
	rec := httptest.NewRecorder()

	server.handleBridgeStatus(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status code = %d, want 200", rec.Code)
	}
	var payload map[string]any
	if err := json.NewDecoder(rec.Body).Decode(&payload); err != nil {
		t.Fatal(err)
	}
	if _, ok := payload["board_id"]; ok {
		t.Fatalf("board_id must not be exposed: %#v", payload)
	}
	if payload["device_type"] != "Android" {
		t.Fatalf("device_type = %q, want Android", payload["device_type"])
	}
	if payload["pointer_mode"] != "touchscreen" {
		t.Fatalf("pointer_mode = %q, want touchscreen", payload["pointer_mode"])
	}
	if _, ok := payload["target_platform"]; ok {
		t.Fatalf("target_platform must not be exposed: %#v", payload)
	}
	if connected, _ := payload["connected"].(bool); connected {
		t.Fatalf("connected = true, want false")
	}
}

func TestServerLiveActivityCurrentFiltersPhoneID(t *testing.T) {
	server := &Server{logger: newTestLogger(), liveActivity: NewLiveActivityManager(LiveActivityConfig{}, "en-US", newTestLogger())}
	server.liveActivity.StartTask("req-phone-a", "Do a task", "phone-a")
	server.liveActivity.StartTask("req-phone-b", "Do another task", "phone-b")

	req := liveActivityLoopbackRequest("/api/live-activity/current?phone_id=phone-a")
	rec := httptest.NewRecorder()
	server.handleLiveActivityCurrent(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status code = %d body=%s", rec.Code, rec.Body.String())
	}
	var resp struct {
		Status       string            `json:"status"`
		LiveActivity LiveActivityState `json:"live_activity"`
	}
	if err := json.NewDecoder(rec.Body).Decode(&resp); err != nil {
		t.Fatalf("decode current response: %v", err)
	}
	if resp.Status != "ok" || resp.LiveActivity.RequestID != "req-phone-a" || resp.LiveActivity.PhoneID != "phone-a" {
		t.Fatalf("unexpected filtered current response: %#v", resp)
	}

	missingReq := liveActivityLoopbackRequest("/api/live-activity/current?phone_id=phone-missing")
	missingRec := httptest.NewRecorder()
	server.handleLiveActivityCurrent(missingRec, missingReq)
	if missingRec.Code != http.StatusOK {
		t.Fatalf("missing status code = %d body=%s", missingRec.Code, missingRec.Body.String())
	}
	var missingResp struct {
		Status string `json:"status"`
	}
	if err := json.NewDecoder(missingRec.Body).Decode(&missingResp); err != nil {
		t.Fatalf("decode missing current response: %v", err)
	}
	if missingResp.Status != "ok" {
		t.Fatalf("unexpected missing current response: %#v", missingResp)
	}
}

func TestServerLiveActivityPhoneIDPreference(t *testing.T) {
	bridge := newPhoneBridgeForTest()
	defer bridge.queue.Stop()
	bridge.phoneID = "bridge-phone"
	server := &Server{logger: newTestLogger(), bridge: bridge}
	if got := server.liveActivityPhoneID(ChatRequest{PhoneID: "request-phone"}); got != "request-phone" {
		t.Fatalf("liveActivityPhoneID request = %q, want request-phone", got)
	}
	if got := server.liveActivityPhoneID(ChatRequest{}); got != "bridge-phone" {
		t.Fatalf("liveActivityPhoneID bridge = %q, want bridge-phone", got)
	}
}

func TestServerLiveActivityCurrentEmpty(t *testing.T) {
	server := &Server{logger: newTestLogger(), liveActivity: NewLiveActivityManager(LiveActivityConfig{}, "en-US", newTestLogger())}
	voice := server.ClaimRealtimeVoiceSession(Config{}, RealtimeAudioRouteDevice)
	defer server.EndRealtimeVoiceSession(voice, "")
	for _, active := range []bool{true, false} {
		if !active {
			server.stopRealtimeVoice()
		}
		req := liveActivityLoopbackRequest("/api/live-activity/current?phone_id=phone-id")
		rec := httptest.NewRecorder()
		server.handleLiveActivityCurrent(rec, req)
		body := rec.Body.Bytes()
		var resp struct {
			Status string            `json:"status"`
			State  LiveActivityState `json:"live_activity"`
		}
		// The words the phone keeps for its own states come along, in the
		// Agent language.
		var local struct {
			State struct {
				LocalDisplay LiveActivityLocalDisplay `json:"local_display"`
			} `json:"live_activity"`
		}
		if err := json.Unmarshal(body, &resp); err != nil || json.Unmarshal(body, &local) != nil {
			t.Fatalf("decode %s: %v", body, err)
		}
		if rec.Code != http.StatusOK || resp.Status != "ok" || resp.State.Status != LiveActivityStatusReady || resp.State.CanStop || resp.State.VoiceActive != active || resp.State.PhoneID != "phone-id" {
			t.Fatalf("voice=%t standby snapshot = %+v", active, resp)
		}
		words := local.State.LocalDisplay
		if words != liveActivityLocalDisplayIn("en-US") || words.Standby != resp.State.Display || words.Disconnected.Stage != LiveActivityStageDisconnected {
			t.Fatalf("local_display = %+v, standby = %+v", words, resp.State.Display)
		}
	}
}

func TestServerLiveActivityStatusRequiresRequestID(t *testing.T) {
	server := &Server{logger: newTestLogger(), liveActivity: NewLiveActivityManager(LiveActivityConfig{}, "en-US", newTestLogger())}
	req := liveActivityLoopbackRequest("/api/live-activity/status")
	rec := httptest.NewRecorder()

	server.handleLiveActivityStatus(rec, req)

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status code = %d body=%s, want 400", rec.Code, rec.Body.String())
	}
}

func TestServerLiveActivityEndpointsRequireUSB(t *testing.T) {
	server := &Server{logger: newTestLogger(), liveActivity: NewLiveActivityManager(LiveActivityConfig{}, "en-US", newTestLogger())}
	server.liveActivity.StartTask("req-1", "Do a task")

	usbRequest := httptest.NewRequest(http.MethodGet, "/api/live-activity/current", nil)
	usbRequest.RemoteAddr = "192.168.42.2:12345"
	usbRequest = usbRequest.WithContext(context.WithValue(
		usbRequest.Context(),
		http.LocalAddrContextKey,
		&net.TCPAddr{IP: net.ParseIP("192.168.42.1"), Port: 8080},
	))
	usbRecorder := httptest.NewRecorder()
	server.handleLiveActivityCurrent(usbRecorder, usbRequest)
	if usbRecorder.Code != http.StatusOK {
		t.Fatalf("USB current status = %d body=%s, want 200", usbRecorder.Code, usbRecorder.Body.String())
	}

	for _, target := range []string{
		"/api/live-activity/current",
		"/api/live-activity/status?request_id=req-1",
	} {
		request := httptest.NewRequest(http.MethodGet, target, nil)
		request.RemoteAddr = "192.168.50.2:12345"
		recorder := httptest.NewRecorder()
		server.Handler().ServeHTTP(recorder, request)
		if recorder.Code != http.StatusForbidden {
			t.Fatalf("non-USB %s status = %d body=%s, want 403", target, recorder.Code, recorder.Body.String())
		}
	}
}

func liveActivityLoopbackRequest(target string) *http.Request {
	request := httptest.NewRequest(http.MethodGet, target, nil)
	request.RemoteAddr = "127.0.0.1:12345"
	return request
}

func TestChatResultIncludesLiveActivityState(t *testing.T) {
	server := &Server{logger: newTestLogger(),
		liveActivity: NewLiveActivityManager(LiveActivityConfig{}, "en-US", newTestLogger()),
		pendingResults: map[string]*chatPendingResult{
			"req-1": {
				messages: []Message{},
				history:  []Message{},
			},
		},
	}
	server.liveActivity.StartTask("req-1", "Do a task")

	req := httptest.NewRequest(http.MethodGet, "/api/chat/result?request_id=req-1", nil)
	rec := httptest.NewRecorder()
	server.handleChatResult(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status code = %d body=%s", rec.Code, rec.Body.String())
	}

	var resp ChatResultResponse
	if err := json.NewDecoder(rec.Body).Decode(&resp); err != nil {
		t.Fatalf("decode chat result: %v", err)
	}
	if resp.Status != "running" || resp.LiveActivity == nil || resp.LiveActivity.RequestID != "req-1" {
		t.Fatalf("unexpected chat result: %#v", resp)
	}
}

func TestChatResultIncludesTerminalLiveActivityState(t *testing.T) {
	server := &Server{logger: newTestLogger(),
		liveActivity: NewLiveActivityManager(LiveActivityConfig{}, "en-US", newTestLogger()),
		pendingResults: map[string]*chatPendingResult{
			"req-1": {
				messages: []Message{{
					Type:      "assistant",
					RequestID: "req-1",
					Content:   "Done",
					Timestamp: time.Now(),
				}},
				history: []Message{{
					Type:      "assistant",
					RequestID: "req-1",
					Content:   "Done",
					Timestamp: time.Now(),
				}},
				done: true,
			},
		},
	}
	server.liveActivity.StartTask("req-1", "Do a task")
	server.liveActivity.CompleteTask("req-1", "Done")

	req := httptest.NewRequest(http.MethodGet, "/api/chat/result?request_id=req-1", nil)
	rec := httptest.NewRecorder()
	server.handleChatResult(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status code = %d body=%s", rec.Code, rec.Body.String())
	}

	var resp ChatResultResponse
	if err := json.NewDecoder(rec.Body).Decode(&resp); err != nil {
		t.Fatalf("decode chat result: %v", err)
	}
	if resp.Status != "complete" || resp.LiveActivity == nil || resp.LiveActivity.Status != LiveActivityStatusCompleted {
		t.Fatalf("unexpected terminal chat result: %#v", resp)
	}
}

func TestChatResultErrorIncludesQueuedMessages(t *testing.T) {
	server := &Server{logger: newTestLogger(),
		liveActivity: NewLiveActivityManager(LiveActivityConfig{}, "en-US", newTestLogger()),
		pendingResults: map[string]*chatPendingResult{
			"req-1": {
				messages: []Message{{
					Type:      "episode_status",
					RequestID: "req-1",
					Content:   `{"status":"failed"}`,
					Timestamp: time.Now(),
				}},
				err: "boom",
			},
		},
	}
	server.liveActivity.StartTask("req-1", "Do a task")
	server.liveActivity.FailTask("req-1")

	req := httptest.NewRequest(http.MethodGet, "/api/chat/result?request_id=req-1", nil)
	rec := httptest.NewRecorder()
	server.handleChatResult(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status code = %d body=%s", rec.Code, rec.Body.String())
	}

	var resp ChatResultResponse
	if err := json.NewDecoder(rec.Body).Decode(&resp); err != nil {
		t.Fatalf("decode chat result: %v", err)
	}
	if resp.Status != "error" || resp.Error != "boom" || len(resp.Messages) != 1 {
		t.Fatalf("unexpected error chat result: %#v", resp)
	}
}

// A user turn replaces retained completed, failed, and canceled outcomes, as a
// new task would; running work and an unresolved handoff stay, and a silent
// turn changes nothing.
func TestUserTurnReleasesRetainedOutcomes(t *testing.T) {
	manager := NewLiveActivityManager(LiveActivityConfig{}, "en-US", newTestLogger())
	server := &Server{logger: newTestLogger(), liveActivity: manager}
	for _, id := range []string{"done", "stopped", "running", "handoff"} {
		manager.StartTask(id, id)
	}
	manager.CompleteTask("done", "ok")
	manager.CancelTask("stopped")
	manager.pauseForHumanHandoff("handoff", "Please sign in")

	server.observeSemanticEvent(conversationEvent(stream.EventTranscriptFinal, " "))
	if manager.Snapshot("stopped") == nil {
		t.Fatal("an empty transcript released a retained outcome")
	}
	server.observeSemanticEvent(conversationEvent(stream.EventTranscriptFinal, "what's the weather"))
	for id, kept := range map[string]bool{"done": false, "stopped": false, "running": true, "handoff": true} {
		if (manager.Snapshot(id) != nil) != kept {
			t.Errorf("%s kept = %t, want %t", id, !kept, kept)
		}
	}

	// A Classic voice turn arrives as a user message rather than a transcript;
	// assistant messages are not a user turn.
	manager.StartTask("failed", "failed")
	manager.FailTask("failed")
	server.BroadcastMessage(Message{Type: "assistant", Content: "Sure"})
	if manager.Snapshot("failed") == nil {
		t.Fatal("an assistant message released a retained outcome")
	}
	server.BroadcastMessage(Message{Type: "user", Content: "and tomorrow?", Source: "voice"})
	if manager.Snapshot("failed") != nil {
		t.Fatal("a Classic voice turn kept a retained outcome")
	}
}

// A run that returns after its task settled cannot rewrite the outcome, and a
// reply whose speech block is empty still reaches the phone without markup.
func TestLiveActivitySettledOutcomeIsFinal(t *testing.T) {
	manager := NewLiveActivityManager(LiveActivityConfig{}, "en-US", newTestLogger())
	manager.StartTask("stopped", "Check mail")
	manager.CancelTask("stopped")
	manager.CompleteTask("stopped", "<tts>Done</tts>")
	manager.FailTask("stopped")
	if state := manager.Snapshot("stopped"); state == nil || state.Display.Stage != LiveActivityStageCanceled {
		t.Fatalf("late outcome replaced canceled: %#v", state)
	}

	manager.StartTask("empty", "Check mail")
	state := manager.CompleteTask("empty", "Three new emails <tts> </tts>")
	if state == nil || state.Display.Detail != "Three new emails" {
		t.Fatalf("completed detail = %#v", state)
	}
}
