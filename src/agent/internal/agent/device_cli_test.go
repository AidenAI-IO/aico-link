package agent

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"image"
	"image/jpeg"
	"io"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"reflect"
	"strings"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"aico-agent/internal/agent/mnk"
	"aico-agent/internal/agent/screen"
	"aico-agent/internal/ble"

	"github.com/tmc/langchaingo/llms"
	"github.com/tmc/langchaingo/schema"
	langtools "github.com/tmc/langchaingo/tools"
)

func TestDirectDeviceCommands(t *testing.T) {
	if directDeviceArgs("device-cli wait --change 1500") == nil || directDeviceArgs("device-cli wait --change") == nil ||
		directDeviceArgs("device-cli wait --change 0; true") != nil || directDeviceArgs("device-cli wait --change 30001") != nil {
		t.Fatal("wait --change must only bypass the shell for a valid literal command")
	}
	for _, command := range []string{"device-cli tap 12 34", "device-cli tap 493 766.5", "device-cli wait", "device-cli wait 0", "device-cli wait 800", "device-cli swipe 500 800 500 300 200", "device-cli open Maps", "device-cli look", "device-cli home"} {
		if directDeviceArgs(command) == nil {
			t.Errorf("expected direct dispatch for %q", command)
		}
	}
	for _, command := range []string{"device-cli", "device-cli wait 30001", "device-cli wait 1; true", "device-cli tap 12 34; true", "device-cli tap 12 $Y", "device-cli open 'Two Words'", "device-cli look --save", "device-cli key --help", "device-cli home\npwd", "device-cli open *", "device-cli look | cat", "device-cli tap 1 1001"} {
		if directDeviceArgs(command) != nil {
			t.Errorf("command must go through shell: %q", command)
		}
	}
}

func TestDeviceCLIShellCapturesRealRequestsNotText(t *testing.T) {
	if _, err := exec.LookPath("curl"); err != nil {
		t.Skip("curl required")
	}
	var frame bytes.Buffer
	if err := jpeg.Encode(&frame, image.NewRGBA(image.Rect(0, 0, 8, 12)), nil); err != nil {
		t.Fatal(err)
	}
	output, _ := json.Marshal(screenshotResult{Width: 8, Height: 12, Data: base64.StdEncoding.EncodeToString(frame.Bytes())})
	shell := &ShellTool{}
	wait := &fakeInternalWaitTool{onWait: func() { t.Error("observation-only shell polled for stability") }}
	rt := &Runtime{tools: &ToolSet{tools: map[string]langtools.Tool{
		"wait_for_stable_screen": wait,
		"screenshot":             deviceCLITestTool{name: "screenshot", output: string(output)},
	}}}
	ctx := context.WithValue(context.Background(), deviceCLIRuntimeKey{}, rt)
	call := func(command string) ToolCallExecutionResult {
		raw, _ := json.Marshal(map[string]string{"command": command})
		return executeToolCall(ctx, ToolCallExecution{Specs: NewToolSpecs([]langtools.Tool{shell}), Action: schema.AgentAction{Tool: "shell", ToolInput: string(raw)}})
	}
	if got := call(`printf 'device-cli look'`); len(got.Result.deviceFrame.ImageBytes) != 0 {
		t.Fatal("stdout triggered screenshot")
	}
	save := call(`curl -fsS -H "Authorization: Bearer $AICO_DEVICE_CLI_TOKEN" -d '["look","--save","--region","0","0","500","500"]' "$AICO_DEVICE_CLI_URL/command"`)
	if save.Result.IsError() || len(save.Result.deviceFrame.ImageBytes) != 0 || !strings.Contains(save.Result.Output, base64.StdEncoding.EncodeToString(frame.Bytes())) {
		t.Fatal("look --save must return the image to the CLI without adding a shell screenshot")
	}
	look := call(`curl -fsS -H "Authorization: Bearer $AICO_DEVICE_CLI_TOKEN" -d '["look","--region","0","0","500","500"]' "$AICO_DEVICE_CLI_URL/command"`)
	if state := deviceCLIStateMessages(look.Result.deviceFrame, look.Result.deviceZoom); look.Result.IsError() || len(state) != 1 || len(state[0].Parts) != 4 {
		t.Fatalf("look --region must attach the shell screenshot and a detail crop: %+v", look.Result)
	}
	got := call(`curl -fsS -H "Authorization: Bearer $AICO_DEVICE_CLI_TOKEN" -d '["wait","0"]' "$AICO_DEVICE_CLI_URL/command" && exit 7`)
	if !got.Result.IsError() || len(got.Result.deviceFrame.ImageBytes) == 0 || len(deviceCLIStateMessages(got.Result.deviceFrame, deviceCLIZoom{})) != 1 {
		t.Fatalf("failed shell discarded accepted observation: %+v", got.Result)
	}
	if got := call(`curl -fsS -d '["look"]' "$AICO_DEVICE_CLI_URL/command"`); !got.Result.IsError() || len(got.Result.deviceFrame.ImageBytes) != 0 {
		t.Fatal("unauthenticated request accepted")
	}
}

