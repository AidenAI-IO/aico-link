package agent

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"aico-agent/internal/agenttask"
	"aico-agent/internal/stream"
	langtools "github.com/tmc/langchaingo/tools"
)

type mockPolicyTestTool struct{ name string }

func (t mockPolicyTestTool) Name() string        { return t.name }
func (t mockPolicyTestTool) Description() string { return "native description" }
func (t mockPolicyTestTool) ArgsSchema() map[string]any {
	return objectArgsSchema(map[string]any{"text": stringArgSchema("Text")}, "text")
}
func (t mockPolicyTestTool) Call(context.Context, string) (string, error) {
	panic("native execution must not run")
}

func TestBenchmarkMockToolsRequireExplicitMode(t *testing.T) {
	tools := []langtools.Tool{mockPolicyTestTool{"enter_text"}}
	cfg := Config{EnvironmentBridge: EnvironmentBridgeConfig{Enabled: true, Endpoint: "http://fixture"}, Benchmark: BenchmarkConfig{Token: "token"}}
	if _, wrapped := benchmarkMockTools(cfg, tools)[0].(*benchmarkMockTool); wrapped {
		t.Fatal("mock enabled without explicit mode")
	}
}

func TestBenchmarkMockToolsPreserveSchemasAndRejectFixtureFailures(t *testing.T) {
	fail := false
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/fixture/api/tools/touch_gesture" || r.Header.Get("benchmark-task-id") != "task-1" {
			t.Errorf("unexpected request: %s", r.URL)
		}
		var body map[string]string
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Error(err)
		}
		if body["input"] != `{"type":"tap","point":{"x":180,"y":310}}` {
			t.Errorf("input=%v", body)
		}
		json.NewEncoder(w).Encode(map[string]any{"output": `{"ok":true}`, "is_error": fail, "error": "fixture mismatch"})
	}))
	defer server.Close()
	cfg := Config{EnvironmentBridge: EnvironmentBridgeConfig{Enabled: true, Endpoint: server.URL + "/fixture", BenchmarkTaskID: "task-1"}, Benchmark: BenchmarkConfig{Token: "token", MockTools: true}}
	native := mockPolicyTestTool{"touch_gesture"}
	tools := benchmarkMockTools(cfg, []langtools.Tool{native, mockPolicyTestTool{"shell"}})
	wrapped := tools[0].(*benchmarkMockTool)
	if !reflect.DeepEqual(wrapped.ArgsSchema(), native.ArgsSchema()) || wrapped.Description() != native.Description() {
		t.Fatal("model schema changed")
	}
	if _, ok := tools[1].(*benchmarkMockTool); ok {
		t.Fatal("shell must execute normally")
	}
	for name, mocked := range map[string]bool{
		"keyboard_tap": true, "quick_action": true, "open_url": true, "bridge_notification": true,
		"screenshot": false, "wait_for_stable_screen": false, "recall_memory": false,
	} {
		_, ok := benchmarkMockTools(cfg, []langtools.Tool{mockPolicyTestTool{name}})[0].(*benchmarkMockTool)
		if ok != mocked {
			t.Errorf("%s mocked=%v, want %v", name, ok, mocked)
		}
	}
	input := `{"type":"tap","point":{"x":180,"y":310}}`
	if output, err := wrapped.Call(context.Background(), input); err != nil || output != `{"ok":true}` {
		t.Fatalf("output=%s err=%v", output, err)
	}
	fail = true
	if output, err := wrapped.Call(context.Background(), input); err != nil || output == `{"ok":true}` {
		t.Fatalf("fixture error swallowed: %s %v", output, err)
	}
}

type benchmarkMockTaskRunner func(context.Context, agenttask.Task, string) (string, error)

func (f benchmarkMockTaskRunner) Run(ctx context.Context, task agenttask.Task, prompt string) (string, error) {
	return f(ctx, task, prompt)
}

