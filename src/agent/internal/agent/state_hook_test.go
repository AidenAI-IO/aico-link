package agent

import (
	"bytes"
	"strings"
	"testing"

	"aico-agent/internal/agent/contextmanager"
	"aico-agent/internal/agent/messages"
	"aico-agent/internal/agent/screen"

	langtools "github.com/tmc/langchaingo/tools"
)

// A worker conversation is not the runtime's shared conversation. Its state
// hook stores the screenshot in the worker transcript and leaves the memory
// document changes pending for the foreground conversation.
func TestWorkerStateHookUsesOnlyItsOwnConversation(t *testing.T) {
	const width, height = 60, 120
	jpegData, err := encodeJPEG(bytes.Repeat([]byte{240, 240, 240}, width*height), width, height, screenshotJPEGQuality)
	if err != nil {
		t.Fatal(err)
	}
	screenshot := &ScreenshotTool{
		client: &fakeScreenshotFrameClient{
			meta: frameMetadata{Width: width, Height: height, PixelFormat: "jpeg", Bytes: uint64(len(jpegData))},
			data: jpegData,
		},
		screen:       &screen.ScreenState{},
		deviceTypeFn: func() string { return "macos" },
	}
	disabled := false
	runtime := NewRuntimeWithDeps(Config{UIGroundingEnabled: &disabled}, nil, nil, &ToolSet{tools: map[string]langtools.Tool{"screenshot": screenshot}}, NewSkillIndex())
	shared, err := contextmanager.NewContextManagerFromMessageList(t.TempDir(), nil)
	if err != nil {
		t.Fatal(err)
	}
	runtime.contextManager = shared
	memoryDocsPendingMu.Lock()
	memoryDocsPending[runtime] = "+ - 用户住在杭州"
	memoryDocsPendingMu.Unlock()
	t.Cleanup(func() {
		memoryDocsPendingMu.Lock()
		delete(memoryDocsPending, runtime)
		memoryDocsPendingMu.Unlock()
	})

	worker, err := contextmanager.NewContextManagerFromMessageList(t.TempDir(), nil)
	if err != nil {
		t.Fatal(err)
	}
	worker.AddAppendMessageHook(runtime.workerStateHook(worker))
	if err := worker.AppendMessage(messages.Message{Role: messages.MessageRoleUser, Content: "open settings"}); err != nil {
		t.Fatal(err)
	}

	state := worker.MessageListDump().Messages[0]
	if state.Role != messages.MessageRoleState || len(state.Attachments) != 1 {
		t.Fatalf("worker state message = %#v, want one screenshot", state)
	}
	if strings.Contains(state.Content, "用户住在杭州") {
		t.Fatalf("worker consumed the foreground memory update: %q", state.Content)
	}
	if len(shared.MessageListDump().Messages) != 0 {
		t.Fatalf("worker turn reached the shared conversation")
	}
	memoryDocsPendingMu.Lock()
	pending := memoryDocsPending[runtime]
	memoryDocsPendingMu.Unlock()
	if pending == "" {
		t.Fatal("foreground memory update was taken by the worker")
	}

	// The foreground hook still delivers the update to its own conversation.
	foreground, err := contextmanager.NewContextManagerFromMessageList(t.TempDir(), nil)
	if err != nil {
		t.Fatal(err)
	}
	foreground.AddAppendMessageHook(runtime.foregroundStateHook(foreground))
	if err := foreground.AppendMessage(messages.Message{Role: messages.MessageRoleUser, Content: "hello"}); err != nil {
		t.Fatal(err)
	}
	if state := foreground.MessageListDump().Messages[0]; !strings.Contains(state.Content, "用户住在杭州") || len(state.Attachments) != 1 {
		t.Fatalf("foreground state message = %#v", state)
	}
}