func TestUserAgentClassicDeviceCLISharesWorkerPermission(t *testing.T) {
	if _, err := exec.LookPath("curl"); err != nil {
		t.Skip("curl required")
	}
	var frame bytes.Buffer
	if err := jpeg.Encode(&frame, image.NewRGBA(image.Rect(0, 0, 8, 12)), nil); err != nil {
		t.Fatal(err)
	}
	shot := &stubTool{name: "screenshot", output: jsonString(screenshotResult{
		Width: 8, Height: 12, Data: base64.StdEncoding.EncodeToString(frame.Bytes()),
	})}
	rt := &Runtime{tools: &ToolSet{tools: map[string]langtools.Tool{"screenshot": shot}}}
	workerDone, err := rt.devicePermission.acquire(context.Background(), "gui-123")
	if err != nil {
		t.Fatal(err)
	}
	lease := &classicDeviceLease{permission: &rt.devicePermission}
	defer lease.release()
	ctx := context.WithValue(context.Background(), classicDeviceLeaseKey{}, lease)
	ctx = context.WithValue(ctx, deviceCLIRuntimeKey{}, rt)
	call := func(command string) ToolResult {
		return executeToolCall(ctx, ToolCallExecution{
			Specs:  NewToolSpecs([]langtools.Tool{&ShellTool{deviceCLI: true}}),
			Action: schema.AgentAction{Tool: "shell", ToolInput: jsonString(map[string]string{"command": command})},
		}).Result
	}
	if got := call(`printf local`); got.IsError() || got.Output != "local" {
		t.Fatalf("Worker blocked a non-device command: %+v", got)
	}
	const look = `curl -fsS -H "Authorization: Bearer $AICO_DEVICE_CLI_TOKEN" -d '["look"]' "$AICO_DEVICE_CLI_URL/command"; true`
	if got := call("device-cli look"); got.Error == nil || got.Error.Code != CodeDeviceBusy || len(shot.inputs) != 0 {
		t.Fatalf("direct dispatch bypassed the worker lease: %+v", got)
	}
	got := call(look)
	if got.Error == nil || got.Error.Code != CodeDeviceBusy || got.Error.Details["task_id"] != "gui-123" || len(shot.inputs) != 0 {
		t.Fatalf("busy call reached the device or lost the owner: %+v", got)
	}
	workerDone()
	if got := call("device-cli look"); got.IsError() || len(got.deviceFrame.ImageBytes) == 0 || got.Output != "(no output)" {
		t.Fatalf("direct look lost CLI output or screenshot: %+v", got)
	}
	if got := call(look); got.IsError() || len(got.deviceFrame.ImageBytes) == 0 {
		t.Fatalf("Classic could not observe the released device: %+v", got)
	}
	if release, _, _ := rt.devicePermission.tryAcquire("next-worker"); release != nil {
		release()
		t.Fatal("Worker acquired permission between Classic device commands")
	}
	lease.release()
	if release, _, _ := rt.devicePermission.tryAcquire("next-worker"); release == nil {
		t.Fatal("Classic kept permission after the turn ended")
	} else {
		release()
	}
}

func TestDeviceCLIChainCapturesOnlyFinalState(t *testing.T) {
	if _, err := exec.LookPath("curl"); err != nil {
		t.Skip("curl required")
	}
	shot := &stubTool{name: "screenshot"}
	gesture := &stubTool{name: "touch_gesture", output: "ok"}
	text := &stubTool{name: "enter_text", output: "ok"}
	open := &stubTool{name: toolOpenApp, output: "ok"}
	wait := &fakeInternalWaitTool{err: errors.New("polling unavailable"), onWait: func() {
		if len(gesture.inputs) != 2 || len(text.inputs) != 1 || len(open.inputs) != 1 {
			t.Error("polled before the chain ended")
		}
	}}
	shot.callFn = func(context.Context, string) (string, error) {
		if wait.waitCount != 1 {
			t.Errorf("expected one stability check before final capture, got %d", wait.waitCount)
		}
		return terminationPolicyScreenshotObservation(t, 400, 600, image.Rectangle{}), nil
	}
	rt := &Runtime{tools: &ToolSet{tools: map[string]langtools.Tool{
		"wait_for_stable_screen": wait,
		"screenshot":             shot,
		"touch_gesture":          newPostActionScreenshotTool(gesture, shot, 0),
		"enter_text":             newPostActionScreenshotTool(text, shot, 0),
		toolOpenApp:              newPostActionScreenshotTool(open, shot, 0),
	}}}
	ctx := context.WithValue(context.Background(), deviceCLIRuntimeKey{}, rt)
	manager := NewLiveActivityManager(LiveActivityConfig{}, "en-US", nil)
	manager.StartTask("request", "Use phone")
	var nested []RunEvent
	ctx = context.WithValue(ctx, deviceCLIActivityKey{}, func(event RunEvent) {
		nested = append(nested, event)
		manager.UpdateFromRunEvent("request", event)
	})
	var outer []RunEvent
	callback := &runtimeCallbackHandler{eventHandler: func(event RunEvent) {
		outer = append(outer, event)
		manager.UpdateFromRunEvent("request", event)
	}}
	input, _ := json.Marshal(map[string]string{"command": `cli() { curl -fsS -H "Authorization: Bearer $AICO_DEVICE_CLI_TOKEN" -d "$1" "$AICO_DEVICE_CLI_URL/command"; }
 cli '["open","Settings"]' && cli '["tap","200","400"]' && cli '["swipe","500","800","500","300"]' && cli '["type","hello"]' && cli '["look"]' && false && cli '["tap","0","0"]'`})
	got := executeToolCall(ctx, ToolCallExecution{Specs: NewToolSpecs([]langtools.Tool{&ShellTool{}}), Action: schema.AgentAction{Tool: "shell", ToolInput: string(input)}, Callback: callback}).Result
	if !got.IsError() || len(got.deviceCalls) != 5 || got.deviceCalls[3].Input["text"] != "hello" {
		t.Fatalf("expected only the operations before the error: %+v", got.deviceCalls)
	}
	var started []string
	for _, event := range nested {
		if event.Type == runEventToolCall {
			started = append(started, event.ToolName)
		}
		if strings.Contains(event.ToolInput+event.Content, "hello") {
			t.Fatal("typed text leaked into Live Activity")
		}
	}
	if !reflect.DeepEqual(started, []string{toolOpenApp, "touch_gesture", "touch_gesture", "enter_text", "screenshot"}) {
		t.Fatalf("unexpected Live Activity actions: %v", started)
	}
	if len(outer) != 2 || outer[0].ToolName != "shell" || outer[1].ToolName != "shell" {
		t.Fatalf("nested events reached the run stream: %+v", outer)
	}
	if state := manager.Snapshot("request"); state.Display.Stage != LiveActivityStageRecovering || state.Display.Detail != "Problem: Run command" {
		t.Fatalf("expected a display-safe shell failure after successful actions: %+v", state)
	}
	states := deviceCLIStateMessages(got.deviceFrame, deviceCLIZoom{})
	if len(shot.inputs) != 1 || len(states) != 1 || len(states[0].Parts) != 2 {
		t.Fatalf("expected one final capture and attachment: captures=%d, states=%d", len(shot.inputs), len(states))
	}
	_, data, ok := telemetryDataURL(states[0].Parts[1].(llms.ImageURLContent).URL)
	if !ok || !bytes.Equal(data, got.deviceFrame.ImageBytes) || got.deviceFrame.Result.Width != 400 || got.deviceFrame.Result.Height != 600 {
		t.Fatal("expected one unmodified screen, not an annotated sheet")
	}
}

type deviceCLITestTool struct{ name, output string }

func (s deviceCLITestTool) Name() string                                 { return s.name }
func (s deviceCLITestTool) Description() string                          { return "test device tool" }
func (s deviceCLITestTool) Call(context.Context, string) (string, error) { return s.output, nil }

