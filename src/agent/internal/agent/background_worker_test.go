package agent

import (
	"context"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"aico-agent/internal/agenttask"
	"aico-agent/internal/ble"

	"github.com/tmc/langchaingo/llms"
	langtools "github.com/tmc/langchaingo/tools"
)

func namedTestTool(name, output string) langtools.Tool {
	return workerTool{
		name: name, description: "Test tool " + name, schema: objectArgsSchema(nil),
		call: func(context.Context, string) (string, error) { return output, nil },
	}
}

func modelToolNames(tools []llms.Tool) []string {
	names := make([]string, 0, len(tools))
	for _, tool := range tools {
		if tool.Function != nil {
			names = append(names, tool.Function.Name)
		}
	}
	return names
}

// Background work the foreground submits is queued with its complete
// definition: the background prompt, only the allowed registered tools, and the
// current local time. The queued task runs with exactly that definition.
func TestBackgroundWorkerRequestAssemblesTheLookupDefinition(t *testing.T) {
	cfg := withTestConfigDir(t, Config{Model: ModelConfig{Provider: "fake"}})
	m := &scriptedModel{responses: []*llms.ContentResponse{
		toolCallResponse("search-1", "web_search", `{}`),
		contentResponse("Hangzhou is sunny today."),
	}}
	registered := map[string]langtools.Tool{
		"web_search":    namedTestTool("web_search", "sunny, 18C"),
		"recall_memory": namedTestTool("recall_memory", "no memories"),
		"shell":         namedTestTool("shell", "ran"),
		"schedule":      namedTestTool("schedule", "scheduled"),
	}
	rt := NewRuntimeWithDeps(cfg, &testModelResolver{model: m}, NewMemoryManager(""), &ToolSet{tools: registered}, NewSkillIndex())
	t.Cleanup(func() { _ = rt.Close() })

	req := rt.BackgroundWorkerRequest("Find today's weather in Hangzhou.")
	if req.Kind != agenttask.KindBackground || req.Prompt != "Find today's weather in Hangzhou." || req.SystemPrompt != backgroundWorkerSystemPrompt {
		t.Fatalf("request = %+v", req)
	}
	if !strings.HasPrefix(req.Material, "Current local time: ") {
		t.Fatalf("material = %q, want the current local time", req.Material)
	}
	var names []string
	for _, tool := range req.Tools {
		names = append(names, tool.Name())
	}
	if !slices.Contains(names, "web_search") || !slices.Contains(names, "recall_memory") {
		t.Fatalf("tools = %v, want the registered lookup tools", names)
	}
	for _, name := range names {
		if !slices.Contains(backgroundWorkerToolNames, name) {
			t.Fatalf("tools = %v, %q is not a background tool", names, name)
		}
	}

	result, err := rt.RunWorker(context.Background(), "task-weather", RunRequest{Input: req.Prompt, Worker: &req})
	if err != nil || result.Output != "Hangzhou is sunny today." {
		t.Fatalf("result = %+v, err = %v", result, err)
	}
	if got := modelToolNames(m.tools[0]); !slices.Equal(got, names) {
		t.Fatalf("model saw tools %v, want the queued %v", got, names)
	}
	if !runtimeModelCallContains(m.messages[0], "cannot see or operate the phone") ||
		!runtimeModelCallContains(m.messages[0], "Find today's weather in Hangzhou.") ||
		!runtimeModelCallContains(m.messages[0], "Current local time: ") {
		t.Fatalf("first call lacks the prompt, goal or time: %+v", m.messages[0])
	}
	if !runtimeModelCallToolResponseContains(m.messages[1], "sunny, 18C") {
		t.Fatalf("lookup result did not reach the model: %+v", m.messages[1])
	}
}

// A background task submitted without a definition is not given one when it
// runs: every producer, the foreground included, defines its worker.
func TestBackgroundTaskWithoutADefinitionRunsWithoutTools(t *testing.T) {
	cfg := withTestConfigDir(t, Config{Model: ModelConfig{Provider: "fake"}})
	m := &scriptedModel{responses: []*llms.ContentResponse{contentResponse("summary")}}
	rt := NewRuntimeWithDeps(cfg, &testModelResolver{model: m}, NewMemoryManager(""),
		&ToolSet{tools: map[string]langtools.Tool{"web_search": namedTestTool("web_search", "x")}}, NewSkillIndex())
	t.Cleanup(func() { _ = rt.Close() })

	worker := &agenttask.Request{Kind: agenttask.KindBackground, SystemPrompt: "Summarize the notes.", Prompt: "Summarize."}
	if _, err := rt.RunWorker(context.Background(), "task-summary", RunRequest{Input: worker.Prompt, Worker: worker}); err != nil {
		t.Fatal(err)
	}
	if len(m.tools[0]) != 0 || runtimeModelCallContains(m.messages[0], "cannot see or operate the phone") {
		t.Fatalf("the run added a definition: tools=%v messages=%+v", modelToolNames(m.tools[0]), m.messages[0])
	}
}

