package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"aico-agent/internal/agent"
	"aico-agent/internal/agent/agentpath"
	"aico-agent/internal/agent/contextmanager"
	"aico-agent/internal/agent/messages"
	"aico-agent/internal/agent/model"
	"aico-agent/internal/agent/realtimevoice"
	"aico-agent/internal/agenttask"
	"aico-agent/internal/eventqueue"
	"aico-agent/internal/logging"
	streamcontract "aico-agent/internal/stream"

	"github.com/gorilla/websocket"
	"github.com/tmc/langchaingo/llms"
)

type delegationTestModel struct {
	model.Model
	answer func(string) string
}

func (m delegationTestModel) Spec() model.ModelSpec { return model.ModelSpec{} }

func (m delegationTestModel) GenerateContent(_ context.Context, input []llms.MessageContent, _ ...llms.CallOption) (*llms.ContentResponse, error) {
	text := input[len(input)-1].Parts[0].(llms.TextContent).Text
	return &llms.ContentResponse{Choices: []*llms.ContentChoice{{Content: m.answer(text)}}}, nil
}

// Neither kind of commentary requires a user message, a tool call, or
// an explicit response.create.
func TestLiveNotificationsAndTaskDelivery(t *testing.T) {
	for _, provider := range []string{"moss", "qwen", "openai"} {
		t.Run(provider, func(t *testing.T) { testLiveTaskDelivery(t, provider) })
	}
}

func TestRealtimeFunctionDelegation(t *testing.T) {
	tasks := agenttask.NewManager(staticTaskRunner{})
	tasks.Suspend() // Hold the goal in the queue across all three calls.
	t.Cleanup(tasks.Close)
	busyTestTasks = tasks
	sink := &lockedSemanticSink{}
	busyTestSemanticSink = sink
	t.Cleanup(func() { busyTestTasks, busyTestSemanticSink = nil, nil })
	router := &delegationTestModel{answer: func(input string) string {
		var state struct {
			Request    realtimevoice.Delegation    `json:"request"`
			Candidates []agent.DelegationCandidate `json:"candidates"`
		}
		if err := json.Unmarshal([]byte(input), &state); err != nil {
			t.Error(err)
			return ""
		}
		switch state.Request.Objective {
		case "open it":
			if len(state.Request.Context) != 1 || state.Request.Context[0].Content != "Settings" {
				t.Error("missing provider context")
			}
			return `{"actions":[{"action":"create","kind":"gui","task":"open Settings"}]}`
		case "change", "stop":
			if len(state.Candidates) != 1 {
				t.Errorf("missing previous goal: %s", input)
				return ""
			}
			target := state.Candidates[0]
			if state.Request.Objective == "change" && target.Goal == "open Settings" {
				return `{"actions":[{"action":"update","task_id":"` + target.ID + `","task":"open Maps"}]}`
			}
			if state.Request.Objective == "stop" && target.Goal == "open Maps" {
				return `{"actions":[{"action":"cancel","task_id":"` + target.ID + `"}]}`
			}
		}
		t.Errorf("unexpected helper input: %s", input)
		return ""
	}}
	s, bridge, done := startBusyTestSessionWithRouter(t, 5*time.Second, false, nil, 0,
		realtimevoice.Capabilities{ExplicitToolContinuation: true}, router)
	chat := busyTestRequest(t, s, bridge, done, "user-turn")
	s.events <- realtimevoice.Event{Kind: realtimevoice.EventResponseStarted, ResponseID: "r"}
	send := func(id, name, arguments string) {
		s.events <- realtimevoice.Event{Kind: realtimevoice.EventToolCall, ResponseID: "r", CallID: id, Name: name, Arguments: arguments}
	}
	send("old", "create_agent_task", `{"task":"must not run"}`)
	send("empty", "delegate", `{"objective":" "}`)
	send("one", "delegate", `{"objective":"open it","context":"Settings","kind":"background"}`)
	send("one", "delegate", `{"objective":"duplicate"}`)
	send("two", "delegate", `{"objective":"change"}`)
	send("three", "delegate", `{"objective":"stop"}`)
	s.events <- realtimevoice.Event{Kind: realtimevoice.EventResponseDone, ResponseID: "r"}
	for range 5 {
		select {
		case <-s.toolResults:
		case <-time.After(2 * time.Second):
			t.Fatal("missing function receipt")
		}
	}
	select {
	case <-s.created:
	case <-time.After(2 * time.Second):
		t.Fatal("missing explicit continuation")
	}
	s.events <- realtimevoice.Event{Kind: realtimevoice.EventResponseStarted, ResponseID: "reply"}
	s.events <- realtimevoice.Event{Kind: realtimevoice.EventResponseDone, ResponseID: "reply"}
	requireBusyEvent(t, chat, agent.RealtimeChatEventDone)
	outstanding := tasks.Outstanding()
	if len(outstanding) != 1 || outstanding[0].Status != agenttask.StatusCancelled ||
		outstanding[0].Prompt != "open Maps" || outstanding[0].Kind != agenttask.KindGUI {
		t.Fatalf("unexpected tasks: %+v", outstanding)
	}
	receipts := map[string]streamcontract.EventKind{}
	for _, e := range sink.snapshot() {
		if e.Kind == streamcontract.EventToolCompleted || e.Kind == streamcontract.EventToolFailed {
			receipts[e.CallID] = e.Kind
		}
	}
	if len(receipts) != 5 || receipts["old"] != streamcontract.EventToolFailed || receipts["empty"] != streamcontract.EventToolFailed ||
		receipts["one"] != streamcontract.EventToolCompleted || receipts["two"] != streamcontract.EventToolCompleted || receipts["three"] != streamcontract.EventToolCompleted {
		t.Fatalf("unexpected function receipts: %v", receipts)
	}
}

func TestRealtimeTranscriptFunctionEcho(t *testing.T) {
	tasks := agenttask.NewManager(staticTaskRunner{})
	tasks.Suspend()
	t.Cleanup(tasks.Close)
	busyTestTasks = tasks
	t.Cleanup(func() { busyTestTasks = nil })
	cfg := agent.DefaultConfig()
	cfg.ConfigDir = t.TempDir()
	setup := busySessionSetup{capabilities: realtimevoice.Capabilities{ExplicitToolContinuation: true}}
	setup.router = &delegationTestModel{answer: func(string) string {
		t.Error("a transcript echo reached the helper")
		return `{"actions":[]}`
	}}
	setup.tools = agent.NewBuiltinToolSetFromConfig(cfg, agent.ProxyConfig{})
	setup.tools.RegisterEnterTextTool(setup.router, cfg.DeviceTypeOrDefault)
	s, _, done := setup.start(t, 5*time.Second)
	s.events <- realtimevoice.Event{Kind: realtimevoice.EventTranscriptFinal, Role: "user", Text: "请打开微信。", TextSource: "audio", Final: true}
	s.events <- realtimevoice.Event{Kind: realtimevoice.EventResponseStarted, ResponseID: "r"}
	s.events <- realtimevoice.Event{Kind: realtimevoice.EventToolCall, ResponseID: "r", CallID: "echo", Name: "delegate", Arguments: `{"objective":"Open WeChat"}`}
	s.events <- realtimevoice.Event{Kind: realtimevoice.EventResponseDone, ResponseID: "r"}
	select {
	case <-s.created:
	case err := <-done:
		t.Fatalf("session ended: %v", err)
	case <-time.After(3 * time.Second):
		t.Fatal("missing continuation after the echo receipt")
	}
	active := tasks.Active()
	if len(s.toolResults) != 1 || len(active) != 1 || active[0].GoalRevision != 1 || active[0].FirstStep == nil ||
		active[0].FirstStep.Command != "device-cli open WeChat" || active[0].Cause.CallID != "" {
		t.Fatalf("expected one transcript step and one receipt: %+v", active)
	}
}

func TestRealtimeStepReceipt(t *testing.T) {
	for _, tc := range []struct {
		name, objective, early string
		slow, busy, finished   bool
	}{
		{name: "outcome", objective: "打开微信", finished: true},
		{name: "after its transcript", objective: "Open WeChat", early: "打开微信。", finished: true},
		{name: "slow step", objective: "打开微信", slow: true},
		{name: "queued step", objective: "打开微信", busy: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			q, err := eventqueue.Open("")
			if err != nil {
				t.Fatal(err)
			}
			release := make(chan struct{})
			unblock := sync.OnceFunc(func() { close(release) })
			tasks := agenttask.NewManager(userAgentRunnerFunc(func(ctx context.Context, prompt string) (string, error) {
				if tc.slow || tc.busy {
					select {
					case <-release:
					case <-ctx.Done():
						return "", ctx.Err()
					}
				}
				return "已打开 WeChat。", nil
			}))
			t.Cleanup(tasks.Close)
			t.Cleanup(unblock)
			if err := tasks.SetDeliveryQueue(q); err != nil {
				t.Fatal(err)
			}
			if tc.busy {
				if _, err := tasks.CreateKind(agenttask.KindGUI, "long goal"); err != nil {
					t.Fatal(err)
				}
			}
			busyTestTasks = tasks
			t.Cleanup(func() { busyTestTasks = nil })
			cfg := agent.DefaultConfig()
			cfg.ConfigDir = t.TempDir()
			setup := busySessionSetup{capabilities: realtimevoice.Capabilities{ExplicitToolContinuation: true}}
			setup.router = &delegationTestModel{answer: func(string) string {
				t.Error("a direct step reached the helper")
				return `{"actions":[]}`
			}}
			setup.tools = agent.NewBuiltinToolSetFromConfig(cfg, agent.ProxyConfig{})
			setup.tools.RegisterEnterTextTool(setup.router, cfg.DeviceTypeOrDefault)
			s, _, done := setup.start(t, 10*time.Second)
			if tc.early != "" {
				s.events <- realtimevoice.Event{Kind: realtimevoice.EventTranscriptFinal, Role: "user", Text: tc.early, TextSource: "audio", Final: true}
			}
			start := time.Now()
			s.events <- realtimevoice.Event{Kind: realtimevoice.EventResponseStarted, ResponseID: "r"}
			s.events <- realtimevoice.Event{Kind: realtimevoice.EventToolCall, ResponseID: "r", CallID: "step", Name: "delegate", Arguments: jsonArguments(tc.objective)}
			s.events <- realtimevoice.Event{Kind: realtimevoice.EventResponseDone, ResponseID: "r"}
			select {
			case <-s.created:
			case err := <-done:
				t.Fatalf("session ended: %v", err)
			case <-time.After(6 * time.Second):
				t.Fatal("missing receipt")
			}
			waited := time.Since(start)
			if len(s.toolResults) != 1 {
				t.Fatalf("receipts=%d, want 1", len(s.toolResults))
			}
			receipt := s.lastReceipt()
			if strings.Contains(receipt, `"finished"`) != tc.finished || strings.Contains(receipt, "已打开 WeChat") != tc.finished || strings.Contains(receipt, `"accepted"`) == tc.finished {
				t.Fatalf("finished=%t, got %s", tc.finished, receipt)
			}
			if !tc.slow && waited > 2*time.Second {
				t.Fatalf("receipt took %v", waited)
			}
			unblock()
			for _, task := range tasks.Active() {
				ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
				_, _ = tasks.Wait(ctx, task.ID)
				cancel()
			}
			if pending := len(q.ListPending()); (pending == 0) != tc.finished {
				t.Fatalf("finished=%t, but %d results are pending", tc.finished, pending)
			}
		})
	}
}

func jsonArguments(objective string) string {
	return realtimeToolJSON(map[string]string{"objective": objective})
}

func TestRealtimeFunctionProgressWaitsForIdleWithoutRequestingResponse(t *testing.T) {
	q, err := eventqueue.Open("")
	if err != nil {
		t.Fatal(err)
	}
	reported, finish := make(chan struct{}), make(chan struct{})
	tasks := agenttask.NewManager(userAgentRunnerFunc(func(ctx context.Context, _ string) (string, error) {
		report := agenttask.StepRecorderFromContext(ctx)
		report(agenttask.ProgressStep("Searching records"))
		report(agenttask.ProgressStep("Checking shipment"))
		close(reported)
		select {
		case <-finish:
			return "Order shipped", nil
		case <-ctx.Done():
			return "", ctx.Err()
		}
	}))
	t.Cleanup(tasks.Close)
	if err := tasks.SetDeliveryQueue(q); err != nil {
		t.Fatal(err)
	}
	busyTestTasks = tasks
	t.Cleanup(func() { busyTestTasks = nil })
	router := &delegationTestModel{answer: func(string) string {
		return `{"actions":[{"action":"create","kind":"gui","task":"find my order"}]}`
	}}
	s, bridge, done := startBusyTestSessionWithRouter(t, 5*time.Second, false, nil, 0,
		realtimevoice.Capabilities{ExplicitToolContinuation: true}, router)
	chat := busyTestRequest(t, s, bridge, done, "order")
	s.events <- realtimevoice.Event{Kind: realtimevoice.EventResponseStarted, ResponseID: "call"}
	s.events <- realtimevoice.Event{Kind: realtimevoice.EventToolCall, ResponseID: "call", CallID: "fc", Name: "delegate", Arguments: `{"objective":"find my order"}`}
	s.events <- realtimevoice.Event{Kind: realtimevoice.EventResponseDone, ResponseID: "call"}
	wait := func(ch <-chan struct{}, what string) {
		t.Helper()
		select {
		case <-ch:
		case err := <-done:
			t.Fatalf("session ended waiting for %s: %v", what, err)
		case <-time.After(3 * time.Second):
			t.Fatalf("timed out waiting for %s", what)
		}
	}
	wait(s.toolResults, "delegate receipt")
	wait(s.created, "tool continuation")
	wait(reported, "Worker progress")
	changed := q.Subscribe()
	if pending := q.ListPending(); len(pending) != 1 || pending[0].Kind != agenttask.EventProgress || s.countTexts("shipment") != 0 {
		t.Fatalf("progress interrupted the continuation: pending=%v text=%q", pending, s.lastText())
	}
	s.events <- realtimevoice.Event{Kind: realtimevoice.EventResponseStarted, ResponseID: "ack"}
	s.events <- realtimevoice.Event{Kind: realtimevoice.EventResponseDone, ResponseID: "ack"}
	requireBusyEvent(t, chat, agent.RealtimeChatEventDone)
	wait(changed, "progress acknowledgement")
	if s.countTexts("Searching records") != 0 || s.countTexts("Checking shipment") != 1 || !strings.Contains(s.lastText(), "status=running") {
		t.Fatalf("expected only the latest running milestone, got %q", s.lastText())
	}
	if len(s.created) != 0 || len(s.toolResults) != 0 || len(q.ListPending()) != 0 {
		t.Fatal("progress requested a response, repeated the receipt or remained pending")
	}
	close(finish)
	wait(s.created, "final result response")
	if !strings.Contains(s.lastText(), "Order shipped") || s.countTexts("Checking shipment") != 1 {
		t.Fatalf("unexpected final result: %q", s.lastText())
	}
}