func TestDeviceCLIDragReleasesOnCaptureFailure(t *testing.T) {
	for _, tc := range []struct {
		name       string
		cancel     bool
		useHTTP    bool
		standalone bool
		directTool bool
	}{
		{name: "composite shell"}, {name: "canceled composite shell", cancel: true},
		{name: "composite HTTP", useHTTP: true},
		{name: "split start shell", standalone: true},
		{name: "canceled split start shell", standalone: true, cancel: true},
		{name: "canceled split start HTTP", standalone: true, useHTTP: true, cancel: true},
		{name: "direct tool start", standalone: true, directTool: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			provider := &dragRecoveryProvider{}
			action := &TouchGestureTool{mnkProvider: provider}
			screen := &stubTool{name: "screenshot"}
			screen.callFn = func(context.Context, string) (string, error) {
				if (tc.useHTTP || tc.directTool) && len(screen.inputs) == 1 {
					return terminationPolicyScreenshotObservation(t, 200, 400, image.Rectangle{}), nil
				}
				if len(screen.inputs) == 2 || (!tc.useHTTP && !tc.directTool) {
					if wantHeld := tc.useHTTP || tc.directTool || tc.standalone; provider.dragActive != wantHeld {
						t.Errorf("held contact at capture = %t, want %t", provider.dragActive, wantHeld)
					}
					if tc.cancel {
						cancel()
					}
				}
				return "", errors.New("capture unavailable")
			}
			tool := newPostActionStableScreenshotTool(action, &fakeInternalWaitTool{result: waitStableScreenResult{OK: true, Stable: true}}, screen, 0, ScreenStableDefaults{})
			rt := &Runtime{tools: &ToolSet{tools: map[string]langtools.Tool{"touch_gesture": tool, "screenshot": screen}}}
			server := &Server{runtime: rt}
			args := []string{"drag", "100", "250", "800", "900"}
			if tc.standalone {
				args = []string{"drag-start", "100", "250"}
			}
			if tc.directTool {
				res := executeToolCall(ctx, ToolCallExecution{
					Specs:  NewToolSpecs([]langtools.Tool{tool}),
					Action: schema.AgentAction{Tool: "touch_gesture", ToolInput: `{"type":"drag_start","point":{"x":100,"y":250}}`},
				})
				if !res.Result.IsError() {
					t.Fatal("drag unexpectedly succeeded")
				}
			} else if tc.useHTTP {
				w := httptest.NewRecorder()
				body, _ := json.Marshal(args)
				server.handleDeviceCLIDrag(w, httptest.NewRequest(http.MethodPost, "/api/device-cli/drag", bytes.NewReader(body)).WithContext(ctx))
				var result ToolInvokeResponse
				if err := json.Unmarshal(w.Body.Bytes(), &result); err != nil || !result.IsError {
					t.Fatalf("expected failed drag, got %s", w.Body.String())
				}
			} else {
				capture := &deviceCLICapture{deferObservation: true}
				result, err := executeDeviceCLI(ctx, server, args, capture)
				if err != nil || result.IsError {
					t.Fatalf("shell drag failed before finalizing: %+v, %v", result, err)
				}
				if err := capture.finishShell(ctx, rt, true); err == nil {
					t.Fatal("final capture unexpectedly succeeded")
				}
			}
			wantX, wantY := 100.0, 250.0
			if !tc.standalone && !tc.useHTTP {
				wantX, wantY = 800, 900
			}
			if provider.dragActive || provider.releaseX != wantX || provider.releaseY != wantY {
				t.Fatalf("contact was not released at the expected point: %+v", provider)
			}
		})
	}
}

func TestStandaloneDeviceCLIDragStopsOnUnstableStart(t *testing.T) {
	provider := &dragRecoveryProvider{}
	shot := &stubTool{name: "screenshot", output: terminationPolicyScreenshotObservation(t, 200, 400, image.Rectangle{})}
	gesture := newPostActionStableScreenshotTool(&TouchGestureTool{mnkProvider: provider},
		&fakeInternalWaitTool{result: waitStableScreenResult{OK: true, Stable: false}}, shot, 0, ScreenStableDefaults{})
	s := &Server{runtime: &Runtime{tools: &ToolSet{tools: map[string]langtools.Tool{"touch_gesture": gesture}}}}
	capture := &deviceCLICapture{}
	result, err := executeDeviceCLI(context.Background(), s, []string{"drag", "100", "250", "800", "900"}, capture)
	if err != nil || !result.IsError || len(capture.calls) != 1 || provider.dragActive || provider.releaseX != 100 || provider.releaseY != 250 {
		t.Fatalf("unstable drag must release only at the origin: result=%+v err=%v calls=%+v provider=%+v", result.ToolError, err, capture.calls, provider)
	}
}

func TestDeviceCLIRespectsHeadlessBenchmarkTools(t *testing.T) {
	gesture := &stubTool{name: "touch_gesture", output: "ok"}
	s := &Server{runtime: &Runtime{
		config: Config{Benchmark: BenchmarkConfig{Headless: true, Token: "fixture"}},
		tools:  &ToolSet{tools: map[string]langtools.Tool{"touch_gesture": gesture}},
	}}
	result, err := executeDeviceCLI(context.Background(), s, []string{"tap", "100", "250"}, &deviceCLICapture{deferObservation: true})
	if (err == nil && !result.IsError) || len(gesture.inputs) != 0 {
		t.Fatalf("headless benchmark must not dispatch gesture: error=%q err=%v calls=%v", result.Error, err, gesture.inputs)
	}
}

