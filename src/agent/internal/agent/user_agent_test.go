package agent

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"aico-agent/internal/agent/contextmanager"
	"aico-agent/internal/agent/messages"
	"aico-agent/internal/agenttask"
	"aico-agent/internal/eventqueue"
	"aico-agent/internal/logging"
	"aico-agent/internal/routines"
	"aico-agent/internal/useragent"
	"github.com/tmc/langchaingo/llms"
	langtools "github.com/tmc/langchaingo/tools"
)

func TestUserAgentSessionCapture(t *testing.T) {
	path := filepath.Join(t.TempDir(), "f.sock")
	listener, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	r := &Runtime{config: Config{HID: HIDConfig{FrameSocket: path}}}
	endSession := r.BeginUserCapture()
	defer endSession()
	accept := func() net.Conn {
		t.Helper()
		listener.SetDeadline(time.Now().Add(4 * time.Second))
		conn, err := listener.Accept()
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { conn.Close() })
		conn.SetDeadline(time.Now().Add(2 * time.Second))
		header, _, err := readUDSMessage(conn)
		var request struct{ Method string }
		if err != nil || json.Unmarshal(header, &request) != nil || request.Method != "capture_session" {
			t.Fatalf("capture request = %s, err = %v", header, err)
		}
		return conn
	}
	first := accept()
	if err := writeUDSMessage(first, []byte(`{"status":"OK"}`), nil); err != nil {
		t.Fatal(err)
	}
	endTurn := r.BeginUserCapture()
	endTurn()
	// A nested Classic turn must not end the conversation's capture.
	first.SetReadDeadline(time.Now().Add(50 * time.Millisecond))
	var b [1]byte
	if _, err := first.Read(b[:]); !os.IsTimeout(err) {
		t.Fatalf("capture ended between turns: %v", err)
	}
	first.Close() // Frame Service restarts during the same conversation.
	second := accept()
	// End the session while admission is pending. With no unread reply
	// the client must close cleanly, without waiting for the handshake.
	endSession()
	if n, err := second.Read(b[:]); n != 0 || err != io.EOF {
		t.Fatalf("pending capture not released: n=%d err=%v", n, err)
	}

	// A new session must reacquire capture independently. A successful
	// write does not mean the client has read the ACK: on Linux closing
	// with that reply unread resets the socket. Both close the lease.
	endNext := r.BeginUserCapture()
	defer endNext()
	next := accept()
	if err := writeUDSMessage(next, []byte(`{"status":"OK"}`), nil); err != nil {
		t.Fatal(err)
	}
	endNext()
	if n, err := next.Read(b[:]); n != 0 || (err != io.EOF && !errors.Is(err, syscall.ECONNRESET)) {
		t.Fatalf("admitted capture not released: n=%d err=%v", n, err)
	}
}

func TestUserAgentMossRealtimeApplyAndRestart(t *testing.T) {
	cfg := DefaultConfig()
	cfg.ConfigDir = t.TempDir()
	cfg.InputMode = "stt"
	cfg.Model.Provider = "fake"
	r, err := NewUserAgent(cfg)
	if err != nil {
		t.Fatal(err)
	}
	next := r.ConfigSnapshot()
	next.InputMode = "realtime"
	next.VoiceModel.Provider = "moss"
	if err := r.ApplyConfigSnapshot(next); err != nil {
		r.Close()
		t.Fatal(err)
	}
	mode, _ := r.userController.Snapshot()
	applied := r.ConfigSnapshot()
	r.Close()
	if mode != useragent.Realtime || applied.RealtimeProviderType() != "moss" {
		t.Fatalf("applied mode %q, provider %q", mode, applied.RealtimeProviderType())
	}

	restarted, err := NewUserAgent(applied)
	if err != nil {
		t.Fatal(err)
	}
	defer restarted.Close()
	if mode, _ := restarted.userController.Snapshot(); mode != useragent.Realtime {
		t.Fatalf("restarted in mode %q, want realtime", mode)
	}
}

func TestUserAgentClassicTurnState(t *testing.T) {
	for name, busy := range map[string]bool{"available": false, "worker active": true} {
		t.Run(name, func(t *testing.T) {
			cfg := withTestConfigDir(t, Config{InputMode: "stt", Model: ModelConfig{Provider: "fake"}})
			model := &scriptedModel{responses: []*llms.ContentResponse{contentResponse("done")}}
			shot := &stubTool{name: "screenshot", output: jsonString(screenshotResult{
				Width: 8, Height: 12, Data: base64.StdEncoding.EncodeToString([]byte("current screen")),
			})}
			tools := &ToolSet{tools: map[string]langtools.Tool{"screenshot": shot}}
			r := NewRuntimeWithDeps(cfg, &testModelResolver{model: model}, NewMemoryManager(""), tools, NewSkillIndex())
			defer r.Close()
			if err := r.initializeUserAgent(); err != nil {
				t.Fatal(err)
			}
			r.stateManager.SetState("test_state", "fresh turn state")
			if busy {
				release, err := r.devicePermission.acquire(context.Background(), "gui-worker")
				if err != nil {
					t.Fatal(err)
				}
				defer release()
			}
			if _, err := r.Run(context.Background(), RunRequest{Input: "What is on screen?"}); err != nil {
				t.Fatal(err)
			}
			if len(model.messages) == 0 || !runtimeModelCallContains(model.messages[0], "fresh turn state") {
				t.Fatal("missing Classic state on the first model call")
			}
			hasScreen := modelSawScreen(model.messages[0], "current screen")
			if wantScreen := !busy; hasScreen != wantScreen || (busy && len(shot.inputs) != 0) {
				t.Fatalf("worker busy=%t, screenshot calls=%d, model saw screen=%t", busy, len(shot.inputs), hasScreen)
			}
		})
	}
}

