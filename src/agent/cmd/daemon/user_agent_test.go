package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"aico-agent/internal/agent"
	"aico-agent/internal/agent/agentpath"
	"aico-agent/internal/agent/contextmanager"
	"aico-agent/internal/agent/messages"
	"aico-agent/internal/agenttask"
	"aico-agent/internal/eventqueue"
)

type userAgentRunnerFunc func(context.Context, string) (string, error)

func (f userAgentRunnerFunc) Run(ctx context.Context, _ agenttask.Task, input string) (string, error) {
	return f(ctx, input)
}

func TestUserAgentClassicSendsSpeechProtocolToMainModel(t *testing.T) {
	const transcript = "你在吗"
	const spoken = "在的。"
	const visible = "有什么需要我做的吗？"
	const previousQuestion = "你好"
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		var body struct {
			Messages []struct {
				Role    string `json:"role"`
				Content string `json:"content"`
			} `json:"messages"`
		}
		if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
			t.Errorf("decode model request: %v", err)
			http.Error(w, "invalid request", http.StatusBadRequest)
			return
		}
		output := visible
		keptHistory := false
		for _, message := range body.Messages {
			if message.Role == "system" && strings.Contains(message.Content, "begin with exactly one <tts>...</tts> block") {
				output = "<tts>" + spoken + "</tts>" + visible
			}
			if message.Role == "user" && message.Content == previousQuestion {
				keptHistory = true
			}
		}
		if !keptHistory {
			t.Error("Classic request dropped the existing conversation")
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id": "test", "object": "chat.completion",
			"choices": []any{map[string]any{
				"index": 0, "finish_reason": "stop",
				"message": map[string]any{"role": "assistant", "content": output},
			}},
		})
	}))
	defer provider.Close()

	cfg := agent.DefaultConfig()
	cfg.ConfigDir = t.TempDir()
	cfg.InputMode, cfg.Locale = "stt", "zh-CN"
	cfg.Model = agent.ModelConfig{
		Provider: "openai", Model: "test", APIKey: "test-key",
		BaseURL: provider.URL + "/v1", APIMode: "chat_completions",
		ContextWindow: 32768, ModelMaxOutputTokens: 1024,
	}
	// A saved Classic conversation may still carry the old Realtime prompt.
	folder := agentpath.UserContextManagerSessionFolder(cfg.ConfigDir)
	manager, err := contextmanager.NewContextManager(folder, agent.DefaultRealtimeVoiceInstructions)
	if err != nil {
		t.Fatal(err)
	}
	if err := manager.AppendMessages([]messages.Message{
		{Role: messages.MessageRoleUser, Content: previousQuestion},
		{Role: messages.MessageRoleAssistant, Content: "你好！"},
	}); err != nil {
		t.Fatal(err)
	}
	runtime, err := agent.NewUserAgent(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer runtime.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	result, err := runtime.Run(ctx, agent.RunRequest{Turn: agent.TurnInput{
		Modality: agent.TurnModalitySTT, InputText: transcript, Transcript: transcript,
	}})
	if err != nil {
		t.Fatal(err)
	}
	if got := result.SpokenTextForConfig(cfg); got != spoken {
		t.Fatalf("Classic reply speech = %q, want only %q (wire reply %q)", got, spoken, result.Output)
	}
}