func TestDeviceCLIDragStartCanBeReleasedFromAnotherShell(t *testing.T) {
	provider := &dragRecoveryProvider{}
	shot := &stubTool{name: "screenshot", output: terminationPolicyScreenshotObservation(t, 200, 400, image.Rectangle{})}
	tool := newPostActionStableScreenshotTool(&TouchGestureTool{mnkProvider: provider}, &fakeInternalWaitTool{result: waitStableScreenResult{OK: true, Stable: true}}, shot, 0, ScreenStableDefaults{})
	s := &Server{runtime: &Runtime{tools: &ToolSet{tools: map[string]langtools.Tool{
		"touch_gesture": tool,
		"screenshot":    shot,
		"keyboard_tap":  &stubTool{name: "keyboard_tap", output: "ok"},
	}}}}
	ctx := context.Background()
	start := deviceCLICapture{deferObservation: true}
	res, err := executeDeviceCLI(ctx, s, []string{"drag-start", "100", "250"}, &start)
	if err != nil || res.IsError || !provider.dragActive || len(shot.inputs) != 0 {
		t.Fatalf("start should leave contact held without a post-action capture: result error=%s err=%v", res.Error, err)
	}
	if err := start.finishShell(ctx, s.runtime, true); err != nil || !provider.dragActive || len(shot.inputs) != 1 {
		t.Fatalf("successful shell must leave its contact held: %v", err)
	}
	policy := NewTerminationPolicy(TerminationPolicyConfig{DeviceNoEffectLimit: 1})
	observe := func(c *deviceCLICapture) TerminationDecision {
		return policy.observeDeviceCLI(&ToolResult{deviceProgress: c.progress, deviceCalls: c.calls, deviceFrame: c.frame})
	}
	observe(&start)
	// The first key can supply a baseline. The next one would hit the limit
	// if the policy forgot the contact at the shell boundary.
	key := func() TerminationDecision {
		t.Helper()
		c := &deviceCLICapture{deferObservation: true}
		if res, err := executeDeviceCLI(ctx, s, []string{"key", "enter"}, c); err != nil || res.IsError {
			t.Fatalf("key failed: %s %v", res.Error, err)
		}
		if err := c.finishShell(ctx, s.runtime, true); err != nil {
			t.Fatal(err)
		}
		return observe(c)
	}
	for range 2 {
		if key().Stop {
			t.Fatal("loop guard stopped before the held contact was released")
		}
	}
	release := &deviceCLICapture{deferObservation: true}
	res, err = executeDeviceCLI(ctx, s, []string{"drag-release", "800", "900"}, release)
	if err != nil || res.IsError || provider.dragActive || provider.releaseX != 800 || provider.releaseY != 900 {
		t.Fatalf("release fail: result error=%s err=%v provider=%+v", res.Error, err, provider)
	}
	if err := release.finishShell(ctx, s.runtime, true); err != nil {
		t.Fatal(err)
	}
	observe(release)
	if d := key(); !d.Stop || d.Reason != StopReasonDeviceNoEffect {
		t.Fatalf("no-effect detection did not resume after release: %+v", d)
	}
	failed := deviceCLICapture{deferObservation: true}
	res, err = executeDeviceCLI(ctx, s, []string{"drag-start", "100", "250"}, &failed)
	if err != nil || res.IsError || !provider.dragActive {
		t.Fatalf("start failed: %s %v", res.Error, err)
	}
	shot.callFn = func(context.Context, string) (string, error) { return "", errors.New("capture unavailable") }
	if err := failed.finishShell(ctx, s.runtime, true); err == nil || provider.dragActive || provider.releaseX != 100 || provider.releaseY != 250 {
		t.Fatalf("failed final capture must release the contact at its origin: %v %+v", err, provider)
	}
	shot.callFn = nil
	policy.ResetForSteer()
	if key().Stop || !key().Stop {
		t.Fatal("no-effect detection did not resume after cleanup")
	}
}

func TestDeviceCLIKeyboardThenMoveIgnoresBothPointerPositions(t *testing.T) {
	before, _ := parseScreenshotObservation(progressTestObservation(t, image.Rect(40, 90, 60, 110)))
	policy := NewTerminationPolicy(TerminationPolicyConfig{DeviceNoEffectLimit: 1})
	policy.observeDeviceCLI(&ToolResult{deviceProgress: deviceCLIProgress{finalJPEG: before.ImageBytes}})
	pointer := &pointerTracker{}
	pointer.set(&normalizedPoint{X: 250, Y: 250})
	shot := &stubTool{name: "screenshot", output: progressTestObservation(t, image.Rect(139, 229, 159, 249))}
	move := newPostActionScreenshotTool(&stubTool{name: "mouse_move", output: "ok"}, shot, 0).(*postActionScreenshotTool).withPointerTracker(pointer)
	s := &Server{runtime: &Runtime{tools: &ToolSet{tools: map[string]langtools.Tool{
		"keyboard_tap": newPostActionScreenshotTool(&stubTool{name: "keyboard_tap", output: "ok"}, shot, 0),
		"mouse_move":   move,
		"screenshot":   shot,
	}}}}
	ctx := context.Background()
	c := &deviceCLICapture{deferObservation: true}
	for _, args := range [][]string{{"key", "enter"}, {"move", "750", "600"}} {
		if res, err := executeDeviceCLI(ctx, s, args, c); err != nil || res.IsError {
			t.Fatalf("%v failed: %s %v", args, res.Error, err)
		}
	}
	if err := c.finishShell(ctx, s.runtime, true); err != nil {
		t.Fatal(err)
	}
	d := policy.observeDeviceCLI(&ToolResult{deviceProgress: c.progress, deviceCalls: c.calls, deviceFrame: c.frame})
	if !d.Stop || d.Reason != StopReasonDeviceNoEffect {
		t.Fatalf("cursor movement alone was treated as progress: %+v", d)
	}
}

func TestDeviceCLITapWaitsBeforeReturning(t *testing.T) {
	gesture := &stubTool{name: "touch_gesture", output: `{"ok":true}`}
	s := &Server{runtime: &Runtime{tools: &ToolSet{tools: map[string]langtools.Tool{"touch_gesture": gesture}}}}
	capture := &deviceCLICapture{deferObservation: true}
	var dispatched time.Time
	gesture.callFn = func(context.Context, string) (string, error) {
		dispatched = time.Now()
		return `{"ok":true}`, nil
	}
	manager := NewLiveActivityManager(LiveActivityConfig{}, "en-US", newTestLogger())
	manager.StartTask("tap-wait", "Tap and wait")
	ctx := context.WithValue(context.Background(), deviceCLIActivityKey{}, func(event RunEvent) {
		manager.UpdateFromRunEvent("tap-wait", event)
	})
	result, err := executeDeviceCLI(ctx, s, []string{"tap", "350", "270"}, capture)
	if err != nil || result.IsError || dispatched.IsZero() || time.Since(dispatched) < 50*time.Millisecond {
		t.Fatalf("tap must settle after dispatch before the next command: %+v, %v", result, err)
	}
	if len(capture.calls) != 1 {
		t.Fatalf("tap delay must not add a device action: %+v", capture.calls)
	}
	if state := manager.Snapshot("tap-wait"); state.Display.Stage != LiveActivityStageObserving || state.Display.Short != "Wait" {
		t.Fatalf("tap settle display = %+v", state.Display)
	}
}