func TestRealtimeFunctionWithdrawalBeforeDispatch(t *testing.T) {
	tasks := agenttask.NewManager(staticTaskRunner{})
	defer tasks.Close()
	tasks.Suspend()
	cfg := agent.DefaultConfig()
	cfg.ConfigDir = t.TempDir()
	model := delegationTestModel{answer: func(input string) string {
		if strings.Contains(input, "end navigation") {
			return `{"actions":[{"action":"create","task":"stop navigation"}]}`
		}
		if strings.Contains(input, "replace Maps") {
			return `{"actions":[{"action":"cancel","task_id":"` + tasks.Active()[0].ID + `"},{"action":"create","kind":"gui","task":"open Settings"}]}`
		}
		if len(tasks.Active()) > 0 {
			return `{"actions":[]}`
		}
		return `{"actions":[{"action":"create","kind":"gui","task":"open Maps","operation":{"type":"open_app","app":"Maps"}}]}`
	}}
	tools := agent.NewBuiltinToolSetFromConfig(cfg, agent.ProxyConfig{})
	tools.RegisterEnterTextTool(model, cfg.DeviceTypeOrDefault)
	runtime := agent.NewRuntimeWithDeps(cfg, model, nil, tools, agent.NewSkillIndex())
	defer runtime.Close()
	d := newRealtimeDelegations(nil, realtimeVoiceToolExecutor{runtime: runtime, tasks: tasks})
	var wg sync.WaitGroup
	defer wg.Wait()
	enqueue := func(ctx context.Context, id string) {
		call := realtimevoice.Event{Kind: realtimevoice.EventToolCall, Name: "delegate", Arguments: `{"objective":"could you open Maps"}`, CallID: id}
		call.Delegation = functionDelegation(call, "turn")
		startRealtimeToolCall(ctx, &d, call, nil, &wg)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	enqueue(ctx, "withdrawn")
	enqueue(ctx, "queued-withdrawn")
	enqueue(t.Context(), "kept")
	// Even a valid decision already returned by the model must be discarded.
	first := <-d.results
	cancel()
	if end, receipt, err := d.apply(&wg, first); err != nil || end || receipt != nil || len(tasks.Active()) != 0 {
		t.Fatal("withdrawal started work or returned a function result")
	}
	_, receipt, err := d.apply(&wg, <-d.results)
	if err != nil || receipt == nil || receipt.call.CallID != "kept" || receipt.isError || len(tasks.Active()) != 1 {
		t.Fatalf("next delegation lost: %+v, %v", receipt, err)
	}
	if strings.Contains(receipt.output, tasks.Active()[0].ID) || strings.Contains(receipt.output, "open Maps") {
		t.Fatal("function receipt exposed the Worker ID or rewritten prompt")
	}
	if step := tasks.Active()[0].FirstStep; step == nil || step.Command != "device-cli open Maps" {
		t.Fatalf("missing queued Helper operation: %+v", step)
	}
	enqueue(t.Context(), "repeat")
	end, receipt, err := d.apply(&wg, <-d.results)
	if err != nil || end || receipt == nil || receipt.isError || receipt.created != nil || receipt.output != `{"status":"noop"}` || len(tasks.Active()) != 1 {
		t.Fatalf("repeated request should receive a neutral receipt: %+v, %v", receipt, err)
	}
	guiID := tasks.Active()[0].ID
	call := realtimevoice.Event{Kind: realtimevoice.EventToolCall, Name: "delegate", Arguments: `{"objective":"end navigation"}`, CallID: "append"}
	call.Delegation = functionDelegation(call, "turn")
	startRealtimeToolCall(t.Context(), &d, call, nil, &wg)
	_, receipt, err = d.apply(&wg, <-d.results)
	if err != nil || receipt == nil || receipt.isError || receipt.created != nil || !strings.Contains(receipt.output, `"action":"update"`) {
		t.Fatalf("appended goal should return an update, not a second creation: %+v, %v", receipt, err)
	}
	if active := tasks.Active(); len(active) != 1 || active[0].ID != guiID || active[0].FirstStep != nil || !strings.Contains(active[0].Prompt, "open Maps") || !strings.Contains(active[0].Prompt, "stop navigation") {
		t.Fatalf("queued GUI goal was not extended: %+v", active)
	}
	call = realtimevoice.Event{Kind: realtimevoice.EventToolCall, Name: "delegate", Arguments: `{"objective":"replace Maps"}`, CallID: "replace"}
	call.Delegation = functionDelegation(call, "turn")
	startRealtimeToolCall(t.Context(), &d, call, nil, &wg)
	_, receipt, err = d.apply(&wg, <-d.results)
	if err != nil || receipt == nil || receipt.isError || receipt.created == nil || receipt.created.Prompt != "open Settings" ||
		len(tasks.Active()) != 1 || tasks.Active()[0].ID != receipt.created.ID || !strings.Contains(receipt.output, `["cancel","create"]`) ||
		strings.Contains(receipt.output, "task_") || strings.Contains(receipt.output, "Settings") {
		t.Fatalf("expected one private, combined receipt linking the replacement: %+v, %v", receipt, err)
	}
}

func testLiveTaskDelivery(t *testing.T, provider string) {
	connected := make(chan *websocket.Conn, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var upgrader websocket.Upgrader
		conn, err := upgrader.Upgrade(w, r, nil)
		if err == nil {
			connected <- conn
		}
	}))
	defer server.Close()
	cfg := agent.DefaultConfig()
	cfg.ConfigDir = t.TempDir()
	cfg.Locale = "zh-CN"
	cfg.InputMode = "realtime"
	cfg.VoiceModel = agent.VoiceModelConfig{Provider: provider, Endpoint: "ws" + strings.TrimPrefix(server.URL, "http"), APIKey: "test"}
	cfg.Audio = agent.AudioConfig{Backend: "audio_service", Socket: busyTestAudio(t), SampleRate: 16000, Channels: 1, BitWidth: 16}
	model := delegationTestModel{answer: func(input string) string {
		if strings.Contains(input, "wrap up our chat") {
			return `{"actions":[{"action":"end_conversation"}]}`
		}
		if strings.Contains(input, "Open Bilibili") {
			return `{"actions":[{"action":"create","task":"Open Bilibili","kind":"gui"}]}`
		}
		if !strings.Contains(input, "prepare report") || !strings.Contains(input, "use last month") {
			t.Errorf("missing objective or conversation: %s", input)
		}
		return `{"actions":[{"action":"create","task":"prepare last month's report","kind":"background"}]}`
	}}
	tools := agent.NewBuiltinToolSetFromConfig(cfg, agent.ProxyConfig{})
	tools.RegisterEnterTextTool(model, cfg.DeviceTypeOrDefault)
	runtime := agent.NewRuntimeWithDeps(cfg, model, nil, tools, agent.NewSkillIndex())
	defer runtime.Close()
	// Reopen a persisted conversation. Neither the restored question nor
	// the old outcome should trigger a new response or commentary append.
	setup, _ := realtimeSessionSetup(cfg, runtime, nil, false)
	if err := runtime.PrepareUserContext(setup.Instructions); err != nil {
		t.Fatal(err)
	}
	history, err := agent.InitializeContextManager(setup.Instructions, agentpath.UserContextManagerSessionFolder(cfg.ConfigDir), nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := history.AppendMessages([]messages.Message{
		{Role: messages.MessageRoleUser, Content: "previous question"},
		{Role: messages.MessageRoleAssistant, Content: "previous answer"},
		{Role: messages.MessageRoleNotice, Content: formatRealtimeTaskUpdates(nil, []agenttask.Task{{ID: "private_id", Status: agenttask.StatusCompleted, Result: "flight CA1234"}}, nil)},
	}); err != nil {
		t.Fatal(err)
	}
	if err := runtime.VoiceNotificationSink().Publish(context.Background(), agent.VoiceNotificationEvent{
		Code: "storage", Severity: agent.SeverityWarning, State: agent.VoiceNotificationActive, DedupeKey: "storage:device",
	}); err != nil {
		t.Fatal(err)
	}
	q, err := eventqueue.Open("")
	if err != nil {
		t.Fatal(err)
	}
	finishReport := make(chan struct{})
	tasks := agenttask.NewManager(userAgentRunnerFunc(func(ctx context.Context, prompt string) (string, error) {
		if strings.HasPrefix(prompt, "打开短信。\n") || strings.HasPrefix(prompt, "在当前设备上打开短信。\n") {
			return "Messages is open.", nil
		}
		if strings.HasPrefix(prompt, "Open Bilibili") {
			observation, ok := agenttask.TaskObservationFromContext(ctx)
			if !ok || observation.Task.Kind != agenttask.KindGUI {
				t.Error("app launch was not routed to a device Worker")
			}
			return "Bilibili is open.", nil
		}
		if prompt == "prepare last month's report" {
			report := agenttask.StepRecorderFromContext(ctx)
			report(agenttask.ProgressStep("Found the records."))
			if provider == "openai" {
				for _, finding := range []string{"Sales rose.", "Costs fell."} {
					step := agenttask.ProgressStep(finding)
					step.Announce = true
					report(step)
				}
			}
			select {
			case <-finishReport:
			case <-ctx.Done():
				return "", ctx.Err()
			}
		}
		return "report ready", nil
	}))
	defer tasks.Close()
	if err := tasks.SetDeliveryQueue(q); err != nil {
		t.Fatal(err)
	}
	taskEvents := &lockedSemanticSink{}
	tasks.SetEventSink(taskEvents)
	signals := make(chan os.Signal, 1)
	done := make(chan error, 1)
	waitForDelivery := func() {
		t.Helper()
		timeout := time.After(2 * time.Second)
		for {
			changed := q.Subscribe()
			if len(q.ListPending()) == 0 {
				return
			}
			select {
			case <-changed:
			case <-timeout:
				t.Fatal("commentary was not settled without playback")
			}
		}
	}
	bridge := newRealtimeChatBridge()
	go func() {
		done <- runRealtimeSessionWithSink(cfg, signals, runtime, tasks, nil, nil, bridge)
		close(done)
	}()
	defer func() {
		signals <- os.Interrupt
		<-done
	}()
	var conn *websocket.Conn
	select {
	case conn = <-connected:
		defer conn.Close()
	case err := <-done:
		t.Fatalf("session ended: %v", err)
	case <-time.After(3 * time.Second):
		t.Fatalf("%s did not connect", provider)
	}
	send := func(action string, data map[string]any) {
		t.Helper()
		frame := map[string]any{"action": action, "data": data}
		if provider != "moss" {
			frame = data
			frame["type"] = action
		}
		if err := conn.WriteJSON(frame); err != nil {
			t.Fatal(err)
		}
	}
	next := func(want string) map[string]any {
		t.Helper()
		_ = conn.SetReadDeadline(time.Now().Add(4 * time.Second))
		for {
			kind, body, err := conn.ReadMessage()
			if err != nil {
				t.Fatalf("waiting for %s: %v", want, err)
			}
			if kind == websocket.BinaryMessage {
				continue
			}
			var frame map[string]any
			if err := json.Unmarshal(body, &frame); err != nil {
				t.Fatal(err)
			}
			action, _ := frame["action"].(string)
			if provider != "moss" {
				action, _ = frame["type"].(string)
			}
			if strings.HasPrefix(action, "playback.") || action == "session.input_audio.append" {
				continue
			}
			if action != want {
				t.Fatalf("expected %s, got %s", want, body)
			}
			return frame
		}
	}
	var completed, running any
	checkInstructions := func(session map[string]any) {
		t.Helper()
		descriptor, _ := realtimevoice.LookupProviderDescriptor(provider)
		instructions, _ := session["instructions"].(string)
		if !strings.HasPrefix(instructions, cfg.RealtimeInstructions(descriptor, false)) || !strings.Contains(instructions, "flight CA1234") || strings.Contains(instructions, "private_id") {
			t.Fatalf("%s did not receive localized instructions and a private outcome: %s", provider, instructions)
		}
		turns := instructions
		if provider == "openai" {
			turns = realtimeToolJSON(session["input"])
			if strings.Contains(turns, "CA1234") || strings.Contains(instructions, "previous question") {
				t.Fatal("GPT-Live mixed the reference and the delegation transcript")
			}
		}
		if !strings.Contains(turns, "previous question") || !strings.Contains(turns, "previous answer") {
			t.Fatalf("%s did not restore the previous exchange", provider)
		}
	}
	if provider != "moss" {
		setup, ready := "session.start", "session.started"
		if provider == "qwen" {
			setup, ready = "session.update", "session.updated"
			send("session.created", map[string]any{"session": map[string]string{"id": "initial"}})
		}
		start := next(setup)["session"].(map[string]any)
		checkInstructions(start)
		if start["tools"] != nil || start["delegation"].(map[string]any)["type"] != "client" {
			t.Fatalf("invalid Live setup: %v", start)
		}
		send(ready, map[string]any{"session": map[string]any{"id": "live", "delegation": start["delegation"]}})
	} else {
		completed, running = "completed", "in_progress"
		if got := next("attach_session")["delegation"].(map[string]any)["type"]; got != "client" {
			t.Fatalf("delegation = %v", got)
		}
		send("session_attached", map[string]any{"session_id": "test", "delegation": "client"})
		session := next("session.update")["session"].(map[string]any)
		if session["tools"] != nil {
			t.Fatal("Moss advertised foreground tools")
		}
		checkInstructions(session)
		send("session.updated", nil)
		next("mic_state")
	}
	accept := func(want string) {
		t.Helper()
		frame := next("session.commentary.append")
		eventID, _ := frame["event_id"].(string)
		if eventID == "" || len(eventID) > 256 || frame["content"] != want || frame["status"] != completed || frame["delegation_id"] != nil {
			t.Fatalf("unexpected commentary: %v", frame)
		}
	}
	// No append receipts or audio. The provider can be busy speaking and
	// still accept separate events without a local batching window.
	accept("另外提醒一下，设备存储空间不足。")
	if provider == "moss" {
		// A farewell transcript alone must not close the session.
		send("input.transcript.done", map[string]any{"text": "goodbye"})
		send("response.created", map[string]any{"run_id": "busy"})
	} else if provider == "openai" {
		send("session.output_transcript.delta", map[string]any{"delta": "Hello", "start_ms": 0, "end_ms": 100})
	}
	const full = "First sentence. Second sentence. Third sentence.\nSee [details](/share/report.txt)."
	tasks.PublishScheduledResult(q, agenttask.Task{ID: "one", Status: agenttask.StatusCompleted, Result: full})
	tasks.PublishScheduledResult(q, agenttask.Task{ID: "two", Status: agenttask.StatusCompleted, Result: "Second report."})
	accept(full)
	accept("Second report.")
	waitForDelivery()
	request := map[string]any{
		"delegation": map[string]string{"id": "report-id", "target": "client"},
	}
	var reportChat <-chan agent.RealtimeChatEvent
	if provider == "openai" {
		send("session.input_transcript.delta", map[string]any{"delta": "use last month", "start_ms": 200, "end_ms": 800})
		send("session.input_transcript.delta", map[string]any{"delta": "prepare report", "start_ms": 2000, "end_ms": 3000})
		request["offset_ms"] = 3100
	} else if provider == "qwen" {
		reportChat, err = bridge.Handle(t.Context(), agent.RealtimeChatRequest{RequestID: "local-turn", Message: "prepare report, use last month"})
		if err != nil {
			t.Fatal(err)
		}
		next("session.item.create")
		request = map[string]any{"event_id": "report", "delegation_id": "report-id", "summary": "prepare report",
			"context": map[string]any{"messages": []map[string]string{{"role": "user", "content": "use last month"}}}}
	} else {
		send("response.interrupted", map[string]any{"run_id": "busy"})
		request["objective"] = "prepare report"
		request["context"] = []map[string]string{{"role": "user", "content": "use last month"}}
	}
	send("session.delegation.created", request)
	send("session.delegation.created", request)
	progress := next("session.thinking.append")
	if progress["delegation_id"] != "report-id" || progress["status"] != running || progress["content"] != "Found the records." {
		t.Fatalf("unexpected progress: %v", progress)
	}
	if provider == "openai" {
		first, second := next("session.commentary.append"), next("session.commentary.append")
		if first["content"] != "Sales rose." || second["content"] != "Costs fell." ||
			first["delegation_id"] != "report-id" || second["delegation_id"] != "report-id" ||
			first["event_id"] == second["event_id"] {
			t.Fatalf("unexpected intermediate commentary: %v, %v", first, second)
		}
	}
	// The peer can observe the frame before the local write returns and
	// settles the milestone. No provider receipt or playback is required.
	waitForDelivery()
	send("session.thinking.appended", map[string]any{"client_event_id": progress["event_id"], "delegation_id": "report-id"})
	if outstanding := tasks.Outstanding(); len(outstanding) != 1 || outstanding[0].Kind != agenttask.KindBackground || outstanding[0].Prompt != "prepare last month's report" {
		t.Fatalf("unexpected delegated tasks: %+v", outstanding)
	}
	close(finishReport)
	frame := next("session.commentary.append")
	if frame["delegation_id"] != "report-id" || frame["content"] != "report ready" || frame["status"] != completed {
		t.Fatalf("unexpected delegation report: %v", frame)
	}
	waitForDelivery()
	if reportChat != nil {
		created := taskEvents.snapshot()[0]
		if created.TurnID != "local-turn" || created.ItemID != "report" || created.CallID != "report-id" {
			t.Fatalf("task lost local turn or provider identity: %+v", created.EventIdentity)
		}
		send("session.commentary.appended", map[string]any{"client_event_id": frame["event_id"]})
		send("session.output_transcript.delta", map[string]any{"delta": "The report is ready."})
		for event := range reportChat {
			if event.Type == agent.RealtimeChatEventError {
				t.Fatal(event.Error)
			}
		}
	}
	if provider == "moss" {
		// An unrecognized app name leaves the provider's objective in charge.
		send("input.transcript.done", map[string]any{"text": "你好，请打开比利比利。"})
		send("session.delegation.created", map[string]any{
			"delegation": map[string]string{"id": "launch-id", "target": "client"},
			"objective":  "Open Bilibili",
		})
		result := next("session.commentary.append")
		if result["delegation_id"] != "launch-id" || result["content"] != "Bilibili is open." {
			t.Fatalf("unexpected device result: %v", result)
		}
		waitForDelivery()
	}

	if provider == "moss" {
		// Providers with a confirmed transcript-done boundary can start a local
		// step before delegation. Its late echo must not launch a second task
		// or consume a genuine repeat.
		for i := range 2 {
			send("input.transcript.done", map[string]any{"text": "打开短信。"})
			accept("Messages is open.")
			waitForDelivery()
			if i == 0 {
				send("session.delegation.created", map[string]any{"delegation_id": "echo", "objective": "Open Messages"})
			}
		}
	} else {
		// Duplex providers have no confirmed transcript-done event: synthetic
		// quiet-timer flushes stay history/pairing-only until a provider
		// delegation arrives, which then runs through the zero-LLM local shortcut.
		send("session.input_transcript.delta", map[string]any{"delta": "打开", "start_ms": 4100, "end_ms": 4200})
		send("session.input_transcript.delta", map[string]any{"delta": "短信。", "start_ms": 4200, "end_ms": 4400})
		time.Sleep(1100 * time.Millisecond)
		if active := tasks.Active(); len(active) != 0 {
			t.Fatalf("synthetic duplex flush started a task without delegation: %+v", active)
		}
		switch provider {
		case "qwen":
			send("session.delegation.created", map[string]any{"event_id": "launch", "delegation_id": "launch-id", "summary": "在当前设备上打开短信。"})
		case "openai":
			send("session.delegation.created", map[string]any{"delegation": map[string]string{"id": "launch-id", "target": "client"}, "offset_ms": 4500})
		}
		result := next("session.commentary.append")
		if result["delegation_id"] != "launch-id" || result["content"] != "Messages is open." || result["status"] != completed {
			t.Fatalf("unexpected local delegation result: %v", result)
		}
		waitForDelivery()
	}

	// End by delegation alone, without a fixed phrase, tool call, or
	// commentary. Cover an idle session, a typed request without a reply,
	// and a session that may still be speaking.
	var typed <-chan agent.RealtimeChatEvent
	switch provider {
	case "moss":
		send("session.delegation.created", map[string]any{"delegation_id": "end", "objective": "wrap up our chat"})
	case "qwen":
		typed, err = bridge.Handle(t.Context(), agent.RealtimeChatRequest{RequestID: "finish", Message: "wrap up our chat"})
		if err != nil {
			t.Fatal(err)
		}
		next("session.item.create")
		send("session.delegation.created", map[string]any{"event_id": "finish", "delegation_id": "end", "summary": "wrap up our chat"})
	case "openai":
		send("session.input_transcript.delta", map[string]any{"delta": "wrap up our chat", "start_ms": 7000, "end_ms": 7500})
		send("session.delegation.created", map[string]any{"delegation": map[string]string{"id": "end", "target": "client"}, "offset_ms": 7600})
	}
	if provider != "moss" {
		next("session.close")
		send("session.closed", map[string]any{"reason": "close_requested"})
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(4 * time.Second):
		t.Fatal("delegated conversation end did not return to standby")
	}
	if typed != nil {
		if event := <-typed; event.Type != agent.RealtimeChatEventDone {
			t.Fatalf("silent session end failed the chat request: %+v", event)
		}
	}
}

