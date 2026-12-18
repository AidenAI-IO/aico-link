package agent

import (
	"context"
	"fmt"
	"image"
	"strings"
	"testing"

	"aico-agent/internal/agent/messages"
	"aico-agent/internal/agent/screen"

	"github.com/tmc/langchaingo/llms"
	langtools "github.com/tmc/langchaingo/tools"
)

func TestAgentLoopStopsUnresponsiveDeviceCLI(t *testing.T) {
	state := &screen.ScreenState{}
	state.UpdateScreenshot([]byte("seen"), 200, 400)
	shot := &stubTool{name: "screenshot", output: terminationPolicyScreenshotObservation(t, 200, 400, image.Rectangle{})}
	gesture := &stubTool{name: "touch_gesture", output: "ok"}
	rt := &Runtime{tools: &ToolSet{tools: map[string]langtools.Tool{
		"screenshot":    shot,
		"touch_gesture": newPostActionScreenshotTool(gesture, shot, 0).(*postActionScreenshotTool).withTurnedScreenGuard(state),
	}}}
	// Replay a model that ignores the warning, changes coordinates and adds waits.
	commands := [][]string{
		{"tap", "734", "618"}, {"wait", "0"}, {"tap", "736", "617"},
		{"look"}, {"long-press", "734", "617"}, {"tap", "736", "618"},
	}
	model := &scriptedModel{}
	for i, args := range commands {
		input := jsonString(map[string]string{"command": "device-cli " + strings.Join(args, " ")})
		model.responses = append(model.responses, toolCallResponse(fmt.Sprint(i), "shell", input))
	}
	model.responses = append(model.responses, contentResponse("Unexpected continuation"))
	shell := &stubTool{name: "shell"}
	shell.callFn = func(ctx context.Context, _ string) (string, error) {
		c := ctx.Value(deviceCLICaptureKey{}).(*deviceCLICapture)
		c.deferObservation = true
		if res, err := executeDeviceCLI(ctx, &Server{runtime: rt}, commands[len(shell.inputs)-1], c); err != nil || res.IsError {
			t.Fatalf("CLI dispatch failed: %v %v", err, res.Error)
		}
		return "(no output)", c.finishShell(ctx, rt, true)
	}
	manager, err := freshNewContextManager("system", "open app", nil, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	loop := NewAgentLoop(model, RoleProfile{Tools: []langtools.Tool{shell}}, 10, nil, nil, manager)
	answer, err := loop.Run(context.WithValue(context.Background(), deviceCLIRuntimeKey{}, rt), "open app")
	if got, want := len(shot.inputs), len(commands)+len(gesture.inputs); got != want {
		t.Fatalf("got %d screenshots, want %d including orientation baselines", got, want)
	}
	if err != nil || model.callCount != len(commands) || len(gesture.inputs) != 4 || !strings.Contains(answer, "touch mode") {
		t.Fatalf("calls=%d gestures=%d answer=%q err=%v", model.callCount, len(gesture.inputs), answer, err)
	}
	warnings := 0
	for _, notice := range collectMessagesByRole(manager.MessageListDump().Messages, messages.MessageRoleNotice) {
		if strings.Contains(notice.Content, "Loop guard:") {
			warnings++
		}
	}
	if warnings != 1 {
		t.Fatalf("got %d warnings, want one", warnings)
	}
}

type loopGuardEchoTool struct {
	output string
}

func (t *loopGuardEchoTool) Name() string        { return "touch_gesture" }
func (t *loopGuardEchoTool) Description() string { return "echo gesture" }
func (t *loopGuardEchoTool) Call(context.Context, string) (string, error) {
	return t.output, nil
}

type loopToolExecutionHookRecorder struct {
	beforeCalls     int
	afterCalls      int
	afterSawSummary bool
}

func (r *loopToolExecutionHookRecorder) BeforeToolCall(context.Context, ToolCall) (ToolResult, bool) {
	r.beforeCalls++
	return ToolResult{}, true
}

func (r *loopToolExecutionHookRecorder) AfterToolCall(_ context.Context, _ ToolCall, result ToolResult) ToolResult {
	r.afterCalls++
	r.afterSawSummary = result.Summary != ""
	return result
}

func TestAgentLoopCombinesTerminationPolicyWithToolExecutionHooks(t *testing.T) {
	t.Parallel()

	model := &scriptedModel{responses: []*llms.ContentResponse{
		toolCallResponse("call-1", "touch_gesture", `{"type":"tap"}`),
		contentResponse("Done"),
	}}
	manager, err := freshNewContextManager("system", "tap once", nil, t.TempDir())
	if err != nil {
		t.Fatalf("freshNewContextManager() error = %v", err)
	}
	recorder := &loopToolExecutionHookRecorder{}
	factoryCalls := 0
	loop := NewAgentLoop(
		model,
		RoleProfile{Tools: []langtools.Tool{&loopGuardEchoTool{output: "ok"}}},
		10,
		nil,
		nil,
		manager,
	)
	loop.toolExecutionHookFactory = func() toolExecutionHookHandler {
		factoryCalls++
		return recorder
	}
	loop.TerminationPolicy = NewTerminationPolicy(TerminationPolicyConfig{
		RepeatActionLimit:       100,
		SameResultLimit:         100,
		SoftNoticeStallScore:    100,
		RestrictToolsStallScore: 100,
		TerminateStallScore:     100,
	})

	output, err := loop.Run(context.Background(), "tap once")
	if err != nil {
		t.Fatalf("Run() error = %v", err)
	}
	if output != "Done" {
		t.Fatalf("output = %q, want Done", output)
	}
	if factoryCalls != 1 || recorder.beforeCalls != 1 || recorder.afterCalls != 1 {
		t.Fatalf("hook calls = factory:%d before:%d after:%d, want 1/1/1", factoryCalls, recorder.beforeCalls, recorder.afterCalls)
	}
	if !recorder.afterSawSummary {
		t.Fatal("custom after hook should observe DefaultAfterToolCall normalization")
	}
}

func TestAgentLoopPersistsSoftNoticeInContext(t *testing.T) {
	t.Parallel()

	screen := terminationPolicyScreenshotObservation(t, 200, 400, image.Rectangle{})
	model := &scriptedModel{responses: []*llms.ContentResponse{
		toolCallResponse("call-1", "touch_gesture", `{"type":"swipe","start":{"x":500,"y":800},"direction":"up"}`),
		toolCallResponse("call-2", "touch_gesture", `{"type":"swipe","start":{"x":500,"y":800},"direction":"up"}`),
		contentResponse("I will change strategy."),
	}}
	manager, err := freshNewContextManager("system", "swipe until done", nil, t.TempDir())
	if err != nil {
		t.Fatalf("freshNewContextManager() error = %v", err)
	}
	loop := NewAgentLoop(
		model,
		RoleProfile{Tools: []langtools.Tool{&loopGuardEchoTool{output: screen}}},
		10,
		nil,
		nil,
		manager,
	)
	loop.TerminationPolicy = NewTerminationPolicy(DefaultTerminationPolicyConfig())

	output, err := loop.Run(context.Background(), "swipe until done")
	if err != nil {
		t.Fatalf("Run() error = %v", err)
	}
	if output != "I will change strategy." {
		t.Fatalf("output = %q", output)
	}
	if got := countLoopGuardNotices(model.messages[2]); got != 1 {
		t.Fatalf("loop-guard notice count in deciding prompt = %d, want 1", got)
	}
	notices := collectMessagesByRole(manager.MessageListDump().Messages, messages.MessageRoleNotice)
	if len(notices) != 1 {
		t.Fatalf("persisted notice count = %d, want 1; messages=%#v", len(notices), manager.MessageListDump().Messages)
	}
	if strings.Contains(notices[0].Content, "<notice>") || !strings.Contains(notices[0].Content, "Loop guard: the same UI action was repeated and the screen stayed identical.") {
		t.Fatalf("persisted notice = %#v", notices[0])
	}
}

// Repeating the same UI action on an identical screen gives the model a notice.
func TestAgentLoopContinuesRepeatedIdenticalUIAction(t *testing.T) {
	t.Parallel()

	screen := terminationPolicyScreenshotObservation(t, 200, 400, image.Rectangle{})
	model := &scriptedModel{responses: []*llms.ContentResponse{
		toolCallResponse("call-1", "touch_gesture", `{"type":"swipe","start":{"x":500,"y":800},"direction":"up"}`),
		toolCallResponse("call-2", "touch_gesture", `{"type":"swipe","start":{"x":500,"y":800},"direction":"up"}`),
		toolCallResponse("call-3", "touch_gesture", `{"type":"swipe","start":{"x":500,"y":800},"direction":"up"}`),
		toolCallResponse("call-4", "touch_gesture", `{"type":"swipe","start":{"x":500,"y":800},"direction":"up"}`),
		contentResponse("Done after the notice."),
	}}
	manager, err := freshNewContextManager("system", "swipe until done", nil, t.TempDir())
	if err != nil {
		t.Fatalf("freshNewContextManager() error = %v", err)
	}
	tool := &loopGuardEchoTool{output: screen}
	loop := NewAgentLoop(model, RoleProfile{Tools: []langtools.Tool{tool}}, 10, nil, nil, manager)
	loop.TerminationPolicy = NewTerminationPolicy(DefaultTerminationPolicyConfig())

	output, err := loop.Run(context.Background(), "swipe until done")
	if err != nil {
		t.Fatalf("Run() error = %v", err)
	}
	if output != "Done after the notice." || model.callCount != 5 {
		t.Fatalf("output = %q, model calls = %d, want continuation through the final response", output, model.callCount)
	}
	notices := collectMessagesByRole(manager.MessageListDump().Messages, messages.MessageRoleNotice)
	if len(notices) != 1 {
		t.Fatalf("persisted notices = %d, want one warning", len(notices))
	}
	if !strings.Contains(notices[0].Content, "Loop guard: the same UI action was repeated and the screen stayed identical.") {
		t.Fatalf("warning notice = %#v", notices[0])
	}
}

func TestAgentLoopBudgetExhaustionReturnsGracefulStop(t *testing.T) {
	t.Parallel()

	model := &scriptedModel{responses: []*llms.ContentResponse{
		toolCallResponse("call-1", "touch_gesture", `{"type":"swipe","start":{"x":500,"y":800},"direction":"up"}`),
		toolCallResponse("call-2", "touch_gesture", `{"type":"swipe","start":{"x":500,"y":800},"direction":"up"}`),
	}}
	screen := `{"width":100,"height":100,"format":"jpeg","data":"screen-1"}`
	manager, err := freshNewContextManager("system", "keep going", nil, t.TempDir())
	if err != nil {
		t.Fatalf("freshNewContextManager() error = %v", err)
	}

	loop := NewAgentLoop(
		model,
		RoleProfile{Tools: []langtools.Tool{&loopGuardEchoTool{output: screen}}},
		1,
		nil,
		nil,
		manager,
	)
	loop.TerminationPolicy = NewTerminationPolicy(TerminationPolicyConfig{
		RepeatActionLimit: 99,
		SameResultLimit:   99,
	})

	output, err := loop.Run(context.Background(), "keep going")
	if err != nil {
		t.Fatalf("Run() error = %v", err)
	}
	if !strings.Contains(output, "budget_exceeded") {
		t.Fatalf("output = %q, want budget exhaustion message", output)
	}
}

func TestAgentLoopReturnsContextErrorBeforeGracefulStop(t *testing.T) {
	t.Parallel()

	model := &scriptedModel{responses: roleDirectResponses("should not be called")}
	manager, err := freshNewContextManager("system", "stop", nil, t.TempDir())
	if err != nil {
		t.Fatalf("freshNewContextManager() error = %v", err)
	}
	loop := NewAgentLoop(
		model,
		RoleProfile{},
		10,
		nil,
		nil,
		manager,
	)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	output, err := loop.Run(ctx, "stop")
	if err != context.Canceled {
		t.Fatalf("Run() error = %v, want context.Canceled", err)
	}
	if output != "" {
		t.Fatalf("output = %q, want empty output", output)
	}
	if model.callCount != 0 {
		t.Fatalf("model call count = %d, want 0", model.callCount)
	}
}

func countLoopGuardNotices(messages []llms.MessageContent) int {
	var notices int
	for _, message := range messages {
		for _, part := range message.Parts {
			text, ok := part.(llms.TextContent)
			if ok && strings.Contains(text.Text, "Loop guard:") {
				notices++
			}
		}
	}
	return notices
}

func collectMessagesByRole(messageList []messages.Message, role messages.MessageRole) []messages.Message {
	var result []messages.Message
	for _, message := range messageList {
		if message.Role == role {
			result = append(result, message)
		}
	}
	return result
}