func TestDeviceCLILaunchWaitsForFinalScreen(t *testing.T) {
	for _, tc := range []struct {
		name   string
		luma   []byte
		stable bool
	}{
		{"already still", []byte{80, 80}, true},
		{"app transition", []byte{80, 140, 200, 200}, true},
		{"continuous motion", []byte{80, 140, 200, 80, 140}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				client := &fakeWaitStableFrameClient{}
				for i, y := range tc.luma {
					client.rawFrames = append(client.rawFrames, fakeWaitStableFrame{
						meta: frameMetadata{Seq: uint64(i + 1), Width: 2, Height: 2, PixelFormat: "nv12"},
						data: []byte{y, y, y, y, 128, 128},
					})
				}
				// One quiet comparison is sufficient; continuous motion gets four polls.
				wait := NewWaitStableScreenTool(client, ScreenStableDefaults{
					StableMs: 1, TimeoutMs: int((4 * stableWaitMinPollInterval).Milliseconds()),
				})
				shot := &stubTool{name: "screenshot", callFn: func(context.Context, string) (string, error) {
					if client.rawCalls != len(tc.luma) {
						t.Errorf("captured after %d samples, want %d", client.rawCalls, len(tc.luma))
					}
					return terminationPolicyScreenshotObservation(t, 400, 600, image.Rectangle{}), nil
				}}
				rt := &Runtime{tools: &ToolSet{tools: map[string]langtools.Tool{
					toolOpenApp:  &stubTool{name: toolOpenApp, output: "ok"},
					wait.Name():  wait,
					"screenshot": shot,
				}}}
				capture := &deviceCLICapture{deferObservation: true}
				ctx := context.Background()
				start := time.Now()
				if res, err := executeDeviceCLI(ctx, &Server{runtime: rt}, []string{"open", "Settings"}, capture); err != nil || res.IsError {
					t.Fatalf("launch failed: %+v %v", res, err)
				}
				if err := capture.finishShell(ctx, rt, true); err != nil {
					t.Fatal(err)
				}
				result := capture.frame.Result
				if result.ScreenStable == nil || *result.ScreenStable != tc.stable {
					t.Fatalf("expected screen_stable=%t on final frame", tc.stable)
				}
				if result.StableWaitMs == nil || *result.StableWaitMs != time.Since(start).Milliseconds() {
					t.Fatal("launch should wait only for the stability check")
				}
				if len(shot.inputs) != 1 || len(capture.calls) != 1 {
					t.Fatalf("screenshots=%d, actions=%d", len(shot.inputs), len(capture.calls))
				}
			})
		})
	}
}

func TestDeviceCLIShellFinalCaptureAfterWait(t *testing.T) {
	for _, tc := range []struct {
		name, ms string
		delay    time.Duration
	}{
		{"no delay", "0", 0},
		{"fixed delay", "20", 20 * time.Millisecond},
	} {
		t.Run(tc.name, func(t *testing.T) {
			shot := &stubTool{name: "screenshot", output: terminationPolicyScreenshotObservation(t, 400, 200, image.Rectangle{})}
			s := &Server{runtime: &Runtime{tools: &ToolSet{tools: map[string]langtools.Tool{"screenshot": shot}}}}
			capture := &deviceCLICapture{deferObservation: true}
			ctx := context.Background()
			started := time.Now()
			if got, err := executeDeviceCLI(ctx, s, []string{"wait", tc.ms}, capture); err != nil || got.IsError {
				t.Fatalf("wait failed: %+v, %v", got, err)
			}
			if elapsed := time.Since(started); elapsed < tc.delay {
				t.Fatalf("wait returned after %v, want at least %v", elapsed, tc.delay)
			}
			if len(shot.inputs) != 0 {
				t.Fatal("wait should not capture a frame or dispatch a device tool")
			}
			if len(capture.calls) != 1 || capture.calls[0].Tool != "device_cli_wait" || capture.calls[0].Input["milliseconds"] != tc.delay.Milliseconds() || capture.calls[0].IsError {
				t.Fatalf("expected completed wait evidence, got %+v", capture.calls)
			}
			if err := capture.finishShell(ctx, s.runtime, true); err != nil || capture.frame.Result.Width != 400 || len(shot.inputs) != 1 {
				t.Fatalf("expected one final screenshot, got width %d and %d captures: %v", capture.frame.Result.Width, len(shot.inputs), err)
			}
		})
	}
}

func TestDeviceCLIWaitHonorsCancellation(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Millisecond)
	defer cancel()
	capture := &deviceCLICapture{deferObservation: true}
	if _, err := executeDeviceCLI(ctx, nil, []string{"wait", "30000"}, capture); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("wait error = %v, want context deadline exceeded", err)
	}
	if capture.needsScreenshot {
		t.Fatal("canceled wait should not request a screenshot on its own")
	}
}

func TestDeviceCLICanceledFinalCaptureDoesNotHandOffContact(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	shot := &stubTool{name: "screenshot", callFn: func(context.Context, string) (string, error) {
		cancel()
		return terminationPolicyScreenshotObservation(t, 200, 400, image.Rectangle{}), nil
	}}
	rt := &Runtime{tools: &ToolSet{tools: map[string]langtools.Tool{"screenshot": shot}}}
	released := false
	capture := &deviceCLICapture{deferObservation: true, needsScreenshot: true, drag: compositeDrag{release: func(ctx context.Context) error {
		released = true
		return ctx.Err()
	}}}
	if err := capture.finishShell(ctx, rt, true); !errors.Is(err, context.Canceled) || !released {
		t.Fatalf("canceled final capture must clean up contact: err=%v released=%t", err, released)
	}
}

func TestDeviceCLIRotationRejectionReturnsErrorAndScreenshot(t *testing.T) {
	state := &screen.ScreenState{}
	state.UpdateScreenshot([]byte("seen"), 200, 400)
	shot := &stubTool{name: "screenshot", output: terminationPolicyScreenshotObservation(t, 200, 400, image.Rectangle{})}
	inner := &stubTool{name: "touch_gesture", output: "ok"}
	tool := newPostActionScreenshotTool(inner, shot, 0).(*postActionScreenshotTool).withTurnedScreenGuard(state)
	s := &Server{runtime: &Runtime{tools: &ToolSet{tools: map[string]langtools.Tool{"touch_gesture": tool, "screenshot": shot}}}}
	capture := &deviceCLICapture{deferObservation: true}
	if got, err := executeDeviceCLI(context.Background(), s, []string{"tap", "100", "250"}, capture); err != nil || got.IsError {
		t.Fatalf("first tap should dispatch: error=%q err=%v", got.Error, err)
	}
	shot.output = terminationPolicyScreenshotObservation(t, 400, 200, image.Rectangle{})
	res, err := executeDeviceCLI(context.Background(), s, []string{"tap", "100", "250"}, capture)
	if err != nil || !res.IsError || !actionNotDispatched(res.ToolError) || !strings.Contains(res.Error, "not sent") || len(inner.inputs) != 1 {
		t.Fatalf("expected a skipped action error: error=%q tool error=%+v err=%v calls=%v", res.Error, res.ToolError, err, inner.inputs)
	}
	if len(capture.calls) != 2 || !capture.calls[1].NotDispatched || !capture.calls[1].IsError {
		t.Fatalf("skipped gesture was not recorded correctly: %+v", capture.calls)
	}
	if err := capture.finishShell(context.Background(), s.runtime, false); err != nil || len(capture.frame.ImageBytes) == 0 {
		t.Fatalf("expected final screenshot after rejection: %v", err)
	}

}