func TestBenchmarkMockToolsRecordDispatchIDAndSkipQuickActionDiscovery(t *testing.T) {
	var seenDispatches []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenDispatches = append(seenDispatches, r.Header.Get("X-Aico-Benchmark-Dispatch-ID"))
		json.NewEncoder(w).Encode(map[string]any{"output": `{"ok":true}`})
	}))
	defer server.Close()
	cfg := Config{EnvironmentBridge: EnvironmentBridgeConfig{Enabled: true, Endpoint: server.URL}, Benchmark: BenchmarkConfig{Token: "token", MockTools: true}}
	tool := benchmarkMockTools(cfg, []langtools.Tool{mockPolicyTestTool{"quick_action"}})[0]
	recorder := NewCollaborationRecorder("test-clock")
	defer recorder.Close()
	cursor := recorder.Cursor()
	done := make(chan error, 1)
	manager := agenttask.NewManager(benchmarkMockTaskRunner(func(ctx context.Context, _ agenttask.Task, _ string) (string, error) {
		ctx = context.WithValue(ctx, benchmarkToolCallContextKey{}, "call-1")
		for _, payload := range []string{`{"list":true}`, `{"action":"list"}`, `{"action":"home"}`} {
			if _, err := tool.Call(ctx, payload); err != nil {
				done <- err
				return "", err
			}
		}
		done <- nil
		return "ok", nil
	}))
	defer manager.Close()
	manager.SetEventSink(recorder)
	if _, err := manager.Submit(agenttask.Request{Kind: agenttask.KindGUI, Prompt: "home"}); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for mock tool task")
	}
	barrierCtx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if err := recorder.Barrier(barrierCtx); err != nil {
		t.Fatal(err)
	}
	replay, _, unsubscribe := recorder.events.Subscribe(&cursor)
	defer unsubscribe()
	var inputs []stream.Event
	for _, ev := range replay.Events {
		if ev.Kind == "device.input" {
			inputs = append(inputs, ev)
		}
	}
	if len(inputs) != 1 || len(seenDispatches) != 3 || seenDispatches[2] == "" {
		t.Fatalf("expected 1 device.input for non-discovery quick_action, got inputs=%+v dispatches=%v", inputs, seenDispatches)
	}
	payload, _ := inputs[0].Payload.(map[string]any)
	if got, _ := payload["dispatch_id"].(string); got != seenDispatches[2] {
		t.Fatalf("recorded dispatch_id=%q, want header %q (payload=%+v)", got, seenDispatches[2], payload)
	}
}

func TestBenchmarkMockToolsKeepNativePostActionVerification(t *testing.T) {
	base := mockPolicyTestTool{"touch_gesture"}
	native := newPostActionScreenshotTool(base, nil, 0)
	cfg := Config{EnvironmentBridge: EnvironmentBridgeConfig{Enabled: true, Endpoint: "http://fixture"}, Benchmark: BenchmarkConfig{Token: "token", MockTools: true}}
	wrapped, ok := benchmarkMockTools(cfg, []langtools.Tool{native})[0].(*postActionScreenshotTool)
	if !ok || wrapped == native {
		t.Fatal("scripted action lost its post-action verification decorator")
	}
	if _, ok := wrapped.inner.(*benchmarkMockTool); !ok {
		t.Fatal("native device execution still selected")
	}
	if wrapped.Description() != native.Description() || !reflect.DeepEqual(wrapped.ArgsSchema(), base.ArgsSchema()) {
		t.Fatal("model-facing contract changed")
	}
	if native.(*postActionScreenshotTool).inner != langtools.Tool(base) {
		t.Fatal("shared native tool was mutated")
	}
	cfg.Benchmark.MockTools = false
	if got := benchmarkMockTools(cfg, []langtools.Tool{native})[0]; got != native {
		t.Fatal("real-device tool changed")
	}
}