// Background work must never wait for the device lane.
func TestBackgroundWorkerToolsNeedNoDevice(t *testing.T) {
	for _, name := range backgroundWorkerToolNames {
		if workerToolRequiresDevice(name) {
			t.Errorf("background tool %q requires the device", name)
		}
	}
}

func backgroundShellFrom(t *testing.T, req agenttask.Request) *ShellTool {
	t.Helper()
	for _, tool := range req.Tools {
		if tool.Name() != "shell" {
			continue
		}
		shell, ok := tool.Implementation.(*ShellTool)
		if !ok {
			t.Fatalf("background shell is %T, want a bound *ShellTool", tool.Implementation)
		}
		return shell
	}
	t.Fatal("background request has no shell")
	return nil
}

// Background work gets its own shell: bound to the task so it never waits for
// the device lane, with device-cli disabled, no screenshot export, and
// one-shot commands only, so it cannot interfere with GUI work.
func TestBackgroundWorkerShellCannotOperateDevices(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses a POSIX shell")
	}
	cfg := withTestConfigDir(t, Config{Model: ModelConfig{Provider: "fake"}})
	rt := NewRuntimeWithDeps(cfg, &testModelResolver{model: &scriptedModel{}}, NewMemoryManager(""),
		&ToolSet{tools: map[string]langtools.Tool{"shell": &ShellTool{}}}, NewSkillIndex())
	t.Cleanup(func() { _ = rt.Close() })

	shell := backgroundShellFrom(t, rt.BackgroundWorkerRequest("Compute 37*24."))
	description := shell.Description()
	if strings.Contains(description, "device-cli swipe") || strings.Contains(description, "AICO_SCREENSHOT") || strings.Contains(description, `set "background"`) {
		t.Fatalf("background shell description offers device or session features: %s", description)
	}
	if props, _ := shell.ArgsSchema()["properties"].(map[string]any); props["background"] != nil || props["action"] != nil {
		t.Fatalf("background shell schema offers sessions: %v", props)
	}

	out, err := shell.Call(context.Background(), `{"command":"env"}`)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "AICO_DEVICE_CLI_DISABLED=") || strings.Contains(out, "AICO_DEVICE_CLI_URL=") || strings.Contains(out, "AICO_SCREENSHOT_") {
		t.Fatalf("background shell environment = %s", out)
	}

	ctx, _ := WithToolError(context.Background())
	if _, err := shell.Call(ctx, `{"command":"sleep 60","background":true}`); err != nil {
		t.Fatal(err)
	}
	if got := ToolErrorFromContext(ctx); got == nil || got.Code != CodeInvalidArguments {
		t.Fatalf("background session: ToolError = %+v, want invalid_arguments", got)
	}
}

func TestBackgroundToolsRunWhileGUIHoldsTheDeviceLane(t *testing.T) {
	for _, tc := range []struct {
		tool               langtools.Tool
		prompt, args, want string
	}{
		{&ShellTool{}, "Compute 37*24.", `{"command":"echo $((37*24))"}`, "888"},
		{&AudioVolumeTool{client: &fakePlaybackVolumeClient{volume: 80}}, "Set Aico volume to 40.", `{"volume":40}`, `{"volume":40}`},
	} {
		t.Run(tc.tool.Name(), func(t *testing.T) {
			if tc.tool.Name() == "shell" && runtime.GOOS == "windows" {
				t.Skip("uses a POSIX shell")
			}
			cfg := withTestConfigDir(t, Config{Model: ModelConfig{Provider: "fake"}})
			m := &scriptedModel{responses: []*llms.ContentResponse{
				toolCallResponse("call-1", tc.tool.Name(), tc.args),
				contentResponse("Done."),
			}}
			rt := NewRuntimeWithDeps(cfg, &testModelResolver{model: m}, NewMemoryManager(""),
				&ToolSet{tools: map[string]langtools.Tool{tc.tool.Name(): tc.tool}}, NewSkillIndex())
			t.Cleanup(func() { _ = rt.Close() })

			unlock, err := rt.devicePermission.acquire(context.Background(), "task-gui")
			if err != nil {
				t.Fatal(err)
			}
			defer unlock()

			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			req := rt.BackgroundWorkerRequest(tc.prompt)
			result, err := rt.RunWorker(ctx, "task-background", RunRequest{Input: req.Prompt, Worker: &req})
			if err != nil || result.Output != "Done." {
				t.Fatalf("result = %+v, err = %v", result, err)
			}
			if !runtimeModelCallToolResponseContains(m.messages[1], tc.want) {
				t.Fatalf("expected tool output %q in %+v", tc.want, m.messages[1])
			}
		})
	}
}