func TestDeviceCLIShellRecordsBenchmarkFixtureResultInEpisode(t *testing.T) {
	if _, err := exec.LookPath("curl"); err != nil {
		t.Skip("curl required")
	}
	fixture := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]string
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Error(err)
		}
		if r.URL.Path != "/api/tools/touch_gesture" || r.Header.Get("benchmark-task-id") != "fixture-task" ||
			body["input"] != `{"point":{"x":180,"y":310},"type":"tap"}` {
			t.Errorf("unexpected fixture request %s: %+v", r.URL, body)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"output": `{"ok":true}`})
	}))
	defer fixture.Close()
	shot := terminationPolicyScreenshotObservation(t, 100, 150, image.Rectangle{})
	rt := &Runtime{
		config: Config{Benchmark: BenchmarkConfig{MockTools: true}, EnvironmentBridge: EnvironmentBridgeConfig{
			Enabled: true, Endpoint: fixture.URL, BenchmarkTaskID: "fixture-task",
		}},
		tools: &ToolSet{tools: map[string]langtools.Tool{
			"touch_gesture": mockPolicyTestTool{"touch_gesture"}, // panics if real execution leaks through
			"screenshot":    deviceCLITestTool{name: "screenshot", output: shot},
		}},
	}
	ctx := context.WithValue(context.Background(), deviceCLIRuntimeKey{}, rt)
	input, _ := json.Marshal(map[string]string{"command": `curl -fsS -H "Authorization: Bearer $AICO_DEVICE_CLI_TOKEN" -d '["tap","180","310"]' "$AICO_DEVICE_CLI_URL/command"`})
	got := executeToolCall(ctx, ToolCallExecution{Specs: NewToolSpecs([]langtools.Tool{&ShellTool{}}), Action: schema.AgentAction{Tool: "shell", ToolInput: string(input)}})
	if got.Result.IsError() || len(got.Result.deviceCalls) != 1 || got.Result.deviceCalls[0].IsError || len(got.Result.deviceFrame.ImageBytes) == 0 {
		t.Fatalf("expected one successful fixture tap and a fallback screenshot: %+v", got.Result)
	}
	recorder := NewEpisodeRecorder(MemoryRetrieveRequest{Input: "tap"}, MemoryContext{})
	recorder.RecordExecution(got)
	for _, event := range recorder.Finish("", nil, nil, nil, nil).Events {
		if event.Type != "tool_result" || event.ToolName != "shell" {
			continue
		}
		if event.Metadata["has_screenshot"] != true {
			t.Fatalf("episode did not record screenshot evidence: %+v", event.Metadata)
		}
		raw, err := json.Marshal(event.Metadata["device_cli_calls"])
		if err != nil || !strings.Contains(string(raw), `"tool":"touch_gesture","input":{"point":{"x":180,"y":310},"type":"tap"},"is_error":false`) {
			t.Fatalf("unexpected exported metadata: %s, %v", raw, err)
		}
		return
	}
	t.Fatal("episode did not record shell result")
}

func TestDeviceCLIKeyChordAndMaskedFailure(t *testing.T) {
	if _, err := exec.LookPath("curl"); err != nil {
		t.Skip("curl required")
	}
	keyboard := &cliTestKeyboard{}
	keys := &KeyboardTapTool{mnkProvider: mnk.NewHIDProvider(nil, keyboard, nil, nil, false, "qwerty", nil)}
	shot := &stubTool{name: "screenshot", output: terminationPolicyScreenshotObservation(t, 60, 120, image.Rectangle{})}
	rt := &Runtime{tools: &ToolSet{tools: map[string]langtools.Tool{"keyboard_tap": keys, "screenshot": shot}}}
	ctx := context.WithValue(context.Background(), deviceCLIRuntimeKey{}, rt)
	call := func(command string) ToolResult {
		t.Helper()
		command = `cli() { curl -fsS -H "Authorization: Bearer $AICO_DEVICE_CLI_TOKEN" -d "$1" "$AICO_DEVICE_CLI_URL/command"; }; ` + command
		input, _ := json.Marshal(map[string]string{"command": command})
		return executeToolCall(ctx, ToolCallExecution{Specs: NewToolSpecs([]langtools.Tool{&ShellTool{}}), Action: schema.AgentAction{Tool: "shell", ToolInput: string(input)}}).Result
	}
	if got := call(`cli '["key","meta+a"]' && cli '["key","ctrl+a"]'`); got.IsError() {
		t.Fatalf("valid key chords failed: %s", got.Output)
	}
	want := [][]byte{{8, 0, 4, 0, 0, 0, 0, 0}, make([]byte, 8), {1, 0, 4, 0, 0, 0, 0, 0}, make([]byte, 8)}
	if !reflect.DeepEqual(keyboard.reports, want) {
		t.Fatalf("HID reports=%v; want two simultaneous press-and-release chords", keyboard.reports)
	}
	got := call(`cli '["key","ctrl+not-a-key"]' 2>&1 | cat >/dev/null; printf done`)
	if !got.IsError() || got.Error.Code != CodeInvalidArguments || !strings.Contains(got.Output, `unknown key: "not-a-key"`) || !strings.Contains(got.Output, "done") {
		t.Fatalf("masked keyboard error was lost: %+v", got)
	}
	if len(keyboard.reports) != len(want) || len(got.deviceCalls) != 1 || !got.deviceCalls[0].IsError {
		t.Fatalf("invalid chord was dispatched or not recorded: reports=%v calls=%+v", keyboard.reports, got.deviceCalls)
	}
}