type delegationTestSession struct {
	retired string
	failed  string
	message string
}

func (s *delegationTestSession) CancelDelegation(_ context.Context, id string) error {
	s.retired = id
	return nil
}

func (s *delegationTestSession) SendCommentary(_ context.Context, content, status, id string) ([]string, error) {
	s.message = content
	if status == "failed" {
		s.failed = id
	}
	return nil, nil
}

type voiceDispatchRunner chan agenttask.Task

func (started voiceDispatchRunner) Run(ctx context.Context, task agenttask.Task, _ string) (string, error) {
	select {
	case started <- task:
	case <-ctx.Done():
		return "", ctx.Err()
	}
	<-ctx.Done()
	return "", ctx.Err()
}

func TestRealtimeVoiceInputPairing(t *testing.T) {
	var d realtimeDelegations
	var wg sync.WaitGroup
	partial := realtimevoice.Event{Kind: realtimevoice.EventTranscriptDelta, Role: "user", TextSource: "audio", Text: "点搜索", AudioTurn: 2}
	d.observeInput(t.Context(), &wg, partial)
	partial.Text = "然后返回"
	d.observeInput(t.Context(), &wg, partial)
	old := realtimevoice.Event{Kind: realtimevoice.EventDelegationCreated, AudioTurn: 1, Delegation: &realtimevoice.Delegation{Objective: "点搜索"}}
	d.takeInput(&old)
	if old.Delegation.CallerText != "" {
		t.Fatal("old delegation consumed newer speech")
	}
	current := old
	current.AudioTurn = 2
	d.takeInput(&current)
	if current.Delegation.CallerText != "点搜索然后返回" || !current.Delegation.CallerPartial {
		t.Fatal("lost partial context")
	}
	partial.Kind, partial.Final, partial.Text = realtimevoice.EventTranscriptFinal, true, "点搜索和收藏"
	d.observeInput(t.Context(), &wg, partial)
	call := realtimevoice.Event{Kind: realtimevoice.EventDelegationCreated, CallID: "call", Delegation: &realtimevoice.Delegation{Objective: "Tap Search"}}
	d.takeInput(&call)
	if call.Delegation.CallerText != partial.Text || call.Delegation.CallerPartial {
		t.Fatal("missing final transcript on function delegation")
	}
	next := realtimevoice.Event{Kind: realtimevoice.EventDelegationCreated, Delegation: &realtimevoice.Delegation{Objective: "Tap Search"}}
	d.takeInput(&next)
	if next.Delegation.CallerText != "" {
		t.Fatal("a second delegation reused consumed speech")
	}
	// Supplements and cancellations must not discard new speech or its preview.
	partial.Kind, partial.Final, partial.Text, partial.AudioTurn = realtimevoice.EventTranscriptDelta, false, "点搜索", 3
	d.observeInput(t.Context(), &wg, partial)
	sup := realtimevoice.Event{Kind: realtimevoice.EventDelegationCreated, AudioTurn: 3, Delegation: &realtimevoice.Delegation{ID: "s", Supplement: true, Objective: "extra"}}
	d.takeInput(&sup)
	cancelEv := realtimevoice.Event{Kind: realtimevoice.EventDelegationCancel, AudioTurn: 3, Delegation: &realtimevoice.Delegation{ID: "s"}}
	d.takeInput(&cancelEv)
	fresh := realtimevoice.Event{Kind: realtimevoice.EventDelegationCreated, AudioTurn: 3, Delegation: &realtimevoice.Delegation{Objective: "Tap Search"}}
	d.takeInput(&fresh)
	if fresh.Delegation.CallerText != "点搜索" || !fresh.Delegation.CallerPartial {
		t.Fatalf("supplement or cancellation discarded new input: %+v", fresh.Delegation)
	}
	partial.Kind, partial.Final, partial.Text, partial.AudioTurn = realtimevoice.EventTranscriptDelta, false, strings.Repeat("字", 161), 4
	d.observeInput(t.Context(), &wg, partial)
	partial.Text = "点搜索"
	d.observeInput(t.Context(), &wg, partial)
	next.AudioTurn = 4
	d.takeInput(&next)
	if !next.Delegation.CallerTooLong || next.Delegation.CallerText != "" {
		t.Fatal("a suffix of a long request must not become a shortcut")
	}
}