// newPhoneDataRuntime registers the phone data tools the way production does,
// including the restorer that would tap the Dynamic Island.
func newPhoneDataRuntime(t *testing.T, m *scriptedModel, bridge *PhoneBridge, tapped *bool) *Runtime {
	t.Helper()
	tools := &ToolSet{tools: map[string]langtools.Tool{}, phoneBridgeRestorer: NewPhoneBridgeRestorer(bridge, nil)}
	tools.phoneBridgeRestorer.tapReturnEntry = func(context.Context, PhoneBridgeStatus) error {
		*tapped = true
		return nil
	}
	tools.RegisterPhoneBridge(bridge)
	rt := NewRuntimeWithDeps(withTestConfigDir(t, Config{Model: ModelConfig{Provider: "fake"}}),
		&testModelResolver{model: m}, NewMemoryManager(""), tools, NewSkillIndex())
	t.Cleanup(func() { _ = rt.Close() })
	return rt
}

func backgroundTool(t *testing.T, req agenttask.Request, name string) langtools.Tool {
	t.Helper()
	for _, tool := range req.Tools {
		if tool.Name() == name {
			if tool.Implementation == nil {
				t.Fatalf("%s is queued by name, want a bound tool", name)
			}
			return tool.Implementation
		}
	}
	t.Fatalf("background request has no %s", name)
	return nil
}

// The App serves phone data in the background, so this work runs while a GUI task
// holds the device.
func TestBackgroundWorkerReadsPhoneDataWhileGUIHoldsTheDevice(t *testing.T) {
	bridge := newTestPhoneBridgeWithApp(t, func(cmd BridgeCommand) BridgeCommandResponse {
		if cmd.Type != "health_query" {
			t.Errorf("command = %q, want health_query", cmd.Type)
		}
		return BridgeCommandResponse{ID: cmd.ID, Data: []byte(`{"metrics":{"heart_rate":{"unit":"bpm","avg":72}}}`)}
	})
	m := &scriptedModel{responses: []*llms.ContentResponse{
		toolCallResponse("call-1", toolBridgeHealth, `{"metrics":["heart_rate"],"from":"2026-12-24T00:00:00+08:00","to":"2026-12-24T17:00:00+08:00"}`),
		contentResponse("Your average heart rate is 72."),
	}}
	tapped := false
	rt := newPhoneDataRuntime(t, m, bridge, &tapped)
	unlock, err := rt.devicePermission.acquire(context.Background(), "task-gui")
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	req := rt.BackgroundWorkerRequest("Check my heart rate today.")
	result, err := rt.RunWorker(ctx, "task-background", RunRequest{Input: req.Prompt, Worker: &req})
	if err != nil || result.Output != "Your average heart rate is 72." {
		t.Fatalf("result = %+v, err = %v", result, err)
	}
	if !runtimeModelCallToolResponseContains(m.messages[1], `"avg": 72`) {
		t.Fatalf("health data did not reach the model: %+v", m.messages[1])
	}
}