// A pipeline may hide the CLI exit status. The policy must see a persistent
// HID failure even without a screenshot or any error in the shell result.
func TestDeviceCLIStopsOnDisconnectedHID(t *testing.T) {
	opens := 0
	dev := mnk.NewHIDDeviceWithOpener("hid-test", func(string) (io.WriteCloser, error) {
		opens++
		return disconnectedHID{}, nil
	})
	keys := &KeyboardTapTool{mnkProvider: mnk.NewHIDProvider(nil, dev, nil, nil, false, "qwerty", nil)}
	s := &Server{runtime: &Runtime{tools: &ToolSet{tools: map[string]langtools.Tool{"keyboard_tap": keys}}}}
	c := &deviceCLICapture{deferObservation: true}
	res, err := executeDeviceCLI(context.Background(), s, []string{"key", "enter"}, c)
	if err != nil || !res.IsError || opens != 2 {
		t.Fatalf("expected failed HID retry, opens=%d result=%+v err=%v", opens, res, err)
	}
	p := NewTerminationPolicy(DefaultTerminationPolicyConfig())
	decision := p.observeDeviceCLI(&ToolResult{Output: "exit=0", deviceCalls: c.calls})
	if !decision.Stop || decision.Reason != StopReasonHIDDisconnected {
		t.Fatalf("masked HID failure did not stop: %+v calls=%+v", decision, c.calls)
	}
}

type disconnectedHID struct{}

func (disconnectedHID) Write([]byte) (int, error) { return 0, syscall.ESHUTDOWN }
func (disconnectedHID) Close() error              { return nil }

type cliTestKeyboard struct{ reports [][]byte }

func (d *cliTestKeyboard) Write(data []byte) error {
	d.reports = append(d.reports, bytes.Clone(data))
	return nil
}
func (*cliTestKeyboard) Close() {}

func TestDeviceCLILiveActivityPreservesBridgeRecovery(t *testing.T) {
	if _, err := exec.LookPath("curl"); err != nil {
		t.Skip("curl required")
	}
	rt := &Runtime{tools: &ToolSet{}}
	manager := NewLiveActivityManager(LiveActivityConfig{}, "en-US", nil)
	manager.StartTask("request", "Check contacts")
	ctx := context.WithValue(context.Background(), deviceCLIRuntimeKey{}, rt)
	ctx = context.WithValue(ctx, deviceCLIActivityKey{}, func(event RunEvent) {
		state := manager.UpdateFromRunEvent("request", event)
		if strings.Contains(jsonString(state.Display), "Private Name") {
			t.Errorf("private contact query reached Live Activity: %+v", state)
		}
	})
	callback := &runtimeCallbackHandler{eventHandler: func(event RunEvent) {
		manager.UpdateFromRunEvent("request", event)
	}}
	input := jsonString(map[string]any{"command": `curl -fsS -H "Authorization: Bearer $AICO_DEVICE_CLI_TOKEN" -d '["app","contacts","query","--query","Private Name"]' "$AICO_DEVICE_CLI_URL/command" && exit 1`})
	got := executeToolCall(ctx, ToolCallExecution{
		Specs: NewToolSpecs([]langtools.Tool{&ShellTool{}}), Callback: callback,
		Action: schema.AgentAction{Tool: "shell", ToolInput: input},
	}).Result
	if !got.IsError() || len(got.deviceCalls) != 1 || !got.deviceCalls[0].NotDispatched {
		t.Fatalf("expected shell failure with evidence of a rejected Bridge operation: %+v", got)
	}
	state := manager.Snapshot("request")
	if state.Status != LiveActivityStatusNeedsApp || state.Display.Stage != LiveActivityStageWaitingApp {
		t.Fatalf("shell completion must preserve the Bridge recovery prompt: %+v", state)
	}
	if state := manager.CompleteTask("request", "Finished"); state.Status != LiveActivityStatusCompleted {
		t.Fatalf("expected terminal task status: %+v", state)
	}
}

func TestDeviceCLIAppDataRequiresTransportWithoutCapturingScreen(t *testing.T) {
	for _, tc := range []struct {
		name, platform                                       string
		connected, fgs, pip, staleFGS, bleWake, wantDispatch bool
	}{
		{name: "no route"},
		{name: "connected", connected: true, wantDispatch: true},
		{name: "FGS without WebSocket", platform: "android", fgs: true, wantDispatch: true},
		{name: "PiP without WebSocket", platform: "ios", pip: true, wantDispatch: true},
		{name: "BLE Wake without WebSocket", platform: "ios", bleWake: true, wantDispatch: true},
		{name: "expired FGS", platform: "android", fgs: true, staleFGS: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bridge := newTestPhoneBridge(t)
			bridge.platform, bridge.appState, bridge.connected = tc.platform, "background", tc.connected
			bridge.fgsBridgeSeen, bridge.fgsBridgeEnabled, bridge.fgsBridgeAt = tc.fgs, tc.fgs, time.Now()
			bridge.pipBridgeSeen, bridge.pipBridgeEnabled = tc.pip, tc.pip
			if tc.bleWake {
				bridge.bleStatus = func(context.Context) (ble.RuntimeStatus, error) {
					return ble.RuntimeStatus{BackendAvailable: true, Connected: true, WakeSubscriber: true}, nil
				}
			}
			if tc.staleFGS {
				bridge.fgsBridgeAt = time.Now().Add(-time.Minute)
			}
			contacts := &stubTool{name: toolBridgeContacts, output: `{"ok":true,"contacts":[{"name":"Alice"}]}`}
			shot := &stubTool{name: "screenshot"}
			s := &Server{runtime: &Runtime{tools: &ToolSet{phoneBridge: bridge, tools: map[string]langtools.Tool{
				toolBridgeContacts: contacts, "screenshot": shot,
			}}}}
			args := []string{"app", "contacts", "query", "--query", "Alice", "--limit", "5"}
			assertResult := func(result ToolInvokeResponse) {
				t.Helper()
				if tc.wantDispatch {
					if result.IsError || result.Output != contacts.output {
						t.Fatalf("unexpected result: %+v", result)
					}
				} else if !result.IsError || !actionNotDispatched(result.ToolError) || result.ToolError.Code != CodeBridgeNotConnected {
					t.Fatalf("expected bridge connection error before dispatch: %+v", result)
				}
			}
			capture := &deviceCLICapture{deferObservation: true}
			result, err := executeDeviceCLI(context.Background(), s, args, capture)
			if err != nil {
				t.Fatal(err)
			}
			assertResult(result)
			if len(capture.calls) != 1 || capture.calls[0].IsError == tc.wantDispatch || capture.calls[0].NotDispatched == tc.wantDispatch || capture.needsScreenshot {
				t.Fatalf("unexpected shell evidence or capture request: %+v", capture)
			}
			body, _ := json.Marshal(args)
			w := httptest.NewRecorder()
			s.handleDeviceCLIApp(w, httptest.NewRequest(http.MethodPost, "/api/device-cli/app", bytes.NewReader(body)))
			if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &result) != nil {
				t.Fatalf("HTTP response: %d %s", w.Code, w.Body)
			}
			assertResult(result)
			if len(shot.inputs) != 0 || (!tc.wantDispatch && len(contacts.inputs) != 0) || (tc.wantDispatch && len(contacts.inputs) != 2) {
				t.Fatalf("unexpected dispatch: captures=%d, contacts=%v", len(shot.inputs), contacts.inputs)
			}
		})
	}
}