func TestUserAgentModeSwitchPreservesRunningWorker(t *testing.T) {
	cfg := agent.DefaultConfig()
	cfg.ConfigDir = t.TempDir()
	cfg.InputMode = "stt"
	cfg.Model.Provider, cfg.Model.Model = "fake", "fake"
	cfg.QuickCapture.Enabled = new(bool)
	r, err := agent.NewUserAgent(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	s := agent.NewServer(r, ":0")
	defer s.Close()
	started, release := make(chan struct{}), make(chan struct{})
	tasks := agenttask.NewManager(userAgentRunnerFunc(func(ctx context.Context, _ string) (string, error) {
		close(started)
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-release:
			return "completed after switch", nil
		}
	}))
	c := newInputLifecycle(r, s)
	c.classicVoiceDisabled = true
	c.tasks = tasks
	r.SetWorkerTasks(tasks)
	s.SetAgentTasks(tasks)
	c.runVoice = func(_ agent.Config, _ *agent.AudioDialog, shutdown chan os.Signal, stop <-chan struct{}) {
		select {
		case <-shutdown:
		case <-stop:
		}
	}
	if err := c.Start(cfg); err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	r.SetConfigPreparer(c.Prepare)
	task, err := tasks.Create("independent work")
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("Worker did not start")
	}
	next := cfg
	next.InputMode = "realtime"
	next.VoiceModel.Provider = "openai"
	if err := r.ApplyConfigSnapshot(next); err != nil {
		t.Fatal(err)
	}
	if current, ok := tasks.Query(task.ID); !ok || current.Status != agenttask.StatusRunning {
		t.Fatalf("Worker ended with old input loop: %#v", current)
	}
	if c.tasks != tasks || r.WorkerTasks() != tasks {
		t.Fatal("mode switch replaced Worker service")
	}
	close(release)
	deadline := time.After(time.Second)
	for {
		current, _ := tasks.Query(task.ID)
		if current.Status == agenttask.StatusCompleted {
			if current.Result != "completed after switch" {
				t.Fatal(current.Result)
			}
			break
		}
		select {
		case <-deadline:
			t.Fatalf("Worker did not complete: %#v", current)
		case <-time.After(time.Millisecond):
		}
	}
}

func TestUserAgentModeSwitchReleasesIdleRealtimeTextConnection(t *testing.T) {
	cfg := agent.DefaultConfig()
	cfg.ConfigDir = t.TempDir()
	cfg.InputMode = "realtime"
	cfg.Model.Provider, cfg.Model.Model = "fake", "fake"
	cfg.QuickCapture.Enabled = new(bool)
	r, err := agent.NewUserAgent(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	s := agent.NewServer(r, ":0")
	defer s.Close()
	c := newInputLifecycle(r, s)
	c.classicVoiceDisabled = true
	started := make(chan *agent.RealtimeVoiceSession, 1)
	c.runVoice = func(_ agent.Config, _ *agent.AudioDialog, shutdown chan os.Signal, _ <-chan struct{}) {
		voice := s.ClaimRealtimeVoiceSession(cfg, agent.RealtimeAudioRouteText)
		defer s.EndRealtimeVoiceSession(voice, "")
		started <- voice
		select {
		case <-voice.StopRequested():
		case <-shutdown:
		}
	}
	if err := c.Start(cfg); err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("text provider connection did not start")
	}
	next := cfg
	next.InputMode = "stt"
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	finish, err := c.Prepare(ctx, next)
	if err != nil {
		t.Fatal(err)
	}
	finish(true)
	if c.cfg.InputModeOrDefault() != "stt" {
		t.Fatal("replacement Classic loop was not published")
	}
}