func TestRealtimeTranscriptStepAdmission(t *testing.T) {
	cfg := agent.DefaultConfig()
	cfg.ConfigDir = t.TempDir()
	model := delegationTestModel{answer: func(string) string {
		t.Fatal("transcript matching called the helper")
		return ""
	}}
	tools := agent.NewBuiltinToolSetFromConfig(cfg, agent.ProxyConfig{})
	tools.RegisterEnterTextTool(model, cfg.DeviceTypeOrDefault)
	rt := agent.NewRuntimeWithDeps(cfg, model, nil, tools, agent.NewSkillIndex())
	defer rt.Close()
	tasks := agenttask.NewManager(staticTaskRunner{})
	tasks.Suspend()
	defer tasks.Close()
	d := newRealtimeDelegations(&delegationTestSession{}, realtimeVoiceToolExecutor{runtime: rt, tasks: tasks, clientDelegation: true})
	final := realtimevoice.Event{Kind: realtimevoice.EventTranscriptFinal, Role: "user", Final: true, TextSource: "audio", Text: "打开短信"}
	for _, text := range []string{"不要打开短信", "打开短信吗？", "用户要求打开短信", "打开短信或者微信", "打开短信然后搜索小王", "点一下发送", "结束对话"} {
		event := final
		event.Text = text
		d.startTranscriptStep(t.Context(), event)
	}
	for _, mutate := range []func(*realtimevoice.Event){
		func(e *realtimevoice.Event) { e.Kind, e.Final = realtimevoice.EventTranscriptDelta, false },
		func(e *realtimevoice.Event) { e.Role = "assistant" },
		func(e *realtimevoice.Event) { e.TextSource = "text" },
		func(e *realtimevoice.Event) { e.HistoryOnly = true },
		func(e *realtimevoice.Event) { e.SyntheticFinal = true },
	} {
		event := final
		mutate(&event)
		d.startTranscriptStep(t.Context(), event)
	}
	launch := realtimevoice.Event{Kind: realtimevoice.EventDelegationCreated, Delegation: &realtimevoice.Delegation{ID: "early", Objective: "Open Messages"}}
	// An unrelated ordinary delegation after a final does not reserve
	// the next utterance. The following request arrives before any ASR.
	if d.matchTranscriptStep(launch) != "" || d.voiceStep.command != "" {
		t.Fatal("a routed transcript reserved the next utterance")
	}
	launch.Delegation.ID = "before-asr"
	launch.Delegation.Objective = "Open Messages, verify the result and report back."
	if d.matchTranscriptStep(launch) != "" {
		t.Fatal("a delegation before ASR must use ordinary routing")
	}
	d.startTranscriptStep(t.Context(), final)
	if active := tasks.Active(); len(active) != 0 {
		t.Fatalf("unexpected action from an ineligible or already delegated transcript: %+v", active)
	}
	if _, err := tasks.CreateKind(agenttask.KindBackground, "time"); err != nil {
		t.Fatal(err)
	}
	final.AudioTurn = 2
	d.startTranscriptStep(t.Context(), final)
	active := tasks.Active()
	if len(active) != 2 || active[1].FirstStep == nil || active[1].FirstStep.Command != "device-cli open Messages" {
		t.Fatalf("repeated utterance did not start alongside background work: %+v", active)
	}
	launch.AudioTurn, launch.Delegation.ID = 2, "late"
	if d.matchTranscriptStep(launch) == "" || d.boundTaskID("late") != active[1].ID {
		t.Fatal("late delegation did not inherit the running task")
	}
	final.AudioTurn, final.Text = 3, "打开微信"
	d.startTranscriptStep(t.Context(), final)
	if gui := tasks.Active()[1]; gui.ID != active[1].ID || gui.GoalRevision != 1 || gui.FirstStep == nil {
		t.Fatal("new speech silently changed an occupied GUI task")
	}
	launch.Delegation.Supplement = true
	if d.matchTranscriptStep(launch) != "" {
		t.Fatal("a supplement must go through the router")
	}
	// A late echo of a submitted transcript step must still be deduplicated
	// even after speech-start clearing voiceStep and a later non-command final.
	if _, _, err := tasks.Cancel(active[1].ID); err != nil {
		t.Fatal(err)
	}
	back := realtimevoice.Event{Kind: realtimevoice.EventTranscriptFinal, Role: "user", Final: true, TextSource: "audio", Text: "返回", AudioTurn: 4, ItemID: "u-back"}
	d.startTranscriptStep(t.Context(), back)
	d.voiceStep = transcriptStep{} // simulates EventSpeechStarted
	d.startTranscriptStep(t.Context(), realtimevoice.Event{Kind: realtimevoice.EventTranscriptFinal, Role: "user", Final: true, TextSource: "audio", Text: "嗯", AudioTurn: 5, ItemID: "u-filler"})
	lateBack := realtimevoice.Event{Kind: realtimevoice.EventDelegationCreated, AudioTurn: 4, Delegation: &realtimevoice.Delegation{
		ID: "late-back", Objective: "在微信中返回上一页，以看到上一页界面为完成证据并报告结果。若无法确认已返回上一页，立即停止并报告未验证。",
	}}
	if d.matchTranscriptStep(lateBack) == "" {
		t.Fatal("late delegation echo was not recognized after a later utterance")
	}
}

// A confirmed command settles an in-flight delegation only when it matches the
// pending objective on the same turn. A contradicting late transcript revises
// the helper call with caller_caption instead of settling or dropping negation.
func TestRealtimeLateTranscriptSettlesRouting(t *testing.T) {
	for _, tc := range []struct {
		name, text  string
		settles     bool
		wantCaption bool
		turn        uint64
		mutate      func(*realtimeDelegations, *realtimevoice.Event)
	}{
		{name: "matching command", text: "返回上一页。", settles: true, turn: 1},
		{name: "different command does not hijack", text: "打开微信。", turn: 1, wantCaption: true},
		{name: "different command without AudioTurn does not hijack", text: "打开微信。", turn: 0},
		{name: "negated command revises helper with caption", text: "不要返回上一页。", turn: 1, wantCaption: true},
		{name: "negated command without AudioTurn revises helper with caption", text: "不要返回上一页。", turn: 0, wantCaption: true},
		{name: "another turn", text: "返回上一页。", turn: 1, mutate: func(_ *realtimeDelegations, e *realtimevoice.Event) { e.AudioTurn = 2 }},
		{name: "unconfirmed text", text: "返回上一页。", turn: 1, mutate: func(_ *realtimeDelegations, e *realtimevoice.Event) { e.SyntheticFinal = true }},
		{name: "new speech", text: "返回上一页。", turn: 1, mutate: func(d *realtimeDelegations, _ *realtimevoice.Event) { d.speechStarted() }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			release := make(chan struct{})
			unblock := sync.OnceFunc(func() { close(release) })
			var mu sync.Mutex
			var lastInput string
			model := heldTestModel{release: release, delegationTestModel: delegationTestModel{answer: func(in string) string {
				mu.Lock()
				lastInput = in
				mu.Unlock()
				if strings.Contains(in, "不要返回上一页") {
					return `{"actions":[]}`
				}
				return `{"actions":[{"action":"create","kind":"gui","task":"routed"}]}`
			}}}
			cfg := agent.DefaultConfig()
			cfg.ConfigDir = t.TempDir()
			tools := agent.NewBuiltinToolSetFromConfig(cfg, agent.ProxyConfig{})
			tools.RegisterEnterTextTool(model, cfg.DeviceTypeOrDefault)
			rt := agent.NewRuntimeWithDeps(cfg, model, nil, tools, agent.NewSkillIndex())
			defer rt.Close()
			tasks := agenttask.NewManager(staticTaskRunner{})
			tasks.Suspend()
			defer tasks.Close()
			d := newRealtimeDelegations(&delegationTestSession{}, realtimeVoiceToolExecutor{runtime: rt, tasks: tasks, clientDelegation: true})
			var wg sync.WaitGroup
			defer wg.Wait()
			defer unblock()
			d.enqueue(t.Context(), &wg, realtimevoice.Event{Kind: realtimevoice.EventDelegationCreated, AudioTurn: tc.turn,
				Delegation: &realtimevoice.Delegation{ID: "back", Objective: "在当前页面执行返回操作，完成后说明情况"}})
			final := realtimevoice.Event{Kind: realtimevoice.EventTranscriptFinal, Role: "user", Final: true, TextSource: "audio", Text: tc.text, AudioTurn: tc.turn, ItemID: "u"}
			if tc.mutate != nil {
				tc.mutate(&d, &final)
			}
			d.startTranscriptStep(t.Context(), final)
			if !tc.settles {
				unblock()
			}
			for len(d.pending) > 0 {
				var result *delegationResult
				select {
				case result = <-d.results:
				case <-time.After(3 * time.Second):
					t.Fatal("routing did not settle")
				}
				if _, _, err := d.apply(&wg, result); err != nil {
					t.Fatal(err)
				}
			}
			active := tasks.Active()
			if tc.wantCaption {
				mu.Lock()
				got := lastInput
				mu.Unlock()
				if !strings.Contains(got, tc.text) {
					t.Fatalf("revised helper did not receive late transcript %q: %s", tc.text, got)
				}
				if strings.Contains(tc.text, "不要") && len(active) != 0 {
					t.Fatalf("negated late transcript still started task: %+v", active)
				}
				return
			}
			if len(active) != 1 || d.boundTaskID("back") != active[0].ID {
				t.Fatalf("expected one task for the delegation: %+v", active)
			}
			if step := active[0].FirstStep; tc.settles != (step != nil && step.Command == "device-cli back") || tc.settles == (active[0].Prompt == "routed") {
				t.Fatalf("settles=%t, got %+v", tc.settles, active[0])
			}
		})
	}
}

func TestRealtimeLateTranscriptRevisionTimingAndIsolation(t *testing.T) {
	for _, tc := range []struct {
		label, summary, caption  string
		turn                     uint64
		resultReady, freshCommit bool
	}{
		{"inflight_same_turn", "在当前页面执行返回操作，完成后说明情况", "不要返回上一页", 1, false, false},
		{"ready_same_turn", "在当前页面执行返回操作，完成后说明情况", "不要返回上一页", 1, true, false},
		{"ready_local", "打开微信", "不要打开微信", 1, true, false},
		{"no_id_negative_tap", "点搜索", "不要点搜索", 0, false, false},
		{"no_id_different_tap", "点搜索", "点通讯录", 0, false, false},
		{"new_utterance", "打开支付宝并进入账单", "不要打开微信", 0, false, true},
	} {
		t.Run(tc.label, func(t *testing.T) {
			release := make(chan struct{})
			unblock := sync.OnceFunc(func() { close(release) })
			model := heldTestModel{release: release, delegationTestModel: delegationTestModel{answer: func(input string) string {
				if strings.Contains(input, tc.caption) {
					return `{"actions":[]}`
				}
				return `{"actions":[{"action":"create","kind":"gui","task":"original from summary"}]}`
			}}}
			cfg := agent.DefaultConfig()
			cfg.ConfigDir = t.TempDir()
			tools := agent.NewBuiltinToolSetFromConfig(cfg, agent.ProxyConfig{})
			tools.RegisterEnterTextTool(model, cfg.DeviceTypeOrDefault)
			rt := agent.NewRuntimeWithDeps(cfg, model, nil, tools, agent.NewSkillIndex())
			defer rt.Close()
			tasks := agenttask.NewManager(staticTaskRunner{})
			tasks.Suspend()
			defer tasks.Close()
			d := newRealtimeDelegations(&delegationTestSession{}, realtimeVoiceToolExecutor{runtime: rt, tasks: tasks, clientDelegation: true})
			var wg sync.WaitGroup
			defer wg.Wait()
			defer unblock()
			d.noteInputCommitted("a")
			d.responseStarted()
			d.enqueue(t.Context(), &wg, realtimevoice.Event{Kind: realtimevoice.EventDelegationCreated, AudioTurn: tc.turn, Delegation: &realtimevoice.Delegation{ID: "d1", Objective: tc.summary}})
			if tc.resultReady {
				unblock()
				wg.Wait()
				if len(d.results) != 1 {
					t.Fatal("expected queued result before late transcript")
				}
			}
			item := "a"
			if tc.freshCommit {
				item = "b"
				d.noteInputCommitted(item)
			}
			e := realtimevoice.Event{Kind: realtimevoice.EventTranscriptFinal, Final: true, Role: "user", TextSource: "audio", ItemID: item, AudioTurn: tc.turn, Text: tc.caption}
			d.observeInput(t.Context(), &wg, e)
			d.startTranscriptStep(t.Context(), e)
			unblock()
			for len(d.pending) > 0 {
				var result *delegationResult
				select {
				case result = <-d.results:
				case <-time.After(3 * time.Second):
					t.Fatal("routing did not settle")
				}
				if _, _, err := d.apply(&wg, result); err != nil {
					t.Fatal(err)
				}
			}
			if tc.freshCommit {
				if d.input.text != tc.caption {
					t.Fatalf("new item caption was consumed by previous delegation: %q", d.input.text)
				}
				d.enqueue(t.Context(), &wg, realtimevoice.Event{Kind: realtimevoice.EventDelegationCreated, Delegation: &realtimevoice.Delegation{ID: "d2", Objective: "打开微信"}})
				for len(d.pending) > 0 {
					next := <-d.results
					if _, _, err := d.apply(&wg, next); err != nil {
						t.Fatal(err)
					}
				}
				for _, task := range tasks.Active() {
					if task.FirstStep != nil {
						t.Fatalf("unexpected launch despite negation: %s", task.FirstStep.Command)
					}
				}
				return
			}
			if active := tasks.Active(); len(active) > 0 {
				t.Fatalf("stale dispatch for %q after %q: goal=%q firstStep=%v", tc.summary, tc.caption, active[0].Prompt, active[0].FirstStep)
			}
		})
	}
}

type heldTestModel struct {
	delegationTestModel
	release <-chan struct{}
}