func TestDeviceCLITypeVerifiesAtTappedFieldWithoutRetapping(t *testing.T) {
	var hints []*focusPointArgs
	gesture := &stubTool{name: "touch_gesture", output: "ok"}
	settle := &stubTool{name: "wait_for_stable_screen", output: `{"ok":true,"stable":true,"frames_differed":true}`}
	typing := &stubTool{name: "enter_text", callFn: func(ctx context.Context, _ string) (string, error) {
		hints = append(hints, deviceCLIFocusHint(ctx))
		return `{"ok":true}`, nil
	}}
	s := &Server{runtime: &Runtime{tools: &ToolSet{tools: map[string]langtools.Tool{
		"touch_gesture": gesture, "wait_for_stable_screen": settle, "enter_text": typing,
	}}}}
	capture := &deviceCLICapture{deferObservation: true}
	for _, args := range [][]string{
		{"type", "--at", "120", "340", "hi"},
		{"type", "more"},                      // same field, already settled
		{"swipe", "500", "800", "500", "300"}, // may move focus
		{"type", "again"},
	} {
		if result, err := executeDeviceCLI(context.Background(), s, args, capture); err != nil || result.IsError {
			t.Fatalf("%q: %+v, err=%v", args, result, err)
		}
	}
	// Only the tap of the same type --at may be repeated after an app switch.
	tapped := &focusPointArgs{X: 120, Y: 340, alreadyFocused: true, refocusable: true}
	earlier := &focusPointArgs{X: 120, Y: 340, alreadyFocused: true}
	if len(hints) != 3 || !reflect.DeepEqual(hints[0], tapped) || !reflect.DeepEqual(hints[1], earlier) || hints[2] != nil {
		t.Fatalf("focus hints = %+v, want the tapped field until another UI action", hints)
	}
	if len(gesture.inputs) != 2 || !strings.Contains(gesture.inputs[0], `"x":120`) || strings.Contains(typing.inputs[0], "focus") {
		t.Fatalf("type --at must tap once through the CLI and type without a second tap: gestures=%v typing=%v", gesture.inputs, typing.inputs)
	}
	if len(settle.inputs) != 1 {
		t.Fatalf("only typing right after a tap waits for the field to settle, got %d waits", len(settle.inputs))
	}
}

func TestDeviceCLIFocusAndActionBookkeeping(t *testing.T) {
	gesture := &stubTool{name: "touch_gesture", output: "ok"}
	s := &Server{runtime: &Runtime{tools: &ToolSet{tools: map[string]langtools.Tool{"touch_gesture": gesture}}}}

	// An App data command may switch to the companion app, so it clears the field.
	capture := &deviceCLICapture{deferObservation: true, focus: &focusPointArgs{X: 1, Y: 2}}
	_, _ = executeDeviceCLI(context.Background(), s, []string{"app", "clipboard", "read"}, capture)
	if capture.focus != nil || !capture.focusChanged {
		t.Fatalf("App data command kept the remembered field: %+v", capture.focus)
	}

	// A remembered tap expires by the time of its tap, not of loading or saving.
	var memory deviceCLIFocusMemory
	memory.store(&focusPointArgs{X: 1, Y: 2}, time.Now().Add(-deviceCLIFocusTTL-time.Second))
	if point, _ := memory.load(); point != nil {
		t.Fatalf("expired tap was loaded: %+v", point)
	}
	stale := &deviceCLICapture{focus: &focusPointArgs{X: 1, Y: 2}, focusAt: time.Now().Add(-deviceCLIFocusTTL - time.Second)}
	if stale.currentFocus() != nil {
		t.Fatal("a point that expired during the shell still locates the field")
	}

	// type --at dispatches a tap and the text entry: reserve both before the first.
	full := &deviceCLICapture{deferObservation: true, calls: make([]deviceCLIToolEvidence, maxDeviceCLIActions-1)}
	if _, err := executeDeviceCLI(context.Background(), s, []string{"type", "--at", "1", "2", "x"}, full); err == nil || len(gesture.inputs) != 0 {
		t.Fatalf("type --at exceeded the action limit: err=%v gestures=%v", err, gesture.inputs)
	}

	// look evidence reports the final capture, not the request.
	look := &deviceCLICapture{deferObservation: true}
	if result, err := executeDeviceCLI(context.Background(), s, []string{"look"}, look); err != nil || result.IsError {
		t.Fatalf("look request failed: %+v, err=%v", result, err)
	}
	if err := look.finishShell(context.Background(), s.runtime, true); err == nil || len(look.calls) != 1 || !look.calls[0].IsError {
		t.Fatalf("failed final capture must leave look evidence failed: err=%v calls=%+v", err, look.calls)
	}
}

func TestDeviceCLIDetailCropKeepsItsOwnCaption(t *testing.T) {
	var full, crop bytes.Buffer
	if jpeg.Encode(&full, image.NewRGBA(image.Rect(0, 0, 4, 8)), nil) != nil || jpeg.Encode(&crop, image.NewRGBA(image.Rect(0, 0, 2, 2)), nil) != nil {
		t.Fatal("encode fixture")
	}
	observation := VisualToolObservation{followups: deviceCLIStateMessages(
		visualScreenshotObservation{ImageBytes: full.Bytes(), MIMEType: "image/jpeg"},
		deviceCLIZoom{Region: image.Rect(0, 0, 500, 500), ImageBytes: crop.Bytes(), MIMEType: "image/jpeg"},
	)}
	images := observation.Images()
	if len(images) != 2 ||
		!strings.Contains(images[0].Caption, "Normalize coordinates") || strings.Contains(images[0].Caption, "Detail crop") ||
		!strings.Contains(images[1].Caption, "Detail crop") || strings.Contains(images[1].Caption, "Normalize coordinates") {
		t.Fatalf("each image must carry only its own caption: %+v", images)
	}
}
