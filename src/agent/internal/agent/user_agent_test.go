package agent

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"aico-agent/internal/agent/contextmanager"
	"aico-agent/internal/agent/messages"
	"aico-agent/internal/useragent"
	"github.com/tmc/langchaingo/llms"
)

func TestUserAgentForegroundAndWorkerContextsAreIndependent(t *testing.T) {
	cfg := withTestConfigDir(t, Config{Model: ModelConfig{Provider: "fake"}})
	resolver := &testModelResolver{model: &scriptedModel{responses: []*llms.ContentResponse{contentResponse("user answer"), contentResponse("worker answer")}}}
	r := NewRuntimeWithDeps(cfg, resolver, NewMemoryManager(""), NewBuiltinToolSet(HIDConfig{}, AudioConfig{}, SearchConfig{}, ProxyConfig{}), NewSkillIndex())
	defer r.Close()
	if err := r.initializeUserAgent(); err != nil {
		t.Fatal(err)
	}
	r.ConfigureUserAgent(nil, "Answer conversationally. Delegate device work.")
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
	previous, _ := r.UserAgentStreamIdentity()
	if err := r.ClearMemory(context.Background()); err != nil {
		t.Fatal(err)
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
	r.ConfigureUserAgent(nil, "continue conversation")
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