func TestUserAgentUsesExistingQueueAndActionSchemaInBothModes(t *testing.T) {
	cfg := agent.DefaultConfig()
	cfg.ConfigDir = t.TempDir()
	cfg.Model.Provider = "fake"
	cfg.Model.Model = "fake"
	cfg.QuickCapture.Enabled = new(bool)
	runtime, err := agent.NewUserAgent(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer runtime.Close()
	server := agent.NewServer(runtime, ":0")
	defer server.Close()
	lifecycle := newInputLifecycle(runtime, server)
	lifecycle.classicVoiceDisabled = true
	lifecycle.runVoice = func(_ agent.Config, _ *agent.AudioDialog, shutdown chan os.Signal, stop <-chan struct{}) {
		select {
		case <-shutdown:
		case <-stop:
		}
	}
	if err := lifecycle.Start(cfg); err != nil {
		t.Fatal(err)
	}
	defer lifecycle.Close()
	tasks := lifecycle.tasks
	queue := tasks.DeliveryQueue()
	if queue == nil {
		t.Fatal("daemon did not reuse the existing EventQueue")
	}
	var classicAction map[string]any
	for _, tool := range classicTaskTools(runtime, tasks) {
		if tool.Name() == realtimeResponseUserActionTool {
			classicAction = tool.(classicTaskTool).ArgsSchema()
		}
	}
	next := cfg
	next.InputMode = "realtime"
	next.VoiceModel.UseBackendAgent = false
	var realtimeAction map[string]any
	for _, definition := range realtimeVoiceToolDefinitions(next, runtime) {
		if definition.Name == realtimeResponseUserActionTool {
			if err := json.Unmarshal(definition.Parameters, &realtimeAction); err != nil {
				t.Fatal(err)
			}
		}
	}
	if classicAction == nil || !reflect.DeepEqual(classicAction, realtimeAction) {
		t.Fatalf("Classic and Realtime must share the same Worker continuation schema, got %v and %v", classicAction, realtimeAction)
	}
	// Equality alone would accept both adapters losing the same field.
	properties, _ := classicAction["properties"].(map[string]any)
	required, _ := classicAction["required"].([]any)
	for _, field := range []string{"action_id", "goal_revision"} {
		if _, ok := properties[field]; !ok || !slices.Contains(required, any(field)) {
			t.Errorf("continuation requires %s", field)
		}
	}
	if lifecycle.tasks != tasks || tasks.DeliveryQueue() != queue {
		t.Fatal("engine selection replaced the task queue")
	}
}

func TestUserAgentTaskDeliveryRecoversAfterReopenFailure(t *testing.T) {
	for _, reset := range []bool{false, true} {
		t.Run(map[bool]string{false: "history clear", true: "failed reset"}[reset], func(t *testing.T) {
			cfg := agent.DefaultConfig()
			cfg.ConfigDir = t.TempDir()
			cfg.InputMode = "realtime"
			cfg.Model.Provider, cfg.Model.Model = "fake", "fake"
			cfg.QuickCapture.Enabled = new(bool)
			r, err := agent.NewUserAgent(cfg)
			if err != nil {
				t.Fatal(err)
			}
			defer r.Close()
			s := agent.NewServer(r, ":0")
			defer s.Close()
			c := newInputLifecycle(r, s)
			c.newDialog = func(agent.Config) (*agent.AudioDialog, error) { return nil, nil }
			started := make(chan struct{}, 3)
			c.runVoice = func(_ agent.Config, _ *agent.AudioDialog, shutdown chan os.Signal, _ <-chan struct{}) {
				started <- struct{}{}
				<-shutdown
			}
			if err := c.Start(cfg); err != nil {
				t.Fatal(err)
			}
			defer c.Close()
			select {
			case <-started:
			case <-time.After(time.Second):
				t.Fatal("input did not start")
			}
			old := c.tasks
			path := agentpath.RealtimeEventQueueFile(cfg.ConfigDir)
			failed := errors.New("reset incomplete")
			breakReopen := func(context.Context) error {
				if err := os.WriteFile(path, []byte("invalid queue"), 0600); err != nil {
					t.Fatal(err)
				}
				if reset {
					return failed
				}
				return nil
			}
			if reset {
				err = c.handoffReset(context.Background(), breakReopen)
			} else {
				err = c.clearHistory(context.Background(), breakReopen)
			}
			if err == nil {
				t.Fatal("reopen failure was hidden")
			}
			if reset && !errors.Is(err, failed) {
				t.Fatalf("reset error lost: %v", err)
			}
			c.mu.Lock()
			stale := c.tasks != nil || r.WorkerTasks() != nil
			c.mu.Unlock()
			if stale {
				t.Fatal("closed task manager remains installed")
			}
			if err := os.Remove(path); err != nil {
				t.Fatal(err)
			}
			select {
			case <-started:
			case <-time.After(3 * time.Second):
				t.Fatal("input did not recover automatically")
			}
			// The process-lifetime manager is rebound with a reopened queue.
			c.mu.Lock()
			recovered := c.tasks == old && c.tasks.DeliveryQueue() != nil && r.WorkerTasks() == c.tasks
			c.mu.Unlock()
			if !recovered {
				t.Fatal("task service was not rebound")
			}
		})
	}
}

func TestClassicTaskReportRetriesAckWithoutDuplicatingNotice(t *testing.T) {
	cfg := agent.DefaultConfig()
	cfg.ConfigDir = t.TempDir()
	cfg.InputMode = "stt"
	cfg.Model.Provider, cfg.Model.Model = "fake", "fake"
	r, err := agent.NewUserAgent(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	s := agent.NewServer(r, ":0")
	defer s.Close()
	directory := filepath.Join(t.TempDir(), "queue")
	path := filepath.Join(directory, "events.json")
	q, err := eventqueue.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	tasks := agenttask.NewManager(staticTaskRunner{result: "unique report"})
	defer tasks.Close()
	if err := tasks.SetDeliveryQueue(q); err != nil {
		t.Fatal(err)
	}
	changed := q.Subscribe()
	if _, err := tasks.Create("report"); err != nil {
		t.Fatal(err)
	}
	select {
	case <-changed:
	case <-time.After(time.Second):
		t.Fatal("task did not finish")
	}
	if err := os.Rename(directory, directory+"-saved"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(directory, []byte("block ACK writes"), 0600); err != nil {
		t.Fatal(err)
	}
	c := newInputLifecycle(r, s)
	c.cfg, c.tasks = cfg, tasks
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); c.runClassicTextReports(ctx) }()
	defer func() { cancel(); <-done }()
	// Keep the ACK fault across several delivery ticks.
	deadline := time.Now().Add(1800 * time.Millisecond)
	for time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	c.mu.Lock()
	notices := 0
	for _, message := range r.UserContextDump().Messages {
		if message.Role == "notice" && strings.Contains(message.Content, "unique report") {
			notices++
		}
	}
	c.mu.Unlock()
	if notices != 1 || len(q.ListPending()) != 1 {
		t.Fatalf("notices=%d pending=%d", notices, len(q.ListPending()))
	}
	if err := os.Remove(directory); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(directory+"-saved", directory); err != nil {
		t.Fatal(err)
	}
	deadline = time.Now().Add(2 * time.Second)
	for len(q.ListPending()) != 0 && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	if len(q.ListPending()) != 0 {
		t.Fatal("ACK retry did not settle event")
	}
}

// Clearing history suspends and reattaches the process-lifetime task manager
// that memory maintenance shares, instead of closing it.
func TestHistoryClearKeepsTheSharedTaskManagerOpen(t *testing.T) {
	cfg := agent.DefaultConfig()
	cfg.ConfigDir = t.TempDir()
	cfg.InputMode = "realtime"
	cfg.Model.Provider, cfg.Model.Model = "fake", "fake"
	cfg.QuickCapture.Enabled = new(bool)
	r, err := agent.NewUserAgent(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	s := agent.NewServer(r, ":0")
	defer s.Close()
	c := newInputLifecycle(r, s)
	c.newDialog = func(agent.Config) (*agent.AudioDialog, error) { return nil, nil }
	c.runVoice = func(_ agent.Config, _ *agent.AudioDialog, shutdown chan os.Signal, _ <-chan struct{}) { <-shutdown }
	if err := c.Start(cfg); err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if c.tasks != r.TaskManager() {
		t.Fatal("the daemon does not use the runtime's shared task manager")
	}
	if err := c.clearHistory(context.Background(), func(context.Context) error { return nil }); err != nil {
		t.Fatal(err)
	}
	c.mu.Lock()
	tasks := c.tasks
	c.mu.Unlock()
	if tasks != r.TaskManager() || tasks.DeliveryQueue() == nil {
		t.Fatal("history clear did not reattach the shared manager")
	}
	if _, err := r.TaskManager().Submit(agenttask.Request{Kind: agenttask.KindRecap, Prompt: "recap", Silent: true}); err != nil {
		t.Fatalf("shared manager rejects memory recaps after a history clear: %v", err)
	}
}

// History clear reattaches the same manager to a reopened queue; the classic
// report loop must read the new queue, not the detached one.
func TestClassicReportsFollowTheQueueAfterHistoryClear(t *testing.T) {
	cfg := agent.DefaultConfig()
	cfg.ConfigDir = t.TempDir()
	cfg.InputMode = "stt"
	cfg.Model.Provider, cfg.Model.Model = "fake", "fake"
	cfg.QuickCapture.Enabled = new(bool)
	r, err := agent.NewUserAgent(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	s := agent.NewServer(r, ":0")
	defer s.Close()
	c := newInputLifecycle(r, s)
	c.classicVoiceDisabled = true
	if err := c.Start(cfg); err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	// Let the report loop (500 ms ticks) bind to the first queue.
	time.Sleep(1200 * time.Millisecond)
	if err := c.clearHistory(context.Background(), func(context.Context) error { return nil }); err != nil {
		t.Fatal(err)
	}
	c.mu.Lock()
	tasks := c.tasks
	c.mu.Unlock()
	tasks.SetRunner(staticTaskRunner{result: "report after clear"})
	if _, err := tasks.Create("work"); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(3 * time.Second)
	for {
		c.mu.Lock()
		reported := false
		for _, message := range r.UserContextDump().Messages {
			if message.Role == "notice" && strings.Contains(message.Content, "report after clear") {
				reported = true
			}
		}
		c.mu.Unlock()
		if reported {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("result finished after a history clear was never reported")
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// A notice already committed to the conversation but not yet acknowledged
// stays suppressed when the reader follows a reopened queue that still holds
// its event, as after a failed handoff reset, and the reader then settles it.
func TestReaderKeepsOwedAcksAcrossAReopenedQueue(t *testing.T) {
	path := filepath.Join(t.TempDir(), "events.json")
	first, err := eventqueue.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	tasks := agenttask.NewManager(staticTaskRunner{result: "report"})
	defer tasks.Close()
	if err := tasks.SetDeliveryQueue(first); err != nil {
		t.Fatal(err)
	}
	changed := first.Subscribe()
	task, err := tasks.Create("report")
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-changed:
	case <-time.After(time.Second):
		t.Fatal("task did not finish")
	}
	reader := newRealtimeTaskEvents(tasks)
	// The notice was committed, but its ACK is still owed.
	reader.acking = map[string]struct{}{agenttask.FinishedEventID(task.ID): {}}
	tasks.Suspend()
	reopened, err := eventqueue.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := tasks.SetDeliveryQueue(reopened); err != nil {
		t.Fatal(err)
	}
	next := followDeliveryQueue(reader, tasks)
	if pending := next.pending(); len(pending) != 0 {
		t.Fatalf("a committed notice is offered again: %+v", pending)
	}
	next.reconcile()
	if pending := reopened.ListPending(); len(pending) != 0 {
		t.Fatalf("the owed ACK was not settled: %+v", pending)
	}
}

func TestUserAgentRecallMemoryDescriptionIncludesNotificationsAndScreenSnapshots(t *testing.T) {
	findRecallDesc := func(cfg agent.Config) string {
		for _, def := range realtimeVoiceToolDefinitions(cfg, nil) {
			if def.Name == "recall_memory" {
				return def.Description
			}
		}
		return ""
	}

	backendDesc := findRecallDesc(agent.Config{VoiceModel: agent.VoiceModelConfig{UseBackendAgent: true}})
	if backendDesc == "" {
		t.Fatal("recall_memory definition missing from User Agent tools")
	}
	if want := agent.RecallMemoryDescription(false); backendDesc != want {
		t.Fatalf("backend-mode recall_memory description mismatch:\ngot:  %q\nwant: %q", backendDesc, want)
	}
	if strings.Contains(backendDesc, "use shell") {
		t.Fatalf("backend-mode recall_memory description should not tell foreground to use shell: %q", backendDesc)
	}
	if !strings.Contains(backendDesc, "create_agent_task") || !strings.Contains(backendDesc, "memory_scope=temporary") || !strings.Contains(backendDesc, "screen_snapshot") {
		t.Fatalf("backend-mode recall_memory description missing expected guidance: %q", backendDesc)
	}

	directDesc := findRecallDesc(agent.Config{VoiceModel: agent.VoiceModelConfig{UseBackendAgent: false}})
	if want := agent.NewRecallMemoryTool(nil).Description(); directDesc != want {
		t.Fatalf("non-backend recall_memory description drifted from RecallMemoryTool:\ngot:  %q\nwant: %q", directDesc, want)
	}
}