// Calendar changes need no screen. A contact update does not work over BLE Wake,
// and the clipboard and app launching belong to GUI work.
func TestBackgroundPhoneDataToolsOfferOnlyBackgroundActions(t *testing.T) {
	var sent []string
	bridge := newTestPhoneBridgeWithApp(t, func(cmd BridgeCommand) BridgeCommandResponse {
		sent = append(sent, cmd.Type)
		return BridgeCommandResponse{ID: cmd.ID, Data: []byte(`{"event_id":"1"}`)}
	})
	tapped := false
	req := newPhoneDataRuntime(t, &scriptedModel{}, bridge, &tapped).BackgroundWorkerRequest("Add lunch to my calendar.")
	backgroundTool(t, req, toolBridgeLocation)
	backgroundTool(t, req, toolBridgeHealth)

	ctx, _ := WithToolError(context.Background())
	if _, err := backgroundTool(t, req, toolBridgeCalendar).Call(ctx, `{"action":"create","title":"Lunch","start_at":"2026-12-25T12:00:00+08:00","end_at":"2026-12-25T13:00:00+08:00"}`); err != nil {
		t.Fatal(err)
	}
	if got := ToolErrorFromContext(ctx); got != nil {
		t.Fatalf("calendar create: ToolError = %+v", got)
	}
	ctx, _ = WithToolError(context.Background())
	if _, err := backgroundTool(t, req, toolBridgeContacts).Call(ctx, `{"action":"update","contact_id":"1","name":"Lin"}`); err != nil {
		t.Fatal(err)
	}
	if got := ToolErrorFromContext(ctx); got == nil || got.Code != CodeModuleUnavailable {
		t.Fatalf("contact update: ToolError = %+v, want module_unavailable", got)
	}
	if !slices.Equal(sent, []string{"calendar_create"}) {
		t.Fatalf("commands sent = %v, want only calendar_create", sent)
	}
	for _, tool := range req.Tools {
		if tool.Name() == toolBridgeClipboard || tool.Name() == toolBridgeOpenApp {
			t.Errorf("background request offers %s", tool.Name())
		}
	}
}

// Only apps the user connected go to the background. Before the first environment
// report the list is unknown, so every data tool stays available.
func TestDelegationKindRuleFollowsConnectedApps(t *testing.T) {
	bridge := newTestPhoneBridgeWithApp(t, func(cmd BridgeCommand) BridgeCommandResponse {
		return BridgeCommandResponse{ID: cmd.ID}
	})
	tapped := false
	rt := newPhoneDataRuntime(t, &scriptedModel{}, bridge, &tapped)
	for _, tc := range []struct {
		facts CompanionFacts
		want  []string
	}{
		{CompanionFacts{}, []string{"calendar", "contacts", "location", "health"}},
		{CompanionFacts{Known: true, ConnectedApps: []string{"health", "notifications"}}, []string{"health"}},
		{CompanionFacts{Known: true}, nil},
	} {
		bridge.mu.Lock()
		bridge.companionFacts = tc.facts
		bridge.mu.Unlock()
		rule := rt.delegationKindRule(context.Background())
		for _, app := range []string{"calendar", "contacts", "location", "health"} {
			if got, want := strings.Contains(rule, app), slices.Contains(tc.want, app); got != want {
				t.Errorf("facts %+v: rule names %s = %t, want %t: %s", tc.facts, app, got, want, rule)
			}
		}
	}
}

// Without a background route, a read fails with the reason. It must not tap the
// Dynamic Island, and new requests go back to GUI work.
func TestBackgroundPhoneDataReadNeverTapsTheReturnEntry(t *testing.T) {
	bridge := newTestPhoneBridgeWithApp(t, func(cmd BridgeCommand) BridgeCommandResponse {
		t.Errorf("sent %q to an App that cannot answer", cmd.Type)
		return BridgeCommandResponse{ID: cmd.ID}
	})
	bridge.bleStatus = func(context.Context) (ble.RuntimeStatus, error) { return ble.RuntimeStatus{}, nil }
	tapped := false
	rt := newPhoneDataRuntime(t, &scriptedModel{}, bridge, &tapped)
	if rule := rt.delegationKindRule(context.Background()); !strings.Contains(rule, "health data") {
		t.Fatalf("connected App: routing rule = %q, want phone data reads in the background", rule)
	}
	bridge.mu.Lock()
	bridge.platform = "ios"
	bridge.configuredPlatform = "ios"
	bridge.appState = "background"
	bridge.appStateAt = time.Now()
	bridge.returnEntry = "dynamic_island"
	bridge.returnEntrySeen = true
	bridge.returnEntryOK = true
	bridge.mu.Unlock()

	req := rt.BackgroundWorkerRequest("Check my calendar.")
	ctx, _ := WithToolError(context.Background())
	if _, err := backgroundTool(t, req, toolBridgeCalendar).Call(ctx, `{"action":"query","from":"2026-12-24T00:00:00+08:00","to":"2026-12-25T00:00:00+08:00"}`); err != nil {
		t.Fatal(err)
	}
	if got := ToolErrorFromContext(ctx); got == nil || got.Code != CodeBridgeNotConnected {
		t.Fatalf("ToolError = %+v, want bridge_not_connected", got)
	}
	if tapped {
		t.Fatal("background read tapped the Dynamic Island")
	}
	if rule := rt.delegationKindRule(context.Background()); strings.Contains(rule, "health data") {
		t.Fatalf("unreachable App: routing rule = %q, want GUI work", rule)
	}
}