func TestBenchmarkMockRuntimeDispatchesDeviceCLIContactsOverPiP(t *testing.T) {
	pip := false
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/phone-bridge/status" {
			json.NewEncoder(w).Encode(map[string]any{"connected": false, "platform": "ios", "app_state": "background", "pip_bridge_enabled": pip})
			return
		}
		if r.URL.Path != "/api/tools/bridge_contacts" {
			t.Errorf("unexpected path %s", r.URL.Path)
		}
		json.NewEncoder(w).Encode(map[string]any{"output": `{"ok":true,"contacts":[{"name":"Biden"}]}`})
	}))
	defer server.Close()
	cfg := Config{InputMode: "realtime", EnvironmentBridge: EnvironmentBridgeConfig{Enabled: true, Endpoint: server.URL}, Benchmark: BenchmarkConfig{Token: "token", MockTools: true}}
	runtime := newRuntimeWithTextEntryToolsWithConfig(cfg)
	bridge := NewPhoneBridgeProxy(server.URL, "task-1", nil)
	t.Cleanup(func() { bridge.queue.Stop() })
	runtime.tools.RegisterPhoneBridge(bridge)
	serverTool := &Server{runtime: runtime}
	args := []string{"app", "contacts", "query", "--query", "Biden"}
	call := func() ToolInvokeResponse {
		t.Helper()
		result, err := executeDeviceCLI(context.Background(), serverTool, args, &deviceCLICapture{})
		if err != nil {
			t.Fatal(err)
		}
		return result
	}
	if result := call(); !result.IsError || !actionNotDispatched(result.ToolError) {
		t.Fatalf("expected route rejection without PiP: %+v", result)
	}
	pip = true
	if result := call(); result.IsError || result.Output != `{"ok":true,"contacts":[{"name":"Biden"}]}` {
		t.Fatalf("expected mock contacts query over PiP: %+v", result)
	}
}

func TestBenchmarkHeadlessToolsExcludeDeviceServices(t *testing.T) {
	tools := []langtools.Tool{mockPolicyTestTool{"screenshot"}, mockPolicyTestTool{"touch_gesture"}, mockPolicyTestTool{"wait_for_stable_screen"}, mockPolicyTestTool{"bridge_contacts"}, mockPolicyTestTool{"shell"}, mockPolicyTestTool{toolReadImage}, mockPolicyTestTool{"recall_device_memory"}}
	cfg := Config{Benchmark: BenchmarkConfig{Token: "token", Headless: true}}
	filtered := benchmarkHeadlessTools(cfg, tools)
	if len(filtered) != 3 || filtered[0].Name() != "shell" || filtered[1].Name() != toolReadImage || filtered[2].Name() != "recall_device_memory" {
		t.Fatalf("headless tools = %v", filtered)
	}
	cfg.Benchmark.Headless = false
	if len(benchmarkHeadlessTools(cfg, tools)) != len(tools) {
		t.Fatal("normal catalog changed")
	}
}

func TestHeadlessBenchmarkGuidanceKeepsLocalImagesAndShellSessions(t *testing.T) {
	cfg := Config{Instruction: defaultInstruction, Benchmark: BenchmarkConfig{Token: "fixture", Headless: true}}
	index := NewSkillIndex()
	index.skills["device-cli"] = &SkillDefinition{Name: "device-cli", Description: "Control a device", Instructions: "Tap a button."}
	index.skills["charts"] = &SkillDefinition{Name: "charts", Description: "Draw a chart"}
	tools := &ToolSet{tools: map[string]langtools.Tool{"shell": &ShellTool{}, toolReadImage: NewReadImageTool()}}
	rt := NewRuntimeWithDeps(cfg, nil, nil, tools, index)
	t.Cleanup(func() { _ = rt.Close() })
	profile := rt.buildAgentProfile(rt.skills, rt.AvailableTools(), "")
	for _, prompt := range []string{profile.SystemPrompt, rt.WorkerSystemPrompt()} {
		if strings.Contains(prompt, "device-cli") || !strings.Contains(prompt, "charts") || !strings.Contains(prompt, toolReadImage) {
			t.Fatalf("headless prompt does not match the available tools:\n%s", prompt)
		}
	}
	if strings.Contains(rt.buildAgentProfile(rt.skills, nil, "").SystemPrompt, toolReadImage) {
		t.Error("prompt recommends an unavailable image tool")
	}
	specs := NewToolSpecs(profile.Tools)
	for _, name := range []string{"shell", toolReadImage} {
		spec, ok := specs.Lookup(name)
		if !ok {
			t.Fatalf("lost local tool %q", name)
		}
		schema := jsonString(spec.Tool.(structuredInputTool).ArgsSchema())
		if strings.Contains(spec.Description+schema, "device-cli") || strings.Contains(spec.Description, "AICO_SCREENSHOT") {
			t.Errorf("%s still advertises device control", name)
		}
		if name == "shell" && !strings.Contains(schema, "session_id") {
			t.Error("headless shell lost session support")
		}
	}
}