func TestUserAgentClassicSteerReusesDeviceLease(t *testing.T) {
	cfg := withTestConfigDir(t, Config{InputMode: "stt", Model: ModelConfig{Provider: "fake"}})
	model := &scriptedModel{responses: []*llms.ContentResponse{contentResponse("done"), contentResponse("checked")}}
	shot := &stubTool{name: "screenshot", output: jsonString(screenshotResult{
		Width: 8, Height: 12, Data: base64.StdEncoding.EncodeToString([]byte("home screen")),
	})}
	tools := &ToolSet{tools: map[string]langtools.Tool{"screenshot": shot}}
	r := NewRuntimeWithDeps(cfg, &testModelResolver{model: model}, NewMemoryManager(""), tools, NewSkillIndex())
	defer r.Close()
	if err := r.initializeUserAgent(); err != nil {
		t.Fatal(err)
	}

	steered := false
	_, err := r.Run(context.Background(), RunRequest{
		Input: "Open Settings.",
		FinalSteerProvider: func(ctx context.Context) (RunSteerMessage, bool) {
			if steered {
				if release, _, _ := r.devicePermission.tryAcquire("worker"); release != nil {
					release()
					t.Fatal("steer released the Classic lease before the turn ended")
				}
				return RunSteerMessage{}, false
			}
			// Simulate the lease taken by the first device-cli command.
			if err := ctx.Value(classicDeviceLeaseKey{}).(*classicDeviceLease).enter(); err != nil {
				t.Fatal(err)
			}
			steered = true
			shot.output = jsonString(screenshotResult{
				Width: 8, Height: 12, Data: base64.StdEncoding.EncodeToString([]byte("settings screen")),
			})
			return RunSteerMessage{Content: "What is on screen now?"}, true
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(model.messages) != 2 || !runtimeModelCallContains(model.messages[1], "What is on screen now?") {
		t.Fatal("missing steer on the second model call")
	}
	if !modelSawScreen(model.messages[1], "settings screen") {
		t.Fatal("steer did not receive the fresh screenshot")
	}
}

func modelSawScreen(input []llms.MessageContent, want string) bool {
	for _, msg := range input {
		for _, part := range msg.Parts {
			if image, ok := part.(llms.BinaryContent); ok && string(image.Data) == want {
				return true
			}
		}
	}
	return false
}

func TestUserAgentClassicCombinesRuntimeAndTaskTools(t *testing.T) {
	cfg := withTestConfigDir(t, Config{InputMode: "stt", Instruction: defaultInstruction, Model: ModelConfig{Provider: "fake"}})
	model := &scriptedModel{responses: []*llms.ContentResponse{
		toolCallResponse("background", "create_agent_task", `{}`),
		toolCallResponse("standby", toolWaitForWakeup, `{"reason":"user asked"}`),
	}}
	tools := NewBuiltinToolSet(HIDConfig{}, AudioConfig{}, SearchConfig{}, ProxyConfig{}, WithWaitForWakeupController(NewWaitForWakeupController()))
	r := NewRuntimeWithDeps(cfg, &testModelResolver{model: model}, NewMemoryManager(""), tools, NewSkillIndex())
	defer r.Close()
	if err := r.initializeUserAgent(); err != nil {
		t.Fatal(err)
	}

	// The runtime must present both catalogs to the same model turn.
	r.SetWorkerTasks(&agenttask.Manager{}, &staticTool{name: "create_agent_task", output: "accepted"})

	result, err := r.Run(context.Background(), RunRequest{Input: "Go to standby"})
	if err != nil {
		t.Fatal(err)
	}
	if !result.WaitForWakeupRequested || result.WaitForWakeupReason != "user asked" {
		t.Fatalf("Classic standby tool did not end the turn: requested=%t, reason=%q", result.WaitForWakeupRequested, result.WaitForWakeupReason)
	}
	if len(model.tools) < 2 {
		t.Fatal("model did not continue after the task tool call")
	}
	var direct, background bool
	for _, tool := range model.tools[0] {
		if tool.Function != nil {
			direct = direct || tool.Function.Name == toolWaitForWakeup
			background = background || tool.Function.Name == "create_agent_task"
		}
	}
	if !direct || !background {
		t.Fatalf("first model turn missing tools: direct=%t task=%t", direct, background)
	}
}

func TestUserAgentForegroundAndWorkerContextsAreIndependent(t *testing.T) {
	cfg := withTestConfigDir(t, Config{Model: ModelConfig{Provider: "fake"}})
	resolver := &testModelResolver{model: &scriptedModel{responses: []*llms.ContentResponse{contentResponse("user answer"), contentResponse("worker answer")}}}
	r := NewRuntimeWithDeps(cfg, resolver, NewMemoryManager(""), NewBuiltinToolSet(HIDConfig{}, AudioConfig{}, SearchConfig{}, ProxyConfig{}), NewSkillIndex())
	defer r.Close()
	if err := r.initializeUserAgent(); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Run(context.Background(), RunRequest{Input: "user topic"}); err != nil {
		t.Fatal(err)
	}
	if _, err := r.RunWorker(context.Background(), "task-a", RunRequest{Input: "worker task", WaitForIdle: true}); err != nil {
		t.Fatal(err)
	}
	worker := r.workerSessions["task-a"]
	if worker == nil || worker.memories != r.memories || worker.phoneBridge != r.phoneBridge {
		t.Fatal("Worker duplicated shared services")
	}
	if worker.runGate == r.runGate || worker.executionSessionFolder() == r.executionSessionFolder() {
		t.Fatal("Worker shares foreground execution ownership")
	}
	for _, message := range r.UserContextDump().Messages {
		if strings.Contains(message.Content, "worker task") {
			t.Fatal("Worker input leaked into user history")
		}
	}
	for _, message := range worker.ContextDump().Messages {
		if strings.Contains(message.Content, "user topic") {
			t.Fatal("Worker inherited user conversation")
		}
	}
	orphan := filepath.Join(cfg.ConfigDir, "sessions", ".user-import-leftover")
	if err := os.MkdirAll(orphan, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(orphan, "old.jsonl"), []byte("private history"), 0600); err != nil {
		t.Fatal(err)
	}
	previous, _ := r.UserAgentStreamIdentity()
	if err := r.ClearMemory(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(orphan); !os.IsNotExist(err) {
		t.Fatalf("history clear retained import candidate: %v", err)
	}
	next, _ := r.UserAgentStreamIdentity()
	if previous == next {
		t.Fatal("history clear reused old conversation identity")
	}
	for _, message := range r.UserContextDump().Messages {
		if message.Content == "user topic" {
			t.Fatal("cleared user turn survived")
		}
	}
	if r.contextManager.GetSessionID() != r.UserContextDump().SessionID {
		t.Fatal("history clear left a stale Classic writer")
	}
}

func TestUserAgentPortableContextKeepsToolsAndDropsProviderContinuation(t *testing.T) {
	folder := t.TempDir()
	m, err := contextmanager.NewContextManager(folder, "prompt")
	if err != nil {
		t.Fatal(err)
	}
	if err := m.AppendMessages([]messages.Message{{Role: messages.MessageRoleToolCall, ToolCalls: []messages.ToolCall{{ID: "call", Name: "create_agent_task", Arguments: `{"task":"look up"}`}}, ResponsesResponseID: "private", AnthropicThinkingBlocks: []json.RawMessage{json.RawMessage(`{"signature":"private"}`)}}, {Role: messages.MessageRoleToolResult, ToolResults: []messages.ToolResult{{ToolCallID: "call", Name: "create_agent_task", Content: `{"id":"task-a"}`}}}}); err != nil {
		t.Fatal(err)
	}
	if err := portableUserContext(folder); err != nil {
		t.Fatal(err)
	}
	next, err := contextmanager.LoadContextManagerFromCurrentSession(folder)
	if err != nil {
		t.Fatal(err)
	}
	list := next.CloneMessageList()
	if len(list[1].ToolCalls) != 1 || len(list[2].ToolResults) != 1 || list[1].ResponsesResponseID != "" || len(list[1].AnthropicThinkingBlocks) != 0 {
		t.Fatal("portable projection lost tool pairs or retained private continuation")
	}
}

func TestUserAgentRealtimeBackpressureDoesNotRetainAdmissionAfterInterrupt(t *testing.T) {
	r := &Runtime{config: Config{InputMode: "realtime"}, userController: useragent.New[RunRequest, RunResult](useragent.Realtime)}
	provider := make(chan RealtimeChatEvent, 128)
	for range 128 {
		provider <- RealtimeChatEvent{Type: RealtimeChatEventDelta, Delta: "chunk"}
	}
	handler := r.bindRealtimeUserEngine(func(context.Context, RealtimeChatRequest) (<-chan RealtimeChatEvent, error) { return provider, nil })
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if _, err := handler(ctx, RealtimeChatRequest{Message: "hello"}); err != nil {
		t.Fatal(err)
	}
	deadline := time.After(time.Second)
	for len(provider) > 63 {
		select {
		case <-deadline:
			t.Fatal("forwarding did not reach backpressure")
		case <-time.After(time.Millisecond):
		}
	}
	r.userController.Interrupt()
	modeCtx, modeCancel := context.WithTimeout(context.Background(), time.Second)
	defer modeCancel()
	if err := r.userController.SetMode(modeCtx, useragent.Classic); err != nil {
		t.Fatalf("blocked HTTP writer retained admission: %v", err)
	}
}

func TestUserAgentRealtimeDoneReleasesAdmissionBeforeNextRequest(t *testing.T) {
	r := &Runtime{config: Config{InputMode: "realtime"}, userController: useragent.New[RunRequest, RunResult](useragent.Realtime)}
	handler := r.bindRealtimeUserEngine(func(context.Context, RealtimeChatRequest) (<-chan RealtimeChatEvent, error) {
		events := make(chan RealtimeChatEvent, 1)
		events <- RealtimeChatEvent{Type: RealtimeChatEventDone, Response: "done"}
		close(events)
		return events, nil
	})
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	for range 100 {
		events, err := handler(ctx, RealtimeChatRequest{Message: "next"})
		if err != nil {
			t.Fatal(err)
		}
		select {
		case event := <-events:
			if event.Type != RealtimeChatEventDone {
				t.Fatalf("next request saw retained admission: %+v", event)
			}
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	}
}

type userAgentAdmissionContext struct {
	context.Context
	entered chan struct{}
	once    sync.Once
}

func (c *userAgentAdmissionContext) Done() <-chan struct{} {
	c.once.Do(func() { close(c.entered) })
	return c.Context.Done()
}

func TestUserAgentQueuedClassicRequestUsesPostClearStreamIdentity(t *testing.T) {
	cfg := withTestConfigDir(t, Config{Model: ModelConfig{Provider: "fake"}})
	r := NewRuntimeWithDeps(cfg, &testModelResolver{model: &scriptedModel{responses: []*llms.ContentResponse{contentResponse("answer")}}}, NewMemoryManager(""), NewBuiltinToolSet(HIDConfig{}, AudioConfig{}, SearchConfig{}, ProxyConfig{}), NewSkillIndex())
	defer r.Close()
	if err := r.initializeUserAgent(); err != nil {
		t.Fatal(err)
	}
	finish, err := r.userController.PrepareMode(context.Background(), useragent.Classic)
	if err != nil {
		t.Fatal(err)
	}
	defer finish(false)
	ctx := &userAgentAdmissionContext{Context: context.Background(), entered: make(chan struct{})}
	sink := &recordingStreamSink{}
	done := make(chan error, 1)
	go func() {
		_, err := r.Run(ctx, RunRequest{Input: "queued request", WaitForIdle: true, StreamSink: sink})
		done <- err
	}()
	select {
	case <-ctx.entered:
	case <-time.After(time.Second):
		t.Fatal("request did not wait for admission")
	}
	if err := r.ClearMemory(context.Background()); err != nil {
		t.Fatal(err)
	}
	conversation, epoch := r.UserAgentStreamIdentity()
	finish(false)
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("queued request did not complete")
	}
	if len(sink.events) == 0 {
		t.Fatal("request emitted no events")
	}
	for _, event := range sink.events {
		if event.ConversationID != conversation || event.SessionEpoch != epoch {
			t.Fatalf("stream retained pre-clear identity: %+v", event.EventIdentity)
		}
	}
}

func TestUserAgentImportsClassicHistoryOnceWithoutReplacingUserHistory(t *testing.T) {
	cfg := Config{ConfigDir: t.TempDir(), InputMode: "stt"}
	backend := filepath.Join(cfg.ConfigDir, "sessions", "backend")
	source, err := contextmanager.NewContextManager(backend, "Classic prompt")
	if err != nil {
		t.Fatal(err)
	}
	attachment, err := source.StoreAttachment("image/png", []byte("evidence"))
	if err != nil {
		t.Fatal(err)
	}
	if err := source.AppendMessage(messages.Message{Role: messages.MessageRoleUser, Content: "Classic topic", Attachments: []messages.Attachment{attachment}}); err != nil {
		t.Fatal(err)
	}
	if err := initializeUserConversation(cfg); err != nil {
		t.Fatal(err)
	}
	user := filepath.Join(cfg.ConfigDir, "sessions", "user")
	adopted, err := contextmanager.LoadContextManagerFromCurrentSession(user)
	if err != nil {
		t.Fatal(err)
	}
	list := adopted.CloneMessageList()
	last := list[len(list)-1]
	if last.Content != "Classic topic" || len(last.Attachments) != 1 {
		t.Fatalf("imported history=%+v", list)
	}
	path := last.Attachments[0].FilePath
	if !strings.HasPrefix(path, user+string(os.PathSeparator)) {
		t.Fatalf("attachment still refers to the old folder: %s", path)
	}
	if data, err := os.ReadFile(path); err != nil || string(data) != "evidence" {
		t.Fatalf("imported attachment=%q err=%v", data, err)
	}
	if err := adopted.AppendMessage(messages.Message{Role: messages.MessageRoleUser, Content: "current User Agent topic"}); err != nil {
		t.Fatal(err)
	}
	if err := source.AppendMessage(messages.Message{Role: messages.MessageRoleUser, Content: "old backend change"}); err != nil {
		t.Fatal(err)
	}
	if err := initializeUserConversation(cfg); err != nil {
		t.Fatal(err)
	}
	adopted, err = contextmanager.LoadContextManagerFromCurrentSession(user)
	if err != nil {
		t.Fatal(err)
	}
	list = adopted.CloneMessageList()
	if list[len(list)-1].Content != "current User Agent topic" {
		t.Fatal("startup replaced the canonical conversation")
	}
}

func TestUserAgentFirstClassicTurnRetainsImportedHistory(t *testing.T) {
	cfg := withTestConfigDir(t, Config{Model: ModelConfig{Provider: "fake"}})
	backend := filepath.Join(cfg.ConfigDir, "sessions", "backend")
	source, err := contextmanager.NewContextManager(backend, "old prompt")
	if err != nil {
		t.Fatal(err)
	}
	if err := source.AppendMessage(messages.Message{Role: messages.MessageRoleUser, Content: "keep the displayed topic"}); err != nil {
		t.Fatal(err)
	}
	if err := recordConversationIdentity(backend, modelConversationIdentity(cfg.Model)); err != nil {
		t.Fatal(err)
	}
	r := NewRuntimeWithDeps(cfg, &testModelResolver{model: &scriptedModel{responses: []*llms.ContentResponse{contentResponse("continued")}}}, NewMemoryManager(""), NewBuiltinToolSet(HIDConfig{}, AudioConfig{}, SearchConfig{}, ProxyConfig{}), NewSkillIndex())
	defer r.Close()
	if err := r.initializeUserAgent(); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Run(context.Background(), RunRequest{Input: "next topic"}); err != nil {
		t.Fatal(err)
	}
	for _, message := range r.UserContextDump().Messages {
		if message.Content == "keep the displayed topic" {
			return
		}
	}
	t.Fatal("the first Classic turn rotated away the imported history")
}

func TestUserAgentWorkerToolsUseExecutingConversation(t *testing.T) {
	ctx := context.Background()
	cfg := withTestConfigDir(t, Config{InputMode: "realtime", Model: ModelConfig{Provider: "fake"}, MaxIterations: 5})
	model := &scriptedModel{responses: []*llms.ContentResponse{
		toolCallResponse("schedule1", "schedule", `{"action":"create","kind":"background","task":"worker followup","delay_s":60}`),
		toolCallResponse("wait1", "wait_for_wakeup", `{"reason":"worker done"}`),
		toolCallResponse("schedule2", "schedule", `{"action":"create","kind":"gui","task":"worker resumed","delay_s":120}`),
		toolCallResponse("wait2", "wait_for_wakeup", `{"reason":"worker done again"}`),
	}}
	r := NewRuntimeWithDeps(cfg, &testModelResolver{model: model}, NewMemoryManager(""), NewBuiltinToolSet(HIDConfig{}, AudioConfig{}, SearchConfig{}, ProxyConfig{}), NewSkillIndex())
	defer r.Close()
	if err := r.initializeUserAgent(); err != nil {
		t.Fatal(err)
	}
	r.tools.tools[toolWaitForWakeup] = NewWaitForWakeupTool(r.waitForWakeup)
	foreground, err := contextmanager.NewContextManager(r.executionSessionFolder(), "user")
	if err != nil {
		t.Fatal(err)
	}
	manager, err := routines.Open(filepath.Join(cfg.ConfigDir, "routines", "state.json"), &scheduleTestMCU{}, func(context.Context, routines.Routine) (string, error) { return "", nil })
	if err != nil {
		t.Fatal(err)
	}
	defer manager.Close()
	r.tools.tools["schedule"] = &ScheduleTool{runtime: r, manager: manager, now: time.Now}
	for range 2 {
		result, err := r.RunWorker(ctx, "tools", RunRequest{Input: "schedule and finish", WaitForIdle: true})
		if err != nil {
			t.Fatal(err)
		}
		if !result.WaitForWakeupRequested {
			t.Fatal("Worker did not consume its wakeup request")
		}
		if requested, _ := r.waitForWakeup.Consume(); requested {
			t.Fatal("Worker ended the foreground interaction")
		}
	}
	worker := r.workerSessions["tools"]
	items, _ := manager.List()
	for _, item := range items {
		if item.SessionID != r.WorkerSessionID("tools") || item.SessionID == foreground.GetSessionID() {
			t.Fatalf("wrong schedule owner: %+v", item)
		}
	}
	if len(items) != 2 {
		t.Fatalf("Worker schedules not created: %+v", items)
	}
	if _, err := r.tools.tools["schedule"].Call(ctx, `{"action":"create","kind":"background","task":"user followup","delay_s":180}`); err != nil {
		t.Fatal(err)
	}
	items, _ = manager.List()
	found := false
	for _, item := range items {
		if item.Task == "user followup" {
			found = item.SessionID == foreground.GetSessionID()
		}
	}
	if !found {
		t.Fatal("foreground schedule lost its user context")
	}
	for _, fixture := range []struct{ folder, session, summary string }{
		{worker.executionFolder, r.WorkerSessionID("tools"), "Worker archive evidence"},
		{filepath.Join(cfg.ConfigDir, "sessions", "backend"), "old-backend", "Backend archive evidence"},
		{r.executionSessionFolder(), foreground.GetSessionID(), "User archive evidence"},
	} {
		if err := NewSessionChunkWriter(fixture.folder).WriteChunk(ctx, fixture.session, []messages.Message{{Role: messages.MessageRoleUser, Content: fixture.summary}}, fixture.summary); err != nil {
			t.Fatal(err)
		}
	}
	for _, execution := range []*Runtime{r, worker} {
		output, err := execution.tools.tools["recall_session_chunks"].Call(ctx, `{"tags":[],"limit":10}`)
		if err != nil {
			t.Fatal(err)
		}
		own := "User archive evidence"
		if execution == worker {
			own = "Worker archive evidence"
		}
		if !strings.Contains(output, own) || !strings.Contains(output, "Backend archive evidence") {
			t.Fatalf("archive unavailable: %s", output)
		}
	}
}

func TestScheduledWorkerCopyFailureCanRetry(t *testing.T) {
	root := t.TempDir()
	source := filepath.Join(root, "source")
	manager, err := contextmanager.NewContextManager(source, "system")
	if err != nil {
		t.Fatal(err)
	}
	bad := filepath.Join(source, "z-broken.jsonl")
	if err := os.WriteFile(bad, []byte("broken"), 0600); err != nil {
		t.Fatal(err)
	}
	destination := filepath.Join(root, "worker")
	if err := os.MkdirAll(destination, 0700); err != nil {
		t.Fatal(err)
	}
	if err := installConversationCopy(source, destination); err == nil {
		t.Fatal("invalid transcript copied")
	}
	if contextmanager.CurrentSessionID(destination) != "" {
		t.Fatal("failed copy exposed a current session")
	}
	if err := os.Remove(bad); err != nil {
		t.Fatal(err)
	}
	if err := installConversationCopy(source, destination); err != nil {
		t.Fatal(err)
	}
	if contextmanager.CurrentSessionID(destination) != manager.GetSessionID() {
		t.Fatal("retry did not install complete history")
	}
}

func TestUserAgentImportPreservesRealtimeIdentityAndRemovesAbandonedCopy(t *testing.T) {
	cfg := Config{ConfigDir: t.TempDir(), InputMode: "realtime"}
	if err := initializeUserConversation(cfg); err != nil {
		t.Fatal(err)
	}
	user := filepath.Join(cfg.ConfigDir, "sessions", "user")
	identity := []byte(`{"id":"existing-conversation"}`)
	if err := os.WriteFile(filepath.Join(user, "conversation.json"), identity, 0600); err != nil {
		t.Fatal(err)
	}
	if err := recordConversationIdentity(user, unifiedUserConversationIdentity); err != nil {
		t.Fatal(err)
	}
	abandoned := filepath.Join(cfg.ConfigDir, "sessions", ".user-import-abandoned")
	if err := os.MkdirAll(abandoned, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(abandoned, "private.jsonl"), []byte("old history"), 0600); err != nil {
		t.Fatal(err)
	}
	backend := filepath.Join(cfg.ConfigDir, "sessions", "backend")
	manager, err := contextmanager.NewContextManager(backend, "old topic")
	if err != nil {
		t.Fatal(err)
	}
	cfg.InputMode = "stt"
	if err := initializeUserConversation(cfg); err != nil {
		t.Fatal(err)
	}
	if contextmanager.CurrentSessionID(user) != manager.GetSessionID() {
		t.Fatal("Classic history not imported")
	}
	if got, err := os.ReadFile(filepath.Join(user, "conversation.json")); err != nil || string(got) != string(identity) {
		t.Fatalf("identity=%s err=%v", got, err)
	}
	if _, err := os.Stat(abandoned); !os.IsNotExist(err) {
		t.Fatalf("abandoned private history remains: %v", err)
	}
}

func TestUserAgentImportResumesWithCapturedMemoryCursor(t *testing.T) {
	for _, installed := range []bool{false, true} {
		t.Run(map[bool]string{false: "before install", true: "after install"}[installed], func(t *testing.T) {
			cfg := Config{ConfigDir: t.TempDir()}
			root := filepath.Join(cfg.ConfigDir, "sessions")
			backend, user := filepath.Join(root, "backend"), filepath.Join(root, "user")
			manager, err := contextmanager.NewContextManager(backend, "history")
			if err != nil {
				t.Fatal(err)
			}
			candidate := filepath.Join(root, ".user-import-interrupted")
			if err := copyConversationTree(backend, candidate, user); err != nil {
				t.Fatal(err)
			}
			stage := userConversationImport{Candidate: filepath.Base(candidate), SessionID: manager.GetSessionID(), Cursor: "captured", HasCursor: true}
			if err := writeUserJSON(filepath.Join(root, ".user-import.json"), stage); err != nil {
				t.Fatal(err)
			}
			if installed {
				if err := os.Rename(candidate, user); err != nil {
					t.Fatal(err)
				}
			}
			memory := newMemoryDocStore(filepath.Join(cfg.ConfigDir, "memory")).dir
			if err := os.MkdirAll(memory, 0700); err != nil {
				t.Fatal(err)
			}
			if err := writeUserJSON(filepath.Join(memory, "state.json"), memoryDocsState{Cursors: map[string]string{backend: "later backend change", user: "stale"}}); err != nil {
				t.Fatal(err)
			}
			if err := initializeUserConversation(cfg); err != nil {
				t.Fatal(err)
			}
			var state memoryDocsState
			data, err := os.ReadFile(filepath.Join(memory, "state.json"))
			if err != nil {
				t.Fatal(err)
			}
			if err := json.Unmarshal(data, &state); err != nil {
				t.Fatal(err)
			}
			if state.Cursors[user] != "captured" || state.Cursors[backend] != "later backend change" {
				t.Fatalf("wrong recovered cursors: %+v", state.Cursors)
			}
			if _, err := os.Stat(filepath.Join(root, ".user-import.json")); !os.IsNotExist(err) {
				t.Fatalf("import marker remains: %v", err)
			}
		})
	}
}

func TestUserAgentForegroundInitializesBeforeMemoryConsumers(t *testing.T) {
	cfg := DefaultConfig()
	cfg.ConfigDir = t.TempDir()
	cfg.Model.Provider, cfg.Model.Model = "fake", "fake"
	r, err := newRuntime(cfg, func(r *Runtime) error {
		plane := r.memoryPlane.(*FilesystemMemoryPlane)
		plane.memoryWorkerMu.RLock()
		started := plane.memoryWorker != nil
		plane.memoryWorkerMu.RUnlock()
		if started {
			t.Error("memory consumer started before foreground initialization")
		}
		return r.initializeUserAgent()
	})
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	plane := r.memoryPlane.(*FilesystemMemoryPlane)
	plane.memoryWorkerMu.RLock()
	defer plane.memoryWorkerMu.RUnlock()
	if plane.memoryWorker == nil {
		t.Fatal("memory consumer did not start after initialization")
	}
}

func TestRuntimeArtifactCleanupCoversNewWorkerAndBothConversationRoots(t *testing.T) {
	cfg := Config{ConfigDir: t.TempDir()}
	_, cleaners := runtimeStorageMonitorParts(cfg)
	var cleaner StorageCleaner
	for _, item := range cleaners {
		if item.Name() == "tool_result_artifacts" {
			cleaner = item
		}
	}
	if cleaner == nil {
		t.Fatal("artifact cleaner missing")
	}
	var live, expired []string
	for _, owner := range []string{"backend", "user", filepath.Join("workers", "created-after-monitor")} {
		folder := filepath.Join(cfg.ConfigDir, "sessions", owner)
		manager, err := contextmanager.NewContextManager(folder, "system")
		if err != nil {
			t.Fatal(err)
		}
		keep, err := manager.StoreArtifact("text/plain", []byte("live"), contextmanager.ArtifactMetadata{})
		if err != nil {
			t.Fatal(err)
		}
		stale, err := manager.StoreArtifact("text/plain", []byte("expired"), contextmanager.ArtifactMetadata{ExpiresAt: time.Now().Add(-time.Minute)})
		if err != nil {
			t.Fatal(err)
		}
		live, expired = append(live, keep.Path), append(expired, stale.Path)
	}
	if _, err := cleaner.Clean(context.Background()); err != nil {
		t.Fatal(err)
	}
	for _, path := range live {
		if _, err := os.Stat(path); err != nil {
			t.Fatalf("live artifact removed: %s %v", path, err)
		}
	}
	for _, path := range expired {
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Fatalf("expired artifact remains: %s %v", path, err)
		}
	}
}

func TestRuntimeLogCleanupProtectsItsExecutingConversation(t *testing.T) {
	for _, unified := range []bool{false, true} {
		t.Run(map[bool]string{false: "standalone", true: "user agent"}[unified], func(t *testing.T) {
			cfg := DefaultConfig()
			cfg.ConfigDir = t.TempDir()
			r := &Runtime{config: cfg}
			if unified {
				r.userController = useragent.New[RunRequest, RunResult](useragent.Classic)
			}
			manager, err := contextmanager.NewContextManager(r.executionSessionFolder(), "system")
			if err != nil {
				t.Fatal(err)
			}
			logDir := filepath.Join(cfg.ConfigDir, "log")
			if err := os.MkdirAll(logDir, 0700); err != nil {
				t.Fatal(err)
			}
			active := filepath.Join(logDir, "llm-http-"+manager.GetSessionID()+".log")
			stale := filepath.Join(logDir, "llm-http-inactive.log")
			for _, path := range []string{active, stale} {
				if err := os.WriteFile(path, []byte("log"), 0600); err != nil {
					t.Fatal(err)
				}
			}
			_, cleaners := runtimeStorageMonitorParts(cfg, r.executionSessionFolder)
			for _, cleaner := range cleaners {
				if cleaner.Name() == "llm_http_log_0d" {
					if _, err := cleaner.Clean(context.Background()); err != nil {
						t.Fatal(err)
					}
				}
			}
			if _, err := os.Stat(active); err != nil {
				t.Fatalf("active log removed: %v", err)
			}
			if _, err := os.Stat(stale); !os.IsNotExist(err) {
				t.Fatalf("inactive log not removed: %v", err)
			}
		})
	}
}

func newScheduleWorkerTest(t *testing.T, model *scriptedModel, tools *ToolSet, timer *scheduleTestMCU) (*Runtime, *routines.Manager, *eventqueue.Queue) {
	t.Helper()
	cfg := withTestConfigDir(t, Config{InputMode: "realtime", Locale: "en-US", Model: ModelConfig{Provider: "fake"}})
	r := NewRuntimeWithDeps(cfg, &testModelResolver{model: model}, NewMemoryManager(""), tools, NewSkillIndex())
	t.Cleanup(func() { _ = r.Close() })
	if err := r.initializeUserAgent(); err != nil {
		t.Fatal(err)
	}
	if _, err := contextmanager.NewContextManager(r.executionSessionFolder(), "user"); err != nil {
		t.Fatal(err)
	}
	q, err := eventqueue.Open("")
	if err != nil {
		t.Fatal(err)
	}
	tasks := r.TaskManager()
	if err := tasks.SetDeliveryQueue(q); err != nil {
		t.Fatal(err)
	}
	r.SetWorkerTasks(tasks)
	manager, err := routines.Open(filepath.Join(cfg.ConfigDir, "routines", "state.json"), timer, r.runRoutine)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(manager.Close)
	r.tools.tools["schedule"] = &ScheduleTool{runtime: r, manager: manager, now: time.Now}
	return r, manager, q
}

func TestUserAgentOneShotScheduleDelivery(t *testing.T) {
	const answer = "QA1895AC 2022"
	model := &scriptedModel{responses: []*llms.ContentResponse{
		toolCallResponse("list", "schedule", `{"action":"list"}`),
		toolCallResponse("create", "schedule", `{"action":"create","kind":"background","task":"Reply QA1895AC and the result of 674 times 3.","delay_s":30}`),
		// If the creator takes another turn it will report the same answer.
		contentResponse(answer),
		contentResponse(answer),
	}}
	r, manager, q := newScheduleWorkerTest(t, model, &ToolSet{tools: map[string]langtools.Tool{}}, &scheduleTestMCU{})
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	tasks := r.TaskManager()
	req := r.BackgroundWorkerRequest("In 30 seconds reply QA1895AC and the result of 674 times 3 once. Only confirm creation now.")
	req.SingleSchedule = true
	creator, err := tasks.Submit(req)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tasks.Wait(ctx, creator.ID); err != nil {
		t.Fatal(err)
	}
	items, _ := manager.List()
	if len(items) != 1 {
		t.Fatalf("scheduled %v", items)
	}
	routine := items[0]
	consume := func() agenttask.Task {
		t.Helper()
		entries := q.ListPending()
		if len(entries) != 1 {
			t.Fatalf("pending=%+v", entries)
		}
		task, ok := agenttask.DecodeFinished(entries[0].Event)
		if !ok || task.Status != agenttask.StatusCompleted {
			t.Fatalf("unexpected event: %+v", entries[0])
		}
		if err := tasks.AckDelivery(q, entries[0].ID); err != nil {
			t.Fatal(err)
		}
		return task
	}
	setup := consume()
	if setup.ID != creator.ID || setup.ScheduleReceipt == nil || !setup.ScheduleReceipt.TimerConfirmed ||
		!setup.ScheduleReceipt.RunAt.Equal(routine.RunAt) || setup.Result == "" ||
		strings.Contains(setup.Result, "QA1895AC") || strings.Contains(setup.Result, "2022") {
		t.Fatalf("unexpected creation confirmation: %+v", setup)
	}
	routine.LastRunAt = routine.RunAt
	if _, err := r.runRoutine(ctx, routine); err != nil {
		t.Fatal(err)
	}
	due := consume()
	if due.ID == creator.ID || due.ScheduleReceipt != nil || due.Prompt != routine.Task || due.Result != answer || len(q.ListPending()) != 0 {
		t.Fatalf("due=%+v pending=%v", due, q.ListPending())
	}
}

func runScheduleWorker(t *testing.T, r *Runtime, req agenttask.Request) (agenttask.Task, []string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	var logs strings.Builder
	restore := logging.SetOutput(&logs)
	tasks := r.TaskManager()
	task, err := tasks.Submit(req)
	if err == nil {
		task, err = tasks.Wait(ctx, task.ID)
	}
	restore()
	if err != nil {
		t.Fatal(err)
	}
	var checks []string
	for line := range strings.Lines(logs.String()) {
		if strings.Contains(line, " schedule_receipt_missing ") {
			checks = append(checks, line)
		}
	}
	return task, checks
}

func TestUserAgentOneShotScheduleReceiptCheck(t *testing.T) {
	const answer = "Setup complete."
	model := &scriptedModel{responses: []*llms.ContentResponse{
		toolCallResponse("list", "schedule", `{"action":"list"}`),
		toolCallResponse("create", "schedule", `{"action":"create","kind":"background","task":"Private reminder","delay_s":30}`),
		contentResponse(answer),
	}}
	r, manager, _ := newScheduleWorkerTest(t, model, &ToolSet{tools: map[string]langtools.Tool{}}, &scheduleTestMCU{})
	task, checks := runScheduleWorker(t, r, r.BackgroundWorkerRequest("Set a private reminder."))
	items, _ := manager.List()
	if len(items) != 1 || task.Result != answer || task.ScheduleReceipt != nil {
		t.Fatalf("task=%+v schedules=%+v", task, items)
	}
	if len(checks) != 1 || !strings.Contains(checks[0], "task_id="+task.ID) ||
		!strings.Contains(checks[0], "routine_id="+items[0].ID) ||
		!strings.Contains(checks[0], "scope=unspecified") || !strings.Contains(checks[0], "reason=missing_scope") ||
		strings.Contains(checks[0], items[0].Task) || strings.Contains(checks[0], task.Prompt) || strings.Contains(checks[0], answer) {
		t.Fatalf("unexpected receipt diagnostics: %q", checks)
	}
}

func TestUserAgentOneShotScheduleUnconfirmed(t *testing.T) {
	model := &scriptedModel{responses: []*llms.ContentResponse{
		// Missing kind must allow the Worker to correct the rejected call.
		toolCallResponse("invalid", "schedule", `{"action":"create","task":"First","delay_s":30}`),
		toolCallResponse("valid", "schedule", `{"action":"create","kind":"background","task":"First","delay_s":30}`),
	}}
	r, manager, _ := newScheduleWorkerTest(t, model, &ToolSet{tools: map[string]langtools.Tool{}}, &scheduleTestMCU{armErr: errors.New("MCU timeout")})
	req := r.BackgroundWorkerRequest("Set one reminder.")
	req.SingleSchedule = true
	done, checks := runScheduleWorker(t, r, req)
	items, _ := manager.List()
	if len(checks) != 0 || len(items) != 1 || done.ScheduleReceipt == nil || done.ScheduleReceipt.TimerConfirmed || !strings.Contains(done.Result, "couldn't confirm") {
		t.Fatalf("result=%+v checks=%q schedules=%+v", done, checks, items)
	}
}

func TestUserAgentOneShotScheduleOtherWork(t *testing.T) {
	first := toolCallResponse("first", "schedule", `{"action":"create","kind":"background","task":"First","delay_s":30}`)
	second := toolCallResponse("second", "schedule", `{"action":"create","kind":"background","task":"Second","delay_s":60}`)
	weather := toolCallResponse("forecast", "weather", `{}`)
	both := multiToolCallResponse(first.Choices[0].ToolCalls[0], second.Choices[0].ToolCalls[0])
	for _, tc := range []struct {
		name, goal, answer string
		single, steer      bool
		calls              []*llms.ContentResponse
	}{
		{"two reminders", "Set two reminders.", "Both set.", false, false, []*llms.ContentResponse{first, second}},
		// The loop runs just one call per turn. The next turn retries the skipped call.
		{"parallel calls", "Set two reminders.", "Both set.", true, false, []*llms.ContentResponse{both, second}},
		{"skipped sibling", "Set two reminders.", "Only one set.", true, false, []*llms.ContentResponse{both}},
		{"lookup after", "Set a reminder and check the weather.", "Set. It is sunny.", false, false, []*llms.ContentResponse{first, weather}},
		{"lookup before", "Check the weather and set a reminder.", "It is sunny. Reminder set.", true, false, []*llms.ContentResponse{weather, first}},
		{"updated goal", "Set a reminder.", "Both set. It is sunny.", true, true, []*llms.ContentResponse{first, second, weather}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			model := &scriptedModel{responses: append(tc.calls, contentResponse(tc.answer))}
			tools := &ToolSet{tools: map[string]langtools.Tool{"weather": namedTestTool("weather", "sunny")}}
			r, manager, _ := newScheduleWorkerTest(t, model, tools, &scheduleTestMCU{})
			req := r.BackgroundWorkerRequest(tc.goal)
			req.SingleSchedule = tc.single
			var answer string
			if tc.steer {
				run := RunRequest{Input: req.Prompt, Worker: &req}
				var sent bool
				run.FinalSteerProvider = func(context.Context) (RunSteerMessage, bool) {
					if sent {
						return RunSteerMessage{}, false
					}
					sent = true
					return RunSteerMessage{Content: "Also set a second reminder and check the weather.", Timestamp: time.Now()}, true
				}
				result, err := r.RunWorker(t.Context(), "mixed", run)
				if err != nil {
					t.Fatal(err)
				}
				answer = result.Output
			} else {
				done, checks := runScheduleWorker(t, r, req)
				if len(checks) != 0 || done.ScheduleReceipt != nil {
					t.Fatalf("unexpected receipt or diagnostic: %+v %q", done, checks)
				}
				answer = done.Result
			}
			items, _ := manager.List()
			if answer != tc.answer {
				t.Fatalf("result=%q schedules=%+v", answer, items)
			}
			if slices.Contains(tc.calls, weather) && !runtimeModelCallToolResponseContains(model.messages[len(model.messages)-1], "sunny") {
				t.Fatal("missing weather observation")
			}
			want := []string{"First"}
			if slices.Contains(tc.calls, second) {
				want = append(want, "Second")
			}
			var saved []string
			for _, item := range items {
				saved = append(saved, item.Task)
			}
			if !slices.Equal(saved, want) {
				t.Fatalf("reminders=%+v", items)
			}
		})
	}
}

func TestUserAgentScheduledWorkerPublishesEachOccurrence(t *testing.T) {
	model := &scriptedModel{responses: []*llms.ContentResponse{
		toolCallResponse("water", "schedule", `{"action":"create","kind":"background","task":"Remind the user to drink water.","delay_s":60,"interval_s":60}`),
		contentResponse("Reminder set."),
		contentResponse("<tts>Reminder.</tts>Drink water!"),
		contentResponse("[tts]Time for another drink.[/tts]"),
		contentResponse("Refill your bottle."),
	}}
	shot := &stubTool{name: "screenshot"}
	tools := &ToolSet{tools: map[string]langtools.Tool{"screenshot": shot, "shell": &ShellTool{}, "gui_only": namedTestTool("gui_only", "private")}}
	r, manager, q := newScheduleWorkerTest(t, model, tools, &scheduleTestMCU{})
	userID := contextmanager.CurrentSessionID(r.executionSessionFolder())
	// Both scheduling and the first reminder must finish while a GUI Worker owns the phone.
	release, err := r.devicePermission.acquire(t.Context(), "gui-worker")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	task := r.TaskRequest(agenttask.KindBackground, "Remind me to drink water every minute")
	if _, err := r.RunWorker(ctx, "set-reminder", RunRequest{Input: task.Prompt, Worker: &task}); err != nil {
		t.Fatal(err)
	}
	items, _ := manager.List()
	if len(items) != 1 || items[0].Kind != agenttask.KindBackground || items[0].SessionID != userID {
		t.Fatalf("background schedule = %+v", items)
	}
	routine := items[0]
	for i, want := range []string{"Drink water!", "Time for another drink.", "Refill your bottle."} {
		routine.LastRunAt = routine.RunAt
		output, err := r.runRoutine(ctx, routine)
		if err != nil || output != want {
			t.Fatalf("output=%q err=%v", output, err)
		}
		last := model.messages[len(model.messages)-1]
		if runtimeModelCallContains(last, "<tts>") || runtimeModelCallContains(last, "[tts]") {
			t.Fatal("scheduled Worker inherited a speech prompt or replayed speech markup")
		}
		if i == 1 && !runtimeModelCallContains(last, "Drink water!") {
			t.Fatal("repeating background schedule lost its previous result")
		}
		if slices.Contains(modelToolNames(model.tools[len(model.tools)-1]), "gui_only") {
			t.Fatal("background schedule inherited the GUI tool catalog")
		}
		pending := q.ListPending()
		if len(pending) != 1 {
			t.Fatalf("pending=%+v", pending)
		}
		update, ok := agenttask.DecodeFinished(pending[0].Event)
		if !ok || update.Kind != routine.Kind || update.Status != agenttask.StatusCompleted || update.Result != want || update.Prompt != routine.Task {
			t.Fatalf("update=%+v", update)
		}
		if err := q.Ack(pending[0].ID); err != nil {
			t.Fatal(err)
		}
		if i == 0 {
			release()
		}
		routine.RunAt = routine.RunAt.Add(time.Minute)
	}
	if len(shot.inputs) != 0 {
		t.Fatal("a reminder captured the phone screen")
	}
}

func TestUserAgentScheduledGUIWorkerOwnsDeviceFromStart(t *testing.T) {
	cfg := withTestConfigDir(t, Config{InputMode: "realtime", Model: ModelConfig{Provider: "fake"}})
	model := &interruptTestModel{}
	shot := &stubTool{name: "screenshot"}
	tools := &ToolSet{tools: map[string]langtools.Tool{"screenshot": shot}}
	r := NewRuntimeWithDeps(cfg, &testModelResolver{model: model}, NewMemoryManager(""), tools, NewSkillIndex())
	defer r.Close()
	if err := r.initializeUserAgent(); err != nil {
		t.Fatal(err)
	}
	user, err := contextmanager.NewContextManager(r.executionSessionFolder(), "user")
	if err != nil {
		t.Fatal(err)
	}
	routine := routines.Routine{ID: "display", Kind: agenttask.KindGUI, SessionID: user.GetSessionID(), Task: "Read the phone screen", RunAt: time.Now()}
	model.generate = func(context.Context, []llms.MessageContent) (*llms.ContentResponse, error) {
		if release, _, owner := r.devicePermission.tryAcquire("other"); release != nil || owner != routine.ID {
			t.Fatalf("device owner before first model call = %q, want %q", owner, routine.ID)
		}
		return contentResponse("Checked."), nil
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	if _, err := r.runRoutine(ctx, routine); err != nil {
		t.Fatal(err)
	}
	if len(shot.inputs) != 1 || r.devicePermission.workerActive() {
		t.Fatalf("captures=%d, device still held=%t", len(shot.inputs), r.devicePermission.workerActive())
	}
}