func (m heldTestModel) GenerateContent(ctx context.Context, input []llms.MessageContent, opts ...llms.CallOption) (*llms.ContentResponse, error) {
	select {
	case <-m.release:
		return m.delegationTestModel.GenerateContent(ctx, input, opts...)
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func TestRealtimePhoneStepDuringBackgroundLookup(t *testing.T) {
	for _, tc := range []struct{ objective, caption, route, command string }{
		{"在当前设备上打开微信。", "打开微信。", "local", "device-cli open WeChat"},
		{"Could you open WeChat please", "", "helper_step", "device-cli open WeChat"},
		{"切换到支付宝首页", "然后切到支付宝首首页。", "helper", ""},
	} {
		t.Run(tc.route, func(t *testing.T) {
			started := make(voiceDispatchRunner)
			tasks := agenttask.NewManager(started)
			defer tasks.Close()
			next := func() agenttask.Task {
				t.Helper()
				select {
				case task := <-started:
					return task
				case <-time.After(3 * time.Second):
					t.Fatal("task did not start alongside the lookup")
					return agenttask.Task{}
				}
			}
			bg, err := tasks.CreateKind(agenttask.KindBackground, "查询广州天气")
			if err != nil || next().ID != bg.ID {
				t.Fatalf("start lookup: %v", err)
			}
			model := delegationTestModel{answer: func(input string) string {
				if tc.route == "local" || !strings.Contains(input, bg.ID) {
					t.Error("unexpected helper call or missing lookup context")
				}
				if tc.route == "helper" {
					return `{"actions":[{"action":"create","kind":"gui","task":"天气查询完成后，打开手机上的支付宝应用首页；先定位并查询天气。"}]}`
				}
				return `{"actions":[{"action":"create","kind":"gui","task":"open WeChat","operation":{"type":"open_app","app":"WeChat"}}]}`
			}}
			cfg := agent.DefaultConfig()
			cfg.ConfigDir = t.TempDir()
			tools := agent.NewBuiltinToolSetFromConfig(cfg, agent.ProxyConfig{})
			tools.RegisterEnterTextTool(model, cfg.DeviceTypeOrDefault)
			rt := agent.NewRuntimeWithDeps(cfg, model, nil, tools, agent.NewSkillIndex())
			defer rt.Close()
			d := newRealtimeDelegations(&delegationTestSession{}, realtimeVoiceToolExecutor{runtime: rt, tasks: tasks, clientDelegation: true})
			var wg sync.WaitGroup
			defer wg.Wait()
			d.enqueue(t.Context(), &wg, realtimevoice.Event{Kind: realtimevoice.EventDelegationCreated,
				Delegation: &realtimevoice.Delegation{ID: "launch", Objective: tc.objective, CallerText: tc.caption,
					Context: []realtimevoice.DelegationMessage{{Role: "user", Content: "看一下广州今天的天气。"}}}})
			result := <-d.results
			if _, _, err := d.apply(&wg, result); err != nil || result.route() != tc.route {
				t.Fatalf("route=%s, want %s, err=%v", result.route(), tc.route, err)
			}
			gui := next()
			if tc.command == "" {
				if gui.FirstStep != nil || !strings.Contains(gui.Prompt, "支付宝") || !strings.Contains(gui.Prompt, "首页") ||
					strings.Contains(gui.Prompt, "天气") || strings.Contains(gui.Prompt, "定位") {
					t.Fatalf("new GUI worker inherited an unrelated lookup or lost the home tab: %+v", gui)
				}
			} else if gui.FirstStep == nil || gui.FirstStep.Command != tc.command {
				t.Fatalf("launch lost at dispatch: %+v", gui)
			}
			if active := tasks.Updatable(); len(active) != 2 || d.boundTaskID("launch") != gui.ID || gui.Kind != agenttask.KindGUI {
				t.Fatalf("launch displaced the lookup: %+v", active)
			}
		})
	}
}

func TestRealtimeDelegationUpdateAfterGUICompletion(t *testing.T) {
	for _, tc := range []struct {
		name, objective, caption    string
		supplement, partial, cancel bool
		busy, wantStep              bool
	}{
		{name: "back", objective: "返回上一页", wantStep: true},
		{name: "confirmed back", objective: "go back", caption: "返回上一页。", wantStep: true},
		{name: "correction", objective: "改成第二个"},
		{name: "conflicting caption", objective: "返回上一页", caption: "不要返回上一页"},
		{name: "partial caption", objective: "返回上一页", caption: "返回", partial: true},
		{name: "supplement", objective: "返回上一页", supplement: true},
		{name: "cancelled target", objective: "返回上一页", cancel: true},
		{name: "another GUI started", objective: "返回上一页", busy: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			release := make(chan struct{})
			tasks := agenttask.NewManager(fnTaskRunner(func(ctx context.Context, _ agenttask.Task, _ string) (string, error) {
				select {
				case <-release:
					return "opened", nil
				case <-ctx.Done():
					return "", ctx.Err()
				}
			}))
			defer tasks.Close()
			old, err := tasks.Create("open Control Center")
			if err != nil {
				t.Fatal(err)
			}
			calls := 0
			model := delegationTestModel{answer: func(string) string {
				calls++
				return `{"actions":[{"action":"update","task_id":"` + old.ID + `","task":"revised old goal"}]}`
			}}
			cfg := agent.DefaultConfig()
			cfg.ConfigDir = t.TempDir()
			tools := agent.NewBuiltinToolSetFromConfig(cfg, agent.ProxyConfig{})
			tools.RegisterEnterTextTool(model, cfg.DeviceTypeOrDefault)
			rt := agent.NewRuntimeWithDeps(cfg, model, nil, tools, agent.NewSkillIndex())
			defer rt.Close()
			d := newRealtimeDelegations(&delegationTestSession{}, realtimeVoiceToolExecutor{runtime: rt, tasks: tasks})
			var wg sync.WaitGroup
			defer wg.Wait()
			d.enqueue(ctx, &wg, realtimevoice.Event{Kind: realtimevoice.EventDelegationCreated, CallID: "next",
				Delegation: &realtimevoice.Delegation{ID: "next", Objective: tc.objective, CallerText: tc.caption, CallerPartial: tc.partial, Supplement: tc.supplement}})
			result := <-d.results
			// Finish the target between routing and dispatch, then hold new work for inspection.
			status := agenttask.StatusCompleted
			if tc.cancel {
				if _, _, err := tasks.Cancel(old.ID); err != nil {
					t.Fatal(err)
				}
				status = agenttask.StatusCancelled
			}
			close(release)
			if done, err := tasks.Wait(ctx, old.ID); err != nil || done.Status != status {
				t.Fatalf("previous task: %+v, %v", done, err)
			}
			tasks.Suspend()
			if tc.busy {
				if _, err := tasks.Create("other work"); err != nil {
					t.Fatal(err)
				}
			}
			_, receipt, err := d.apply(&wg, result)
			if err != nil || receipt == nil || calls != 1 {
				t.Fatalf("receipt=%+v err=%v helper calls=%d", receipt, err, calls)
			}
			active := tasks.Active()
			if !tc.wantStep {
				if !receipt.isError {
					t.Fatalf("unexpected recovery: %+v", receipt)
				}
				if tc.busy {
					if len(active) != 1 || active[0].Prompt != "other work" || active[0].GoalRevision != 1 {
						t.Fatalf("changed concurrent work: %+v", active)
					}
				} else if len(active) != 0 {
					t.Fatalf("unexpected work: %+v", active)
				}
				return
			}
			if result.route() != "local" || result.actions[0].HelperCalls != 1 || !result.actions[0].EndsSoon(result.candidates) {
				t.Fatalf("lost single-step receipt or helper count: %+v", result)
			}
			if receipt.isError || receipt.created == nil || len(active) != 1 || active[0].ID != receipt.created.ID ||
				active[0].FirstStep == nil || active[0].FirstStep.Command != "device-cli back" ||
				active[0].Cause.CallID != "next" || strings.Contains(active[0].Prompt, "revised old goal") {
				t.Fatalf("expected a new local back step: %+v, %+v", receipt, active)
			}
		})
	}
}

func TestRealtimeDelegationFollowUpWhileGUIRunning(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	started := make(chan struct{})
	release := make(chan struct{})
	tasks := agenttask.NewManager(userAgentRunnerFunc(func(ctx context.Context, prompt string) (string, error) {
		if prompt != "check alarms" {
			t.Error("follow-up started a separate run")
			return "", errors.New("unexpected run")
		}
		interrupt := agenttask.SteerInterruptFromContext(ctx)()
		close(started)
		select {
		case <-interrupt:
		case <-ctx.Done():
			return "", ctx.Err()
		}
		select {
		case <-release:
		case <-ctx.Done():
			return "", ctx.Err()
		}
		steer, ok := agenttask.SteerProviderFromContext(ctx)(ctx)
		if !ok || !strings.Contains(steer.Content, "check alarms") || !strings.Contains(steer.Content, "open Bilibili") {
			return "", errors.New("incomplete GUI steer")
		}
		agenttask.SteerAcknowledgerFromContext(ctx)(steer)
		return "both done", nil
	}))
	defer tasks.Close()
	cfg := agent.DefaultConfig()
	cfg.ConfigDir = t.TempDir()
	cfg.Locale = "zh-CN"
	model := delegationTestModel{answer: func(input string) string {
		var state struct {
			Request    realtimevoice.Delegation    `json:"request"`
			Candidates []agent.DelegationCandidate `json:"candidates"`
		}
		if err := json.Unmarshal([]byte(input), &state); err != nil {
			t.Error(err)
			return ""
		}
		switch state.Request.Objective {
		case "check alarms":
			return `{"actions":[{"action":"create","task":"check alarms"}]}`
		case "repeat":
			return `{"actions":[]}`
		case "private request":
			return `private malformed reply`
		case "after that open Bilibili":
			if len(state.Candidates) != 1 || state.Candidates[0].Status != agenttask.StatusRunning || state.Candidates[0].DelegationID != "alarm" {
				t.Error("lost running alarm task before follow-up")
			}
			return `{"actions":[{"action":"create","kind":"gui","task":"open Bilibili"}]}`
		}
		return `{"actions":[{"action":"private invalid action"}]}`
	}}
	runtime := agent.NewRuntimeWithDeps(cfg, model, nil, nil, agent.NewSkillIndex())
	defer runtime.Close()
	session := &delegationTestSession{}
	d := newRealtimeDelegations(session, realtimeVoiceToolExecutor{runtime: runtime, tasks: tasks, clientDelegation: true})
	var wg sync.WaitGroup
	defer wg.Wait()
	var logs strings.Builder
	restore := sync.OnceFunc(logging.SetOutput(&logs))
	defer restore()
	route := func(kind realtimevoice.EventKind, id, goal string, supplement bool) {
		t.Helper()
		d.enqueue(ctx, &wg, realtimevoice.Event{Kind: kind, Delegation: &realtimevoice.Delegation{ID: id, Objective: goal, Supplement: supplement}})
		select {
		case result := <-d.results:
			if end, receipt, err := d.apply(&wg, result); end || receipt != nil || err != nil {
				t.Fatalf("unexpected Live outcome: %t, %+v, %v", end, receipt, err)
			}
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	}
	route(realtimevoice.EventDelegationCreated, "alarm", "check alarms", false)
	select {
	case <-started:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	alarm := d.boundTaskID("alarm")
	route(realtimevoice.EventDelegationCreated, "alarm", "repeat", true)
	route(realtimevoice.EventDelegationCancel, "alarm", "repeat", false)
	if session.message != "" || session.retired != "" || d.closed["alarm"] || d.boundTaskID("alarm") != alarm {
		t.Fatal("a no-op announced or retired the running task")
	}
	route(realtimevoice.EventDelegationCreated, "invalid", "bad plan", false)
	route(realtimevoice.EventDelegationCreated, "failed", "private request", false)
	if session.failed != "failed" || !strings.Contains(session.message, "没能提交") || strings.Contains(session.message, "private") {
		t.Fatalf("expected a submission failure, got %q", session.message)
	}
	route(realtimevoice.EventDelegationCreated, "next", "after that open Bilibili", false)
	active := tasks.Active()
	if len(active) != 1 || active[0].ID != alarm || active[0].GoalRevision != 2 || active[0].Status != agenttask.StatusRunning ||
		!strings.HasPrefix(active[0].Prompt, "check alarms") || !strings.HasSuffix(active[0].Prompt, "open Bilibili") ||
		d.boundTaskID("next") != alarm || session.retired != "alarm" {
		t.Fatalf("follow-up did not extend the running GUI task: %+v", active)
	}
	close(release)
	if done, err := tasks.Wait(ctx, alarm); err != nil || done.Status != agenttask.StatusCompleted || done.Result != "both done" {
		t.Fatalf("follow-up did not finish: %+v, %v", done, err)
	}
	restore()
	got := logs.String()
	if !strings.Contains(got, "outcome=noop") || !strings.Contains(got, "reason=malformed_json") ||
		!strings.Contains(got, "reason=invalid_plan") || !strings.Contains(got, "actions=create") || !strings.Contains(got, "reason=gui_append") ||
		strings.Contains(got, "private") || strings.Contains(got, "Bilibili") || strings.Contains(got, "check alarms") {
		t.Fatalf("missing routing diagnostics or leaked private content: %s", got)
	}
}

func TestUserAgentMossRoutesCorrectionsAndCancellationInOrder(t *testing.T) {
	tasks := agenttask.NewManager(staticTaskRunner{})
	defer tasks.Close()
	tasks.Suspend() // Keep both goals queued while decisions are made.
	other, err := tasks.CreateKind(agenttask.KindBackground, "look up restaurant hours")
	if err != nil {
		t.Fatal(err)
	}
	model := delegationTestModel{answer: func(input string) string {
		var state struct {
			Request    realtimevoice.Delegation    `json:"request"`
			Candidates []agent.DelegationCandidate `json:"candidates"`
		}
		if err := json.Unmarshal([]byte(input), &state); err != nil {
			t.Error(err)
			return ""
		}
		switch state.Request.Objective {
		case "finish our conversation":
			return `{"actions":[{"action":"end_conversation"}]}`
		case "send the note":
			return `{"actions":[{"action":"create","task":"send the note"}]}`
		case "wrong action":
			return `{"actions":[{"action":"cancel","task_id":"` + other.ID + `"},{"action":"end_conversation"}]}`
		case "replace the lookup with a weather check":
			return `{"actions":[{"action":"cancel","task_id":"` + other.ID + `"},{"action":"create","kind":"background","task":"check the weather"}]}`
		case "cancel both":
			if len(state.Candidates) == 2 {
				return `{"actions":[{"action":"cancel","task_id":"` + state.Candidates[0].ID + `"},{"action":"cancel","task_id":"` + state.Candidates[1].ID + `"}]}`
			}
		case "routing failure":
			return `invalid JSON`
		}
		for _, candidate := range state.Candidates {
			if candidate.Goal == "send the note" && state.Request.Objective == "to Alex" {
				return `{"actions":[{"action":"update","task_id":"` + candidate.ID + `","task":"send the note to Alex"}]}`
			}
			if candidate.Goal == "send the note to Alex" && state.Request.Supplement {
				return `{"actions":[{"action":"update","task_id":"` + candidate.ID + `","task":"send the note to Alex tomorrow"}]}`
			}
			if candidate.DelegationID == state.Request.ID && candidate.Goal == "send the note to Alex tomorrow" {
				return `{"actions":[{"action":"cancel","task_id":"` + candidate.ID + `"}]}`
			}
		}
		t.Errorf("no matching candidate: %s", input)
		return ""
	}}
	cfg := agent.DefaultConfig()
	cfg.ConfigDir = t.TempDir()
	runtime := agent.NewRuntimeWithDeps(cfg, model, nil, nil, agent.NewSkillIndex())
	defer runtime.Close()
	session := &delegationTestSession{}
	d := newRealtimeDelegations(session, realtimeVoiceToolExecutor{runtime: runtime, tasks: tasks, clientDelegation: true})
	var wg sync.WaitGroup
	defer wg.Wait()
	ctx := t.Context()
	enqueue := func(kind realtimevoice.EventKind, id, goal string) {
		d.enqueue(ctx, &wg, realtimevoice.Event{Kind: kind, Delegation: &realtimevoice.Delegation{ID: id, Objective: goal}})
	}
	apply := func() bool {
		t.Helper()
		select {
		case result := <-d.results:
			end, receipt, err := d.apply(&wg, result)
			if receipt != nil {
				t.Fatal("native delegation returned a function response")
			}
			if err != nil {
				t.Fatal(err)
			}
			return end
		case <-time.After(time.Second):
			t.Fatal("no delegation decision")
			return false
		}
	}
	enqueue(realtimevoice.EventDelegationCreated, "original", "send the note")
	enqueue(realtimevoice.EventDelegationCreated, "revision", "to Alex")
	apply()
	original := tasks.Active()[1]
	apply()
	revised, _ := tasks.Query(original.ID)
	if revised.Prompt != "send the note to Alex" || session.retired != "original" || d.byTask[original.ID] != "revision" {
		t.Fatalf("revision did not replace the original goal: %+v", revised)
	}
	d.enqueue(ctx, &wg, realtimevoice.Event{Kind: realtimevoice.EventDelegationCreated,
		Delegation: &realtimevoice.Delegation{ID: "revision", Supplement: true, Objective: "tomorrow"}})
	apply()
	revised, _ = tasks.Query(original.ID)
	if revised.Prompt != "send the note to Alex tomorrow" || d.closed["revision"] || session.retired != "original" {
		t.Fatalf("supplement did not preserve the delegation binding: %+v", revised)
	}
	enqueue(realtimevoice.EventDelegationCancel, "original", "")
	enqueue(realtimevoice.EventDelegationCreated, "bad", "wrong action")
	apply()
	if session.failed != "bad" || len(tasks.Active()) != 2 {
		t.Fatal("a superseded cancellation or invalid model action changed work")
	}
	enqueue(realtimevoice.EventDelegationCancel, "revision", "routing failure")
	enqueue(realtimevoice.EventDelegationCancel, "revision", "")
	apply()
	if len(d.pending) != 0 || len(tasks.Active()) != 2 || d.boundTaskID("revision") != original.ID {
		t.Fatal("failed cancellation lost its binding or queued a duplicate")
	}
	enqueue(realtimevoice.EventDelegationCancel, "revision", "")
	apply()
	enqueue(realtimevoice.EventDelegationCancel, "revision", "")
	if len(d.pending) != 0 || session.retired != "original" {
		t.Fatal("successful cancellation was retried or echoed to the provider")
	}
	if active := tasks.Active(); len(active) != 1 || active[0].ID != other.ID {
		t.Fatalf("wrong cancellation target: %+v", active)
	}
	enqueue(realtimevoice.EventDelegationCreated, "withdrawn", "send the note")
	enqueue(realtimevoice.EventDelegationCancel, "withdrawn", "")
	apply()
	if len(tasks.Active()) != 1 {
		t.Fatal("a late model answer started withdrawn work")
	}
	enqueue(realtimevoice.EventDelegationCreated, "withdrawn-end", "finish our conversation")
	enqueue(realtimevoice.EventDelegationCancel, "withdrawn-end", "")
	if apply() {
		t.Fatal("a withdrawn request ended the session")
	}
	enqueue(realtimevoice.EventDelegationCreated, "old-end", "finish our conversation")
	enqueue(realtimevoice.EventDelegationCreated, "end", "finish our conversation")
	if apply() {
		t.Fatal("a stale close overtook a newer request")
	}
	if !apply() || len(tasks.Active()) != 1 || tasks.Active()[0].ID != other.ID {
		t.Fatal("ending the conversation should leave existing work alone")
	}
	d.byTask[other.ID] = "lookup"
	d.seen["lookup"] = true
	enqueue(realtimevoice.EventDelegationCreated, "weather", "replace the lookup with a weather check")
	apply()
	if active := tasks.Active(); len(active) != 1 || active[0].Prompt != "check the weather" || d.boundTaskID("weather") != active[0].ID ||
		session.retired != "lookup" || !d.closed["lookup"] {
		t.Fatalf("replacement failed to transfer result ownership: %+v", active)
	}
	enqueue(realtimevoice.EventDelegationCancel, "lookup", "")
	cancelled, _ := tasks.Query(other.ID)
	if _, err := d.report(ctx, cancelled, "en"); err != nil || d.closed["weather"] || len(d.pending) != 0 {
		t.Fatalf("late cancellation affected the replacement: %v", err)
	}
	enqueue(realtimevoice.EventDelegationCreated, "note", "send the note")
	enqueue(realtimevoice.EventDelegationCreated, "both", "cancel both")
	apply()
	apply()
	if len(tasks.Active()) != 0 || len(d.byTask) != 0 || !d.closed["weather"] || !d.closed["note"] || !d.closed["both"] {
		t.Fatalf("batch cancellation left active work or bindings: %+v, %+v", tasks.Active(), d.byTask)
	}
}

func TestRealtimeTargetedDelegationOperations(t *testing.T) {
	tasks := agenttask.NewManager(staticTaskRunner{})
	defer tasks.Close()
	tasks.Suspend()
	original, err := tasks.Create("open Maps")
	if err != nil {
		t.Fatal(err)
	}
	other, err := tasks.Create("unrelated goal")
	if err != nil {
		t.Fatal(err)
	}
	model := delegationTestModel{answer: func(string) string {
		return `{"actions":[{"action":"update","task_id":"` + original.ID + `","task":"open Settings"}]}`
	}}
	cfg := agent.DefaultConfig()
	cfg.ConfigDir = t.TempDir()
	rt := agent.NewRuntimeWithDeps(cfg, model, nil, nil, agent.NewSkillIndex())
	defer rt.Close()
	session := &liveCommentarySession{pushes: make(chan string, 8)}
	d := newRealtimeDelegations(session, realtimeVoiceToolExecutor{tasks: tasks, runtime: rt})
	d.byTask[original.ID], d.seen["a"] = "a", true
	ctx := t.Context()
	var wg sync.WaitGroup
	defer wg.Wait()
	correct := func(id, target string) {
		d.enqueue(ctx, &wg, realtimevoice.Event{Kind: realtimevoice.EventDelegationCreated,
			Delegation: &realtimevoice.Delegation{ID: id, TargetID: target, Objective: "open Settings"}})
	}
	checkReply := func(err error, want string) {
		t.Helper()
		if err != nil || len(session.pushes) != 1 {
			t.Fatalf("expected one reply, got %d, err=%v", len(session.pushes), err)
		}
		if got := <-session.pushes; got != want {
			t.Fatalf("got %s, want %s", got, want)
		}
	}
	correct("b", "a")
	result := <-d.results
	if _, _, err := d.apply(&wg, result); err != nil || d.boundTaskID("b") != original.ID || d.boundTaskID("a") != "" {
		t.Fatalf("correction did not take over the original task: %v, %v", d.byTask, err)
	}
	checkReply(d.replyToQuery(ctx, &realtimevoice.Delegation{ID: "get", TargetIDs: []string{}}),
		`completed:get:{"a":"closed","b":"queued"}`)

	// Withdraw both the in-flight correction and its queued successor.
	// Even a decision already returned by the helper must be discarded.
	correct("c", "b")
	correct("d", "c")
	result = <-d.results
	checkReply(d.stopTargets(ctx, &wg, &realtimevoice.Delegation{ID: "stop", TargetIDs: []string{"d", "b", "missing"}}),
		`failed:stop:{"b":"cancelled","d":"cancelled","missing":"no active task"}`)
	if _, _, err := d.apply(&wg, result); err != nil || len(d.pending) != 0 {
		t.Fatalf("withdrawn work still pending: %v", err)
	}
	stopped, _ := tasks.Query(original.ID)
	if _, err := d.report(ctx, stopped, "en"); err != nil || len(session.pushes) != 0 {
		t.Fatalf("unexpected second cancellation reply: %v", err)
	}
	checkReply(d.replyToQuery(ctx, &realtimevoice.Delegation{ID: "status", TargetIDs: []string{"b", "d"}}),
		`completed:status:{"b":"cancelled","d":"cancelled"}`)
	if active := tasks.Active(); len(active) != 1 || active[0].ID != other.ID || active[0].Prompt != other.Prompt {
		t.Fatalf("changed unrelated work: %+v", active)
	}
}

func TestRealtimeQueryAfterTaskEviction(t *testing.T) {
	// Only the handoff remains in the queue after delivery and task eviction.
	q, err := eventqueue.Open("")
	if err != nil {
		t.Fatal(err)
	}
	task := agenttask.Task{
		ID: "original", Status: agenttask.StatusCompleted,
		Takeover: &agenttask.Takeover{Type: agenttask.TakeoverApproval, Instruction: "Approve?"},
	}
	payload, err := json.Marshal(agenttask.FinishedEvent{Task: task})
	if err != nil {
		t.Fatal(err)
	}
	if err := q.Publish(eventqueue.Event{
		ID: agenttask.TakeoverEventID(task.ID), Kind: agenttask.EventTakeover, Version: 1, Payload: payload,
	}); err != nil {
		t.Fatal(err)
	}
	tasks := agenttask.NewManager(staticTaskRunner{})
	defer tasks.Close()
	if err := tasks.SetDeliveryQueue(q); err != nil {
		t.Fatal(err)
	}
	session := &delegationTestSession{}
	d := newRealtimeDelegations(session, realtimeVoiceToolExecutor{tasks: tasks})
	d.byTask[task.ID], d.seen["a"] = "a", true
	if _, err := d.report(t.Context(), task, "en"); err != nil {
		t.Fatal(err)
	}
	check := func(targets []string, want string) {
		t.Helper()
		if err := d.replyToQuery(t.Context(), &realtimevoice.Delegation{ID: "get", TargetIDs: targets}); err != nil || session.message != want {
			t.Fatalf("query %v = %s, %v, want %s", targets, session.message, err, want)
		}
	}
	check([]string{"a"}, `{"a":"waiting_for_user: Approve?"}`)
	check([]string{"other"}, `{"other":"unknown"}`)
	check([]string{}, `{"a":"waiting_for_user: Approve?"}`)
	if _, err := tasks.ResolveTakeover(task.ID, agenttask.TakeoverReject, nil); err != nil {
		t.Fatal(err)
	}
	check([]string{}, `{"a":"completed"}`)
}

func TestRealtimeTargetedStopWaitsForConfirmation(t *testing.T) {
	for _, mode := range []string{"running", "timeout", "queued retry"} {
		synctest.Test(t, func(t *testing.T) {
			started, release := make(chan struct{}), make(chan struct{})
			tasks := agenttask.NewManager(userAgentRunnerFunc(func(ctx context.Context, _ string) (string, error) {
				close(started)
				<-ctx.Done()
				if mode == "timeout" {
					<-release
				}
				return "", ctx.Err()
			}))
			defer tasks.Close()
			defer close(release)
			task, err := tasks.Create("check stock")
			if err != nil {
				t.Fatal(err)
			}
			<-started
			var path string
			if mode == "queued retry" {
				// Keep the GUI busy so the stop targets a queued task. Block
				// the first write of its cancellation, then allow the retry.
				path = filepath.Join(t.TempDir(), "events.json")
				q, err := eventqueue.Open(path)
				if err != nil {
					t.Fatal(err)
				}
				if err := tasks.SetDeliveryQueue(q); err != nil {
					t.Fatal(err)
				}
				if err := os.Mkdir(path, 0o700); err != nil {
					t.Fatal(err)
				}
				task, err = tasks.Create("open Maps")
				if err != nil {
					t.Fatal(err)
				}
			}
			session := &liveCommentarySession{pushes: make(chan string, 2)}
			d := newRealtimeDelegations(session, realtimeVoiceToolExecutor{tasks: tasks})
			d.byTask[task.ID] = "lookup"
			var wg sync.WaitGroup
			if err := d.stopTargets(t.Context(), &wg, &realtimevoice.Delegation{ID: "stop", TargetIDs: []string{"lookup"}}); err != nil {
				t.Fatal(err)
			}
			if len(session.pushes) != 0 {
				t.Fatalf("%s: replied before confirmation: %s", mode, <-session.pushes)
			}
			if mode == "queued retry" {
				if err := os.Remove(path); err != nil {
					t.Fatal(err)
				}
			}
			if err := d.replyToStop(t.Context(), <-d.stopResults); err != nil {
				t.Fatal(err)
			}
			wg.Wait()
			want := `completed:stop:{"lookup":"cancelled"}`
			if mode == "timeout" {
				want = `failed:stop:{"lookup":"cancelling"}`
			}
			if got := <-session.pushes; got != want || len(session.pushes) != 0 {
				t.Fatalf("%s: got %s, want a single reply %s", mode, got, want)
			}
		})
	}
}

func TestOpenAILiveStopRequestTargetsOnlyKnownUnfinishedWork(t *testing.T) {
	tasks := agenttask.NewManager(staticTaskRunner{})
	defer tasks.Close()
	tasks.Suspend()
	task, err := tasks.Create("prepare a report")
	if err != nil {
		t.Fatal(err)
	}
	d := newRealtimeDelegations(&delegationTestSession{}, realtimeVoiceToolExecutor{tasks: tasks})
	event := realtimevoice.Event{Kind: realtimevoice.EventDelegationCreated, Delegation: &realtimevoice.Delegation{
		ID: "stop", Objective: "cancel the report", FromTranscript: true,
	}}
	result := &delegationResult{actions: []agent.DelegationAction{{Action: "cancel", TaskID: task.ID}}}
	if _, err := d.dispatch(t.Context(), event, result); err == nil {
		t.Fatal("cancel accepted an ID outside the router's candidate list")
	}
	result.candidates = []agent.DelegationCandidate{{ID: task.ID}}
	if got, err := d.dispatch(t.Context(), event, result); err != nil || got.Status != agenttask.StatusCancelled {
		t.Fatalf("cancel = %+v, %v", got, err)
	}
	if _, err := d.dispatch(t.Context(), event, result); err == nil {
		t.Fatal("stale cancellation withdrew a terminal result")
	}
}

func TestRealtimeCommentaryProgressAckCannotSettleResult(t *testing.T) {
	q, err := eventqueue.Open("")
	if err != nil {
		t.Fatal(err)
	}
	finish := make(chan struct{})
	tasks := agenttask.NewManager(userAgentRunnerFunc(func(ctx context.Context, prompt string) (string, error) {
		agenttask.StepRecorderFromContext(ctx)(agenttask.Step{Kind: "progress", Detail: "searching"})
		select {
		case <-finish:
			return "found", nil
		case <-ctx.Done():
			return "", ctx.Err()
		}
	}))
	defer tasks.Close()
	if err := tasks.SetDeliveryQueue(q); err != nil {
		t.Fatal(err)
	}
	events := newRealtimeTaskEvents(tasks)
	changed := events.subscribe()
	task, err := tasks.Create("find the order")
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-changed:
	case <-time.After(2 * time.Second):
		t.Fatal("progress did not wake the delivery reader")
	}
	if pending := events.pending(); len(pending) != 0 {
		t.Fatalf("progress entered the playback and standby path: %+v", pending)
	}
	// A replacement connection has no valid provider binding for the
	// existing Worker. Reading that milestone must not acknowledge it.
	provider := &delegationTestSession{}
	delegations := newRealtimeDelegations(provider, realtimeVoiceToolExecutor{tasks: tasks})
	if err := events.pushUpdates(func(update agenttask.Task) (bool, error) {
		return delegations.reportProgress(t.Context(), update)
	}, nil); err != nil || provider.message != "" || len(q.ListPending()) != 1 {
		t.Fatalf("unbound progress was sent or lost: message=%q err=%v", provider.message, err)
	}
	delegations.byTask[task.ID] = "new-session-binding"
	if err := events.pushUpdates(func(update agenttask.Task) (bool, error) {
		if sent, err := delegations.reportProgress(t.Context(), update); !sent || err != nil {
			t.Fatalf("bound progress not sent: %v", err)
		}
		if update.ID != task.ID || update.Progress != "searching" {
			t.Fatalf("unexpected commentary: %+v", update)
		}
		// Finish while the progress write is in flight.
		close(finish)
		_, err := tasks.Wait(t.Context(), task.ID)
		return true, err
	}, nil); err != nil {
		t.Fatal(err)
	}
	if pending := events.pending(); len(pending) != 1 || pending[0].Result != "found" {
		t.Fatalf("progress acknowledgement lost the final result: %+v", pending)
	}
}

func TestRealtimeDeferredCommentaryKeepsOrderAcrossFinish(t *testing.T) {
	q, err := eventqueue.Open("")
	if err != nil {
		t.Fatal(err)
	}
	ready, finish := make(chan struct{}), make(chan struct{})
	tasks := agenttask.NewManager(userAgentRunnerFunc(func(ctx context.Context, _ string) (string, error) {
		report := agenttask.StepRecorderFromContext(ctx)
		for _, text := range []string{"one", "one", "two"} {
			report(agenttask.Step{Kind: "progress", Detail: text, Announce: true})
		}
		close(ready)
		select {
		case <-finish:
			return "done", nil
		case <-ctx.Done():
			return "", ctx.Err()
		}
	}))
	defer tasks.Close()
	if err := tasks.SetDeliveryQueue(q); err != nil {
		t.Fatal(err)
	}
	task, err := tasks.Submit(agenttask.Request{Prompt: "check orders", AllowCommentary: true})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	select {
	case <-ready:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	events := newRealtimeTaskEvents(tasks)
	// The new connection has no binding. Finish before the reader sees
	// the second record; it must not skip the first to send the second.
	if err := events.pushUpdates(func(update agenttask.Task) (bool, error) {
		if update.Status != agenttask.StatusRunning {
			t.Fatal("a later finding overtook the unbound one")
		}
		close(finish)
		_, err := tasks.Wait(ctx, task.ID)
		return false, err
	}, nil); err != nil {
		t.Fatal(err)
	}
	var sent []string
	push := func() error {
		return events.pushUpdates(func(update agenttask.Task) (bool, error) {
			sent = append(sent, update.Progress)
			if len(sent) == 2 {
				return false, context.Canceled
			}
			return true, nil
		}, func(update agenttask.Task) error {
			sent = append(sent, update.Result)
			return nil
		})
	}
	if err := push(); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected interrupted write, got %v", err)
	}
	if err := push(); err != nil || strings.Join(sent, ",") != "one,one,one,two,done" || len(q.ListPending()) != 0 {
		t.Fatalf("retry order: %v, err=%v", sent, err)
	}
}

func TestRealtimeCommentaryRetriesOnlyUnsentEvents(t *testing.T) {
	for _, mode := range []string{"volatile", "persistent"} {
		t.Run(mode, func(t *testing.T) {
			tasks := agenttask.NewManager(userAgentRunnerFunc(func(_ context.Context, prompt string) (string, error) { return prompt, nil }))
			defer tasks.Close()
			if mode == "persistent" {
				q, err := eventqueue.Open(filepath.Join(t.TempDir(), "queue.json"))
				if err != nil {
					t.Fatal(err)
				}
				if err := tasks.SetDeliveryQueue(q); err != nil {
					t.Fatal(err)
				}
			}
			for _, prompt := range []string{"one", "two", "three"} {
				task, err := tasks.Create(prompt)
				if err != nil {
					t.Fatal(err)
				}
				if _, err := tasks.Wait(t.Context(), task.ID); err != nil {
					t.Fatal(err)
				}
			}
			events := newRealtimeTaskEvents(tasks)
			writeErr := errors.New("connection closed")
			var sent []string
			push := func(task agenttask.Task) error {
				sent = append(sent, task.Result)
				if len(sent) == 2 {
					return writeErr
				}
				return nil
			}
			if err := events.pushUpdates(nil, push); !errors.Is(err, writeErr) {
				t.Fatalf("push error: %v", err)
			}
			if err := events.pushUpdates(nil, push); err != nil || strings.Join(sent, ",") != "one,two,two,three" || len(tasks.Outstanding()) != 0 {
				t.Fatalf("retry: sent=%v outstanding=%v error=%v", sent, tasks.Outstanding(), err)
			}
		})
	}
}

// A Live adapter can expose commentary without implementing direct speech.
// Even when it also supports text, pushes must not request a response.
type liveCommentarySession struct {
	*busyTestSession
	pushes chan string
}

func (s *liveCommentarySession) SendCommentary(ctx context.Context, content, status, id string) ([]string, error) {
	select {
	case s.pushes <- status + ":" + id + ":" + content:
		return nil, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func TestRealtimeCommentaryDeliveryUsesSessionCapability(t *testing.T) {
	s := &liveCommentarySession{
		busyTestSession: &busyTestSession{events: make(chan realtimevoice.Event), created: make(chan struct{}, 1), closed: make(chan struct{})},
		pushes:          make(chan string, 2),
	}
	registry := realtimevoice.NewProviderRegistry()
	registry.Register("test-live", func(realtimevoice.ProviderConfig) realtimevoice.Provider { return busyTestProvider{s} })
	cfg := agent.Config{ConfigDir: t.TempDir(), Locale: "en-US", VoiceModel: agent.VoiceModelConfig{Provider: "test-live"}}
	var server agent.Server
	voice := server.ClaimRealtimeVoiceSession(cfg, agent.RealtimeAudioRouteText)
	tasks := agenttask.NewManager(nil)
	defer tasks.Close()
	q, err := eventqueue.Open("")
	if err != nil {
		t.Fatal(err)
	}
	if err := tasks.SetDeliveryQueue(q); err != nil {
		t.Fatal(err)
	}
	tasks.PublishScheduledResult(q, agenttask.Task{ID: "a", Status: agenttask.StatusCompleted, Result: "First."})
	tasks.PublishScheduledResult(q, agenttask.Task{ID: "b", Status: agenttask.StatusCompleted, Result: "Second."})
	signals := make(chan os.Signal, 1)
	done := make(chan error, 1)
	go func() {
		done <- runRealtimeSessionWithRegistryAndSink(cfg, signals, nil, tasks, registry, nil, time.Second, voice)
		close(done)
	}()
	defer func() {
		signals <- os.Interrupt
		<-done
	}()
	for _, want := range []string{"completed::First.", "completed::Second."} {
		select {
		case got := <-s.pushes:
			if got != want {
				t.Fatalf("commentary = %q, want %q", got, want)
			}
		case <-s.created:
			t.Fatal("commentary requested a response")
		case err := <-done:
			t.Fatalf("session ended: %v", err)
		case <-time.After(3 * time.Second):
			t.Fatal("commentary blocked on playback")
		}
	}
}

func TestRealtimeTaskEventAckFollowsTextHistory(t *testing.T) {
	cfg := agent.DefaultConfig()
	cfg.ConfigDir = t.TempDir()
	cfg.VoiceModel.Provider = "gemini"
	q, err := eventqueue.Open(filepath.Join(cfg.ConfigDir, "events.json"))
	if err != nil {
		t.Fatal(err)
	}
	tasks := agenttask.NewManager(staticTaskRunner{result: "report ready"})
	defer tasks.Close()
	if err := tasks.SetDeliveryQueue(q); err != nil {
		t.Fatal(err)
	}
	if _, err := tasks.Create("prepare report"); err != nil {
		t.Fatal(err)
	}
	var server agent.Server
	voice := server.ClaimRealtimeVoiceSession(cfg, agent.RealtimeAudioRouteText)
	s := &busyTestSession{events: make(chan realtimevoice.Event, 4), created: make(chan struct{}, 1), closed: make(chan struct{})}
	registry := realtimevoice.NewProviderRegistry()
	registry.Register("gemini", func(realtimevoice.ProviderConfig) realtimevoice.Provider { return busyTestProvider{s} })
	signals := make(chan os.Signal, 1)
	done := make(chan error, 1)
	go func() {
		done <- runRealtimeSessionWithRegistryAndSink(cfg, signals, nil, tasks, registry, nil, 5*time.Second, voice)
		close(done)
	}()
	defer func() {
		signals <- os.Interrupt
		<-done
	}()
	select {
	case <-s.created:
	case err := <-done:
		t.Fatalf("session ended: %v", err)
	case <-time.After(3 * time.Second):
		t.Fatal("task update did not request a response")
	}
	if pending := q.ListPending(); len(pending) != 1 {
		t.Fatalf("before reply, pending = %+v", pending)
	}
	changed := q.Subscribe()
	// A Gemini task update has neither a chat request nor a response ID.
	s.events <- realtimevoice.Event{Kind: realtimevoice.EventResponseStarted}
	s.events <- realtimevoice.Event{Kind: realtimevoice.EventTranscriptDelta, Role: "assistant", TextSource: "audio", Text: "R1214N：267 "}
	s.events <- realtimevoice.Event{Kind: realtimevoice.EventResponseDone, Status: "completed", Usage: realtimevoice.Usage{TotalTokens: 42}}
	select {
	case <-changed:
	case <-time.After(3 * time.Second):
		t.Fatal("text reply did not acknowledge the event")
	}
	if pending := q.ListPending(); len(pending) != 0 {
		t.Fatalf("after reply, pending = %+v", pending)
	}
	readReply := func() messages.Message {
		t.Helper()
		history, err := contextmanager.ReadCurrentSessionMessages(agentpath.UserContextManagerSessionFolder(cfg.ConfigDir))
		if err != nil {
			t.Fatal(err)
		}
		var replies []messages.Message
		for _, message := range history {
			if message.Role == messages.MessageRoleAssistant {
				replies = append(replies, message)
			}
		}
		if len(replies) != 1 {
			t.Fatalf("expected a single assistant reply, got %+v", replies)
		}
		return replies[0]
	}
	first := readReply()
	if first.Content != "R1214N：267" {
		t.Fatalf("reply at acknowledgement = %q", first.Content)
	}
	for _, chunk := range []string{"乘以 3", " 等于 801。"} {
		s.events <- realtimevoice.Event{Kind: realtimevoice.EventTranscriptDelta, Role: "assistant", TextSource: "audio", Text: chunk, LateTranscript: true}
	}
	close(s.events)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	reply := readReply()
	if reply.Content != "R1214N：267 乘以 3 等于 801。" || !reply.Timestamp.Equal(first.Timestamp) || reply.Usage == nil || reply.Usage.TotalTokens != 42 {
		t.Fatalf("saved reply after late transcription = %+v", reply)
	}
}

// Like Seed, this provider can speak a notification but cannot send a prompt
// or issue response.create. Its speech comes back without a text transcript.
type directSpeechSession struct {
	*fakeRealtimeSession
	spoken chan string
}

func (s *directSpeechSession) SendNotification(ctx context.Context, text string) error {
	select {
	case s.spoken <- text:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func TestRealtimeDirectSpeechUsesNotificationAndTaskQueues(t *testing.T) {
	cfg := agent.DefaultConfig()
	cfg.ConfigDir = t.TempDir()
	cfg.Locale = "en-US"
	cfg.VoiceModel.Provider = "volcengine"
	cfg.Audio = agent.AudioConfig{Backend: "audio_service", Socket: busyTestAudio(t), SampleRate: 16000, Channels: 1, BitWidth: 16}
	runtime := agent.NewRuntimeWithDeps(cfg, nil, nil, nil, agent.NewSkillIndex())
	defer runtime.Close()
	if err := runtime.VoiceNotifications().RegisterPersistentText("storage", agent.SeverityWarning, cfg.Locale, "Storage is low."); err != nil {
		t.Fatal(err)
	}
	if err := runtime.VoiceNotificationSink().Publish(t.Context(), agent.VoiceNotificationEvent{
		Code: "storage", Severity: agent.SeverityWarning, State: agent.VoiceNotificationActive, DedupeKey: "storage:device",
	}); err != nil {
		t.Fatal(err)
	}
	q, err := eventqueue.Open("")
	if err != nil {
		t.Fatal(err)
	}
	tasks := agenttask.NewManager(staticTaskRunner{result: "<tts>Your report is ready.</tts> Unspoken details."})
	defer tasks.Close()
	if err := tasks.SetDeliveryQueue(q); err != nil {
		t.Fatal(err)
	}
	s := &directSpeechSession{
		fakeRealtimeSession: &fakeRealtimeSession{
			info: realtimevoice.SessionInfo{
				InputSampleRate: 16000, OutputSampleRate: 24000,
				Capabilities: realtimevoice.Capabilities{
					ServerAuthoritativeInterruption:  true,
					ServerAuthoritativeTurnDetection: true,
					InputTranscriptDisplayOnly:       true,
				},
			},
			events: make(chan realtimevoice.Event, 16),
		},
		spoken: make(chan string, 4),
	}
	registry := realtimevoice.NewProviderRegistry()
	registry.Register("volcengine", func(realtimevoice.ProviderConfig) realtimevoice.Provider { return busyTestProvider{s} })
	signals := make(chan os.Signal, 1)
	done := make(chan error, 1)
	go func() {
		done <- runRealtimeSessionWithRegistryAndSink(cfg, signals, runtime, tasks, registry, nil, 5*time.Second, nil)
		close(done)
	}()
	defer func() {
		busyTestStillPlaying.Store(false)
		signals <- os.Interrupt
		<-done
		close(s.events)
	}()
	expect := func(want string) {
		t.Helper()
		select {
		case text := <-s.spoken:
			if text != want {
				t.Fatalf("direct speech = %q, want %q", text, want)
			}
		case err := <-done:
			t.Fatalf("session ended: %v", err)
		case <-time.After(3 * time.Second):
			t.Fatalf("no direct speech for %q", want)
		}
	}
	play := func() {
		s.events <- realtimevoice.Event{Kind: realtimevoice.EventResponseStarted}
		s.events <- realtimevoice.Event{Kind: realtimevoice.EventAudio, PCM: make([]byte, 640)}
		s.events <- realtimevoice.Event{Kind: realtimevoice.EventResponseDone}
	}
	expect("Storage is low.")
	busyTestStillPlaying.Store(true)
	play()
	if _, err := tasks.Create("private task prompt"); err != nil {
		t.Fatal(err)
	}
	select {
	case text := <-s.spoken:
		t.Fatalf("overlapped pending playback with %q", text)
	case <-time.After(800 * time.Millisecond):
	}
	busyTestStillPlaying.Store(false)
	expect("Your report is ready.")
	// A cancellation before the first audio must release the attempt for retry.
	s.events <- realtimevoice.Event{Kind: realtimevoice.EventResponseStarted}
	s.events <- realtimevoice.Event{Kind: realtimevoice.EventInterruption}
	s.events <- realtimevoice.Event{Kind: realtimevoice.EventResponseCancelled}
	s.events <- realtimevoice.Event{Kind: realtimevoice.EventResponseStarted}
	select {
	case text := <-s.spoken:
		t.Fatalf("report retried during the user's turn: %q", text)
	case <-time.After(600 * time.Millisecond):
	}
	s.events <- realtimevoice.Event{Kind: realtimevoice.EventResponseDone}
	expect("Your report is ready.")
	busyTestStillPlaying.Store(true)
	changed := q.Subscribe()
	play()
	select {
	case <-changed:
		t.Fatal("task acknowledged before playback drained")
	case <-time.After(150 * time.Millisecond):
	}
	busyTestStillPlaying.Store(false)
	select {
	case <-changed:
	case <-time.After(3 * time.Second):
		t.Fatal("task was not acknowledged after playback")
	}
	if len(q.ListPending()) != 0 || runtime.PrepareVoiceNotification(t.Context()).DeliveryToken != "" {
		t.Fatal("notification or task still pending")
	}
	history, err := contextmanager.LoadContextManagerFromCurrentSession(agentpath.UserContextManagerSessionFolder(cfg.ConfigDir))
	if err != nil {
		t.Fatal(err)
	}
	var replies []string
	for _, m := range history.MessageListDump().Messages {
		if m.Role == messages.MessageRoleAssistant {
			replies = append(replies, m.Content)
		}
	}
	if len(replies) != 1 || replies[0] != "Your report is ready." {
		t.Fatalf("expected the task speech but not the private notification in history: %q", replies)
	}
}

func TestStandbyDeliverySkipsWithdrawnResult(t *testing.T) {
	q, err := eventqueue.Open("")
	if err != nil {
		t.Fatal(err)
	}
	tasks := agenttask.NewManager(staticTaskRunner{result: "Ready"})
	defer tasks.Close()
	if err := tasks.SetDeliveryQueue(q); err != nil {
		t.Fatal(err)
	}
	task, err := tasks.Create("check")
	if err != nil {
		t.Fatal(err)
	}
	task, err = tasks.Wait(t.Context(), task.ID)
	if err != nil {
		t.Fatal(err)
	}
	s := standbyDelivery{task: task, cancel: func() {}, record: func(agenttask.Task) { t.Fatal("recorded cancelled result") }}
	if _, _, err := tasks.Cancel(task.ID); err != nil {
		t.Fatal(err)
	}
	s.settle(newRealtimeTaskEvents(tasks), true)
}

type fnTaskRunner func(context.Context, agenttask.Task, string) (string, error)

func (f fnTaskRunner) Run(ctx context.Context, task agenttask.Task, prompt string) (string, error) {
	return f(ctx, task, prompt)
}

func TestRealtimeRepeatedZeroTurnStepDoesNotBindEarlierTask(t *testing.T) {
	newVoiceRuntime := func(t *testing.T) *agent.Runtime {
		t.Helper()
		cfg := agent.DefaultConfig()
		cfg.ConfigDir = t.TempDir()
		model := delegationTestModel{answer: func(string) string { return `{"actions":[]}` }}
		tools := agent.NewBuiltinToolSetFromConfig(cfg, agent.ProxyConfig{})
		rt := agent.NewRuntimeWithDeps(cfg, model, nil, tools, agent.NewSkillIndex())
		t.Cleanup(func() { _ = rt.Close() })
		return rt
	}

	t.Run("unpaired_earlier_step_does_not_steal_later_delegation", func(t *testing.T) {
		var runCount atomic.Int32
		taskBGate := make(chan struct{})
		tasks := agenttask.NewManager(fnTaskRunner(func(ctx context.Context, _ agenttask.Task, _ string) (string, error) {
			if runCount.Add(1) == 1 {
				return "A done", nil
			}
			select {
			case <-taskBGate:
				return "B done", nil
			case <-ctx.Done():
				return "", ctx.Err()
			}
		}))
		defer tasks.Close()
		rt := newVoiceRuntime(t)
		d := newRealtimeDelegations(nil, realtimeVoiceToolExecutor{runtime: rt, tasks: tasks})
		var wg sync.WaitGroup
		defer wg.Wait()

		// Step A from utterance u1 completes, and its delegation is skipped (unpaired).
		u1 := realtimevoice.Event{Kind: realtimevoice.EventTranscriptFinal, Role: "user", TextSource: "audio", Text: "返回", Final: true, ItemID: "u1"}
		d.observeInput(t.Context(), &wg, u1)
		d.startTranscriptStep(t.Context(), u1)
		if len(d.submittedSteps) != 1 {
			t.Fatalf("expected step A submitted, got %+v", d.submittedSteps)
		}
		taskAID := d.submittedSteps[0].taskID
		if taskA, err := tasks.Wait(t.Context(), taskAID); err != nil || taskA.Result != "A done" {
			t.Fatalf("task A wait failed: task=%+v err=%v", taskA, err)
		}

		// Step B from utterance u2 starts while task A's step is still within TranscriptPairWindow.
		u2 := realtimevoice.Event{Kind: realtimevoice.EventTranscriptFinal, Role: "user", TextSource: "audio", Text: "返回", Final: true, ItemID: "u2"}
		d.observeInput(t.Context(), &wg, u2)
		d.startTranscriptStep(t.Context(), u2)
		if len(d.submittedSteps) != 2 {
			t.Fatalf("expected step B submitted alongside A, got %+v", d.submittedSteps)
		}
		taskBID := d.submittedSteps[1].taskID

		// Utterance u2's delegation (AudioTurn==0, distinct CallID/ResponseID) must bind to B, not A.
		del2 := realtimevoice.Event{
			Kind: realtimevoice.EventToolCall, CallID: "call-b", ResponseID: "resp-b",
			Delegation: &realtimevoice.Delegation{ID: "call-b", Objective: "返回"},
		}
		got := d.matchTranscriptStep(del2)
		if got != taskBID {
			t.Fatalf("second delegation matched task %q, want task B %q (task A was %q)", got, taskBID, taskAID)
		}
		close(taskBGate)
		if taskB, err := tasks.Wait(t.Context(), got); err != nil || taskB.Result != "B done" {
			t.Fatalf("matched task B did not return B done: task=%+v err=%v", taskB, err)
		}
	})

	t.Run("single_transcript_followed_by_delayed_delegation_matches_A", func(t *testing.T) {
		tasks := agenttask.NewManager(staticTaskRunner{result: "A done"})
		defer tasks.Close()
		rt := newVoiceRuntime(t)
		d := newRealtimeDelegations(nil, realtimeVoiceToolExecutor{runtime: rt, tasks: tasks})
		var wg sync.WaitGroup
		defer wg.Wait()

		u1 := realtimevoice.Event{Kind: realtimevoice.EventTranscriptFinal, Role: "user", TextSource: "audio", Text: "返回", Final: true, ItemID: "u1"}
		d.observeInput(t.Context(), &wg, u1)
		d.startTranscriptStep(t.Context(), u1)
		taskAID := d.submittedSteps[0].taskID
		// Even after a completed response clears d.input, the delayed delegation still matches A.
		d.responseStarted()
		d.finishResponseInput(true)

		del1 := realtimevoice.Event{
			Kind: realtimevoice.EventToolCall, CallID: "call-a", ResponseID: "resp-a",
			Delegation: &realtimevoice.Delegation{ID: "call-a", Objective: "返回"},
		}
		if got := d.matchTranscriptStep(del1); got != taskAID {
			t.Fatalf("delayed delegation matched %q, want task A %q", got, taskAID)
		}
	})

	t.Run("first_delegation_before_transcript_does_not_block_second_utterance_match", func(t *testing.T) {
		tasks := agenttask.NewManager(staticTaskRunner{result: "B done"})
		defer tasks.Close()
		rt := newVoiceRuntime(t)
		d := newRealtimeDelegations(nil, realtimeVoiceToolExecutor{runtime: rt, tasks: tasks})
		var wg sync.WaitGroup
		defer wg.Wait()

		// Order 2: first delegation arrives before u1's final transcript.
		del1 := realtimevoice.Event{
			Kind: realtimevoice.EventToolCall, CallID: "call-a", ResponseID: "resp-a",
			Delegation: &realtimevoice.Delegation{ID: "call-a", Objective: "返回"},
		}
		if got := d.matchTranscriptStep(del1); got != "" {
			t.Fatalf("first delegation should not match before any transcript step, got %q", got)
		}
		u1 := realtimevoice.Event{Kind: realtimevoice.EventTranscriptFinal, Role: "user", TextSource: "audio", Text: "返回", Final: true, ItemID: "u1"}
		d.observeInput(t.Context(), &wg, u1)
		d.startTranscriptStep(t.Context(), u1)
		if len(d.submittedSteps) != 0 {
			t.Fatalf("u1 transcript after del1 must not duplicate submission: %+v", d.submittedSteps)
		}

		// Second utterance u2 arrives transcript-first, then delegation.
		u2 := realtimevoice.Event{Kind: realtimevoice.EventTranscriptFinal, Role: "user", TextSource: "audio", Text: "返回", Final: true, ItemID: "u2"}
		d.observeInput(t.Context(), &wg, u2)
		d.startTranscriptStep(t.Context(), u2)
		if len(d.submittedSteps) != 1 {
			t.Fatalf("u2 transcript should submit task B, got %+v", d.submittedSteps)
		}
		taskBID := d.submittedSteps[0].taskID
		del2 := realtimevoice.Event{
			Kind: realtimevoice.EventToolCall, CallID: "call-b", ResponseID: "resp-b",
			Delegation: &realtimevoice.Delegation{ID: "call-b", Objective: "返回"},
		}
		if got := d.matchTranscriptStep(del2); got != taskBID {
			t.Fatalf("second delegation matched %q, want task B %q", got, taskBID)
		}
	})
}
