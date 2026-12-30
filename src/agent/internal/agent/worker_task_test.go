package agent

import (
	"aico-agent/internal/agent/compactor"
	"aico-agent/internal/agent/contextmanager"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/tmc/langchaingo/chains"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"aico-agent/internal/agent/agentpath"
	"aico-agent/internal/agent/messages"
	"aico-agent/internal/agent/model"
	"aico-agent/internal/agenttask"
	"aico-agent/internal/eventqueue"
	"aico-agent/internal/stream"
	"aico-agent/internal/useragent"
	"github.com/tmc/langchaingo/llms"
	langtools "github.com/tmc/langchaingo/tools"
)

func testWorkerTasks(t testing.TB, m model.Model, logger *Logger) *agenttask.Manager {
	rt := &Runtime{models: m, logger: logger}
	manager := rt.TaskManager()
	t.Cleanup(manager.Close)
	return manager
}

func TestWorkerCommitsMemoryWhileDeviceRuntimeIsBusy(t *testing.T) {
	model := &scriptedModel{responses: []*llms.ContentResponse{
		toolCallResponse("edit-coffee", "edit", `{"file":"user.md","op":"add","line":"- 用户喝无糖咖啡"}`),
		contentResponse("DONE"),
	}}
	runtime := &Runtime{config: Config{ConfigDir: t.TempDir()}, models: &testModelResolver{model: model},
		memoryPlane: NewFilesystemMemoryPlane(t.TempDir(), DefaultMemoryExtractionConfig(), nil)}
	runtime.initRunGate()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	unlock, err := runtime.lockRun(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()

	manager := runtime.TaskManager()
	defer manager.Close()
	processor := &memoryDocsProcessor{runtime: runtime}
	store := runtime.memoryDocStore()
	if err := store.AppendMaterial([]string{"以后咖啡都喝无糖"}, time.Now()); err != nil {
		t.Fatal(err)
	}

	if _, err := processor.ProcessBatch(ctx, nil); err != nil {
		t.Fatal(err)
	}
	if len(model.messages) != 2 || !runtimeModelCallContains(model.messages[0], "以后咖啡都喝无糖") || !runtimeModelCallContains(model.messages[0], "Consolidate pending user memory.") {
		t.Fatalf("worker did not run on current material: %v", model.messages)
	}
	for _, tools := range model.tools {
		if len(tools) != len(documentTools) {
			t.Fatalf("worker received tools %+v", tools)
		}
	}
	docs, err := store.Read()
	if err != nil || docs.User != "- 用户喝无糖咖啡" {
		t.Fatalf("user.md = %q, err = %v", docs.User, err)
	}
	if _, err := processor.ProcessBatch(ctx, nil); err != nil || model.callCount != 2 {
		t.Fatalf("consumed material executed again: calls=%d err=%v", model.callCount, err)
	}
}

func TestIdleMemoryDocsDoesNotEnqueueWhenNothingIsPending(t *testing.T) {
	runtime := &Runtime{}
	manager := runtime.TaskManager()
	defer manager.Close()
	processor := &memoryDocsProcessor{runtime: runtime}
	ctx := context.WithValue(context.Background(), memoryIdleContextKey{}, true)
	if _, err := processor.ProcessBatch(ctx, nil); err != nil || len(manager.Outstanding()) != 0 {
		t.Fatalf("err=%v outstanding=%v", err, manager.Outstanding())
	}
}

// The producing transaction must retain its material when it cannot run
// its own task, even if some other task finishes successfully.
func TestIdleMemoryRetriesAfterQueueContention(t *testing.T) {
	for _, blockedKind := range []agenttask.Kind{agenttask.KindRecap, agenttask.KindGUI} {
		t.Run(string(blockedKind), func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
			defer cancel()
			idle := context.WithValue(ctx, memoryIdleContextKey{}, true)
			store := newMemoryDocStore(t.TempDir())
			if err := store.AppendMaterial([]string{"remember coffee"}, time.Now()); err != nil {
				t.Fatal(err)
			}
			runner := &scriptedTaskRunner{runs: make(chan scriptedRun, 1)}
			manager := agenttask.NewManager(runner)
			defer manager.Close()
			blocked, err := manager.Submit(agenttask.Request{Kind: blockedKind, Prompt: "occupied"})
			if err != nil {
				t.Fatal(err)
			}
			inFlight := runner.next(t)
			consolidator := &memoryDocsConsolidator{store: store, tasks: manager, location: time.UTC, now: time.Now}
			if blockedKind == agenttask.KindGUI {
				var queued []string
				for {
					task, err := manager.Submit(agenttask.Request{Kind: blockedKind, Prompt: "queued"})
					if err != nil {
						break
					}
					queued = append(queued, task.ID)
				}
				if err := consolidator.ConsolidateIfStale(idle); err == nil {
					t.Fatal("full queue accepted memory task")
				}
				for _, id := range queued {
					if _, _, err := manager.Cancel(id); err != nil {
						t.Fatal(err)
					}
				}
			} else if err := consolidator.ConsolidateIfStale(idle); !errors.Is(err, agenttask.ErrKindBusy) {
				t.Fatalf("busy recap: %v", err)
			}
			inFlight.done <- "DONE"
			if _, err := manager.Wait(ctx, blocked.ID); err != nil {
				t.Fatal(err)
			}
			m := &scriptedModel{responses: []*llms.ContentResponse{
				toolCallResponse("retry", "edit", `{"file":"user.md","op":"add","line":"- coffee"}`), contentResponse("DONE"),
			}}
			manager.SetRunner(runtimeWorker{&Runtime{models: &testModelResolver{model: m}}})
			if err := consolidator.ConsolidateIfStale(idle); err != nil {
				t.Fatal(err)
			}
			docs, err := store.Read()
			if err != nil || docs.User != "- coffee" || !runtimeModelCallContains(m.messages[0], "remember coffee") {
				t.Fatalf("retry docs=%+v err=%v", docs, err)
			}
		})
	}
}

func TestWorkerCancellationKeepsUncommittedMemory(t *testing.T) {
	store := newMemoryDocStore(t.TempDir())
	if err := store.AppendMaterial([]string{"keep this input"}, time.Now()); err != nil {
		t.Fatal(err)
	}
	runner := &scriptedTaskRunner{runs: make(chan scriptedRun, 1)}
	manager := agenttask.NewManager(runner)
	defer manager.Close()
	producer := &memoryDocsConsolidator{store: store, tasks: manager, now: time.Now, location: time.UTC}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	finished := make(chan error, 1)
	go func() { finished <- producer.ConsolidateIfStale(ctx) }()
	run := runner.next(t)
	cancel()
	if err := <-finished; !errors.Is(err, context.Canceled) {
		t.Fatalf("waiting producer returned %v", err)
	}
	select {
	case <-run.ctx.Done():
	case <-time.After(time.Second):
		t.Fatal("worker kept running after producer cancellation")
	}
	store.mu.Lock()
	defer store.mu.Unlock()
	material, err := store.readMaterialLocked()
	if err != nil || len(material) != 1 {
		t.Fatalf("retry material=%v err=%v", material, err)
	}
}

type workerReplayModel struct {
	*scriptedModel
	history []messages.Message
}

func (m *workerReplayModel) GenerateContentFromMessageList(ctx context.Context, list []messages.Message, opts ...llms.CallOption) (*llms.ContentResponse, error) {
	m.history = list
	return m.GenerateContent(ctx, messages.ConvertMessageList(list), opts...)
}

func TestWorkerProgressReplaysNativeHistoryOnlyOnSameModel(t *testing.T) {
	for _, id := range []string{"", "main", "helper"} {
		manager := NewModelManager(ModelConfig{Provider: "fake", Model: "main", HelperModel: id}, ProxyConfig{})
		target := &workerReplayModel{scriptedModel: &scriptedModel{responses: []*llms.ContentResponse{contentResponse("summary")}}}
		if id == "helper" {
			// Progress summaries use the low-latency helper generation.
			configuredFastHelper(manager).model = target
		} else {
			manager.model = target
		}
		rt := &Runtime{}
		rt.workerProgress.set("task", newWorkerProgressTurn(manager, func(prompt string) []messages.Message {
			return []messages.Message{
				{Role: messages.MessageRoleAssistant, Content: "visible milestone", ReasoningContent: "private reasoning"},
				{Role: messages.MessageRoleUser, Content: prompt},
			}
		}, nil))
		got, _, err := rt.SummarizeWorkerProgress(t.Context(), agenttask.Task{ID: "task"})
		if err != nil || got != "summary" || !runtimeModelCallContains(target.messages[0], "visible milestone") {
			t.Fatalf("helper %q: summary = %q, err = %v", id, got, err)
		}
		if (target.history != nil) != (id != "helper") || runtimeModelCallContains(target.messages[0], "private reasoning") {
			t.Fatalf("helper %q: unexpected provider history replay", id)
		}
	}
}

func TestWorkerBackgroundRunsBoundToolWithoutDevice(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	lookup := toolCallResponse("lookup", "lookup", `{}`)
	const finding = "<progress>Found the release page.</progress>\nVersion 2 is listed."
	lookup.Choices[0].Content = "<tts>Checking.</tts>" + finding
	lookup.Choices[0].ReasoningContent = "provider reasoning for lookup"
	model := &workerReplayModel{scriptedModel: &scriptedModel{responses: []*llms.ContentResponse{lookup, contentResponse("ready")}}}
	manager := testWorkerTasks(t, model, nil)
	task, err := manager.Submit(agenttask.Request{Kind: agenttask.KindBackground, SystemPrompt: "Check the release.", Prompt: "Get the status.", Tools: []agenttask.Tool{agenttask.Bind(workerTool{
		name: "lookup", description: "Look up the release", schema: objectArgsSchema(nil),
		call: func(ctx context.Context, _ string) (string, error) {
			observation, _ := agenttask.TaskObservationFromContext(ctx)
			if observation.Task.Progress != "Found the release page." || observation.Task.Status != agenttask.StatusRunning {
				t.Errorf("missing live progress: %+v", observation.Task)
			}
			return "release-available", nil
		},
	})}})
	if err != nil {
		t.Fatal(err)
	}
	result, err := manager.Wait(ctx, task.ID)
	if err != nil || result.Result != "ready" || result.Progress != "" || len(model.messages) != 2 || !runtimeModelCallToolResponseContains(model.messages[1], "release-available") {
		t.Fatalf("background task=%+v calls=%d err=%v", result, len(model.messages), err)
	}
	if runtimeModelCallContains(model.messages[1], "<tts>") {
		t.Fatal("background Worker replayed a spoken prefix from a tool call")
	}
	if !runtimeModelCallContains(model.messages[1], finding) {
		t.Fatal("second Worker turn lost the tagged progress or adjacent text")
	}
	for _, msg := range model.history {
		if msg.Role == messages.MessageRoleToolCall && msg.Content == finding && msg.ReasoningContent == lookup.Choices[0].ReasoningContent {
			return
		}
	}
	t.Fatal("the tool call did not retain both the finding and the provider's reasoning")
}

func TestWorkerCommentarySurvivesFastFinish(t *testing.T) {
	model := &scriptedModel{responses: []*llms.ContentResponse{
		contentResponse("<commentary>Order shipped.</commentary>"),
		contentResponse("<progress>Checking delivery.</progress><commentary>Arrives Friday.</commentary>\nDone."),
	}}
	manager := testWorkerTasks(t, model, nil)
	queue, err := eventqueue.Open("")
	if err != nil {
		t.Fatal(err)
	}
	if err := manager.SetDeliveryQueue(queue); err != nil {
		t.Fatal(err)
	}
	task, err := manager.Submit(agenttask.Request{Kind: agenttask.KindBackground, Prompt: "Check my order.", AllowCommentary: true})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	got, err := manager.Wait(ctx, task.ID)
	if err != nil || got.Result != "Done." || got.Progress != "" {
		t.Fatalf("final task: %+v, %v", got, err)
	}
	pending := queue.ListPending()
	if len(pending) != 3 || pending[2].ID != agenttask.FinishedEventID(task.ID) {
		t.Fatalf("expected two findings before the result: %+v", pending)
	}
	for i, want := range []string{"Order shipped.", "Arrives Friday."} {
		update, ok := manager.ResolveProgress(pending[i].Event)
		if !ok || !update.AnnounceProgress || update.Progress != want {
			t.Fatalf("finding %d: %+v, %v", i, update, ok)
		}
		if err := manager.AckDelivery(queue, pending[i].ID); err != nil {
			t.Fatal(err)
		}
		if _, ok := manager.ResolveProgress(pending[i].Event); ok {
			t.Fatal("acknowledged finding still deliverable")
		}
	}
}

func TestWorkerProgressReminderDuringToolSequence(t *testing.T) {
	for _, early := range []bool{false, true} {
		const finding = "<progress>Found the index.</progress>"
		first := toolCallResponse("first", "lookup", `{"page":1}`)
		if early {
			first.Choices[0].Content = finding
		}
		m := &workerReplayModel{scriptedModel: &scriptedModel{responses: []*llms.ContentResponse{
			first, toolCallResponse("second", "lookup", `{"page":2}`),
			toolCallResponse("third", "lookup", `{"page":3}`), contentResponse("Finished."),
		}}}
		manager := testWorkerTasks(t, m, nil)
		task, err := manager.Submit(agenttask.Request{Kind: agenttask.KindBackground, SystemPrompt: "Read the pages.", Prompt: "Check the index.", Tools: []agenttask.Tool{agenttask.Bind(workerTool{
			name: "lookup", description: "Read a page", schema: objectArgsSchema(nil),
			call: func(context.Context, string) (string, error) { return "Page found.", nil },
		})}})
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
		result, err := manager.Wait(ctx, task.ID)
		cancel()
		if err != nil || result.Result != "Finished." || len(m.messages) != 4 {
			t.Fatalf("unexpected Worker result: %+v, err=%v", result, err)
		}
		var reminders int
		for _, msg := range m.history {
			if msg.Role == messages.MessageRoleNotice && msg.Content == workerProgressReminder {
				reminders++
			}
		}
		want := 1
		if early {
			want = 0
			if !runtimeModelCallContains(m.messages[3], finding) {
				t.Fatal("tool calls with only tagged text lost the earlier finding")
			}
		}
		if reminders != want || runtimeModelCallContains(m.messages[1], workerProgressReminder) ||
			runtimeModelCallContains(m.messages[2], workerProgressReminder) != (want == 1) {
			t.Fatalf("early progress=%t, reminders=%d; want one reminder after two unreported steps only", early, reminders)
		}
	}
}

// A goal update reaches the running worker as a steer in its own transcript,
// so the run keeps what it already did instead of starting over.
func TestWorkerReceivesAGoalUpdateAsASteer(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	const firstReply = "<progress>Found the first item.</progress>\nold goal done"
	model := &scriptedModel{responses: []*llms.ContentResponse{contentResponse(firstReply), contentResponse("new goal done")}}
	plane := NewFilesystemMemoryPlane(t.TempDir(), DefaultMemoryExtractionConfig(), nil)
	runtime := &Runtime{models: &testModelResolver{model: model}, memoryPlane: plane}
	const update = "The goal changed. Now complete new goal."
	var delivered bool
	result, err := runtime.Run(ctx, RunRequest{
		Worker: &agenttask.Request{Kind: agenttask.KindBackground, SystemPrompt: "Work.", Prompt: "old goal"},
		Input:  "old goal",
		FinalSteerProvider: func(context.Context) (RunSteerMessage, bool) {
			if delivered {
				return RunSteerMessage{}, false
			}
			delivered = true
			return RunSteerMessage{ID: "goal_2", Content: update, Timestamp: time.Now()}, true
		},
	})
	if err != nil || result.Output != "new goal done" {
		t.Fatalf("result=%+v err=%v", result, err)
	}
	if len(model.messages) != 2 || !runtimeModelCallContains(model.messages[1], firstReply) || !runtimeModelCallContains(model.messages[1], "Now complete new goal.") {
		t.Fatalf("second call lacks the earlier turn or the steer: %v", model.messages)
	}
	episode, err := plane.episodes.Get(ctx, result.EpisodeID)
	if err != nil {
		t.Fatal(err)
	}
	for _, event := range episode.Events {
		if event.Type == "steer" && event.Role == "user" && event.Content == update {
			return
		}
	}
	t.Fatal("persisted worker episode is missing the goal update")
}

func TestGUIWorkerProgressAndFinalRequestForHelpReleaseDevice(t *testing.T) {
	cfg := withTestConfigDir(t, Config{Model: ModelConfig{Provider: "fake"}})
	const help = "Please approve sign-in on your phone. I couldn't open the statement."
	m := &scriptedModel{responses: []*llms.ContentResponse{
		contentResponse("<progress>Opened the banking app.</progress>"),
		contentResponse("<progress>Reached sign-in.</progress>\n" + help),
		contentResponse("Opened settings."),
	}}
	rt := NewRuntimeWithDeps(cfg, &testModelResolver{model: m}, NewMemoryManager(""), &ToolSet{tools: map[string]langtools.Tool{}}, NewSkillIndex())
	t.Cleanup(func() { _ = rt.Close() })
	rt.stateManager.SetState("device_battery", "88%")
	manager := rt.TaskManager()
	first, err := manager.Create("Open the statement.")
	if err != nil {
		t.Fatal(err)
	}
	second, err := manager.Create("Open settings.")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	done, err := manager.Wait(ctx, second.ID)
	if err != nil || done.Result != "Opened settings." {
		t.Fatalf("next device task: %+v, %v", done, err)
	}
	result, _ := manager.Query(first.ID)
	if result.Status != agenttask.StatusCompleted || result.Result != help || result.Progress != "" {
		t.Fatalf("worker did not finish with only the instructions: %+v", result)
	}
	if !runtimeModelCallContains(m.messages[0], "device_battery: 88%") {
		t.Fatalf("GUI worker missed state hook injection: %+v", m.messages[0])
	}
}

func TestBackgroundWorkerConcurrentReadToolAndNoAnthropicVisualPrompt(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	m := &scriptedModel{responses: []*llms.ContentResponse{
		toolCallResponse("w1", "weather", `{"city":"Hangzhou"}`),
		contentResponse("Sunny 22C"),
	}}
	weatherTool := workerTool{
		name: "weather", description: "Check weather", schema: objectArgsSchema(map[string]any{"city": stringArgSchema("City")}),
		call: func(context.Context, string) (string, error) { return "22C sunny", nil },
	}
	plane := NewFilesystemMemoryPlane(t.TempDir(), DefaultMemoryExtractionConfig(), nil)
	rt := &Runtime{
		memoryPlane: plane,
		config:      Config{ConfigDir: t.TempDir()},
		models:      &testModelResolver{model: m, spec: model.ModelSpec{Provider: "anthropic", Name: "claude-sonnet-4", ContextWindow: 100000}},
		tools:       &ToolSet{tools: map[string]langtools.Tool{"weather": weatherTool}},
	}
	rt.initRunGate()
	unlock, err := rt.lockRun(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()

	manager := rt.TaskManager()
	defer manager.Close()
	task, err := manager.Submit(agenttask.Request{
		Kind:         agenttask.KindBackground,
		SystemPrompt: "Report the weather.",
		Prompt:       "How is Hangzhou?",
		Tools:        agenttask.NamedTools("weather"),
	})
	if err != nil {
		t.Fatal(err)
	}
	got, err := manager.Wait(ctx, task.ID)
	if err != nil || got.Status != agenttask.StatusCompleted || got.Result != "Sunny 22C" {
		t.Fatalf("background task = %+v, err = %v", got, err)
	}
	if runtimeModelCallContains(m.messages[0], visualCoordinateInstruction) {
		t.Fatalf("non-visual Anthropic worker received visual coordinate prompt: %+v", m.messages[0])
	}
	// A new history reader must find the task even after the manager is gone.
	server := &Server{episodeStore: NewTaskEpisodeStore(plane.episodes.rootDir)}
	read := func(path string, target any) {
		t.Helper()
		response := httptest.NewRecorder()
		server.handleTaskHistory(response, httptest.NewRequest(http.MethodGet, path, nil))
		if response.Code != http.StatusOK {
			t.Fatalf("GET %s: %s", path, response.Body.String())
		}
		if err := json.Unmarshal(response.Body.Bytes(), target); err != nil {
			t.Fatal(err)
		}
	}
	var page taskHistoryPage
	read("/api/agent-tasks/history", &page)
	if len(page.Tasks) != 1 || page.Tasks[0].ID != task.ID || page.Tasks[0].Prompt != task.Prompt {
		t.Fatalf("background task missing from history: %+v", page)
	}
	var detail taskHistoryDetail
	read("/api/agent-tasks/history/"+task.ID, &detail)
	if detail.Result != got.Result || detail.Status != "completed" || len(detail.Steps) != 1 || detail.Steps[0].Tool != "weather" {
		t.Fatalf("unexpected background task history: %+v", detail)
	}
}

type workerStreamSink struct {
	events []stream.Event
}

func (s *workerStreamSink) Emit(_ context.Context, event stream.Event) error {
	s.events = append(s.events, event)
	return nil
}

func TestWorkerEmitsStreamEventsAndPrunesInMemoryContext(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	largeOutput := strings.Repeat("alpha beta gamma delta ", 120)
	m := &scriptedModel{responses: []*llms.ContentResponse{
		toolCallResponse("f1", "fetch", `{"q":"1"}`),
		toolCallResponse("f2", "fetch", `{"q":"2"}`),
		toolCallResponse("f3", "fetch", `{"q":"3"}`),
		contentResponse("all summarized"),
	}}
	fetchTool := agenttask.Bind(workerTool{
		name: "fetch", description: "Fetch a long page", schema: objectArgsSchema(map[string]any{"q": stringArgSchema("Query")}),
		call: func(context.Context, string) (string, error) { return largeOutput, nil },
	})
	configDir := t.TempDir()
	rt := &Runtime{
		config: Config{ConfigDir: configDir},
		models: &testModelResolver{model: m, spec: model.ModelSpec{Provider: "openai", Name: "gpt-test", ContextWindow: 4000}},
	}
	sink := &workerStreamSink{}
	result, err := rt.Run(ctx, RunRequest{
		Input:       "Summarize pages",
		StreamSink:  sink,
		StreamScope: stream.EventScope{TaskID: "task_bg_1"},
		Worker: &agenttask.Request{
			Kind:         agenttask.KindBackground,
			SystemPrompt: "Summarize fetched pages.",
			Prompt:       "Summarize pages",
			Tools:        []agenttask.Tool{fetchTool},
			MaxTokens:    1000,
		},
	})
	if err != nil || result.Output != "all summarized" {
		t.Fatalf("result=%+v err=%v", result, err)
	}
	var sawStarted, sawToolCall, sawToolDone, sawTerminal bool
	for _, ev := range sink.events {
		switch ev.Kind {
		case stream.EventRunStarted:
			sawStarted = true
		case stream.EventToolCallReady:
			sawToolCall = true
		case stream.EventToolCompleted:
			sawToolDone = true
		case stream.EventRunTerminal:
			sawTerminal = true
		}
	}
	if !sawStarted || !sawToolCall || !sawToolDone || !sawTerminal {
		t.Fatalf("missing stream events: started=%t tool=%t done=%t terminal=%t events=%d", sawStarted, sawToolCall, sawToolDone, sawTerminal, len(sink.events))
	}
	// Ephemeral worker budget pruning/compaction must never write backend chunks.
	if _, err := os.Stat(filepath.Join(agentpath.ContextManagerSessionFolder(configDir), "chunks")); !os.IsNotExist(err) {
		t.Fatalf("in-memory worker wrote backend chunks: %v", err)
	}
	// Silent recap tasks must not emit stream events.
	silentSink := &workerStreamSink{}
	silentModel := &scriptedModel{responses: []*llms.ContentResponse{contentResponse("DONE")}}
	silentRT := &Runtime{models: &testModelResolver{model: silentModel, spec: model.ModelSpec{ContextWindow: 4000}}}
	if _, err := silentRT.Run(ctx, RunRequest{
		Input:      "Recap",
		StreamSink: silentSink,
		Worker:     &agenttask.Request{Kind: agenttask.KindRecap, Prompt: "Recap", Silent: true},
	}); err != nil {
		t.Fatalf("silent recap error = %v", err)
	}
	if len(silentSink.events) != 0 {
		t.Fatalf("silent recap emitted %d stream events", len(silentSink.events))
	}
}

// A model reload during a worker run applies to later runs. The active run
// keeps the generation, spec and options it started with.
func TestWorkerRunKeepsItsModelGenerationAcrossAReload(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	first := &scriptedModel{responses: []*llms.ContentResponse{toolCallResponse("swap", "swap", `{}`), contentResponse("DONE")}}
	second := &scriptedModel{responses: []*llms.ContentResponse{contentResponse("DONE"), contentResponse("DONE")}}
	manager := &ModelManager{model: first, config: ModelConfig{Provider: "fake", Model: "first", BaseURL: "https://first.example/v1", ContextWindow: 8192}}
	next := &ModelManager{model: second, config: ModelConfig{Provider: "fake", Model: "second", BaseURL: "https://second.example/v1", ContextWindow: 16384}}
	plane := NewFilesystemMemoryPlane(t.TempDir(), DefaultMemoryExtractionConfig(), nil)
	runtime := &Runtime{models: manager, config: Config{Model: manager.config}, memoryPlane: plane}
	swap := agenttask.Bind(workerTool{name: "swap", description: "Reload the model", schema: objectArgsSchema(nil), call: func(context.Context, string) (string, error) {
		manager.replacement.Store(next)
		runtime.configMu.Lock()
		runtime.config.Model = next.config
		runtime.configMu.Unlock()
		return "reloaded", nil
	}})
	request := RunRequest{Input: "work", Worker: &agenttask.Request{Kind: agenttask.KindBackground, SystemPrompt: "Work.", Prompt: "work", Tools: []agenttask.Tool{swap}}}
	checkRun := func(want ModelConfig) {
		t.Helper()
		result, err := runtime.Run(ctx, request)
		if err != nil {
			t.Fatal(err)
		}
		episode, err := plane.episodes.Get(ctx, result.EpisodeID)
		if err != nil {
			t.Fatal(err)
		}
		if episode.Extra["model_name"] != want.Model || episode.Extra["model_provider_host"] != want.Model+".example" || episode.Extra["context_window"] != want.ContextWindow {
			t.Fatalf("wrong model recorded for %s: %+v", want.Model, episode.Extra)
		}
	}
	checkRun(manager.config)
	if len(first.messages) != 2 || len(second.messages) != 0 {
		t.Fatalf("calls first=%d second=%d, want the whole run on the first generation", len(first.messages), len(second.messages))
	}
	checkRun(next.config)
	if len(second.messages) != 1 {
		t.Fatalf("a later run did not use the reloaded model: calls=%d", len(second.messages))
	}
}

// A built model belongs to the configuration it was built from. Its spec
// callback does not follow the root manager to a later reload.
func TestBuiltModelSpecStaysWithItsGeneration(t *testing.T) {
	root := NewModelManager(ModelConfig{Provider: "fake", Model: "first", ModelMaxOutputTokens: 4096}, ProxyConfig{})
	build := root.buildContext()
	root.replaceConfig(ModelConfig{Provider: "fake", Model: "second", ModelMaxOutputTokens: 8192}, t.TempDir())
	if got := build.ModelSpec().MaxOutput; got != 4096 {
		t.Fatalf("built model spec followed the reload: max output %d", got)
	}
	if got := root.Spec().MaxOutput; got != 8192 {
		t.Fatalf("root spec = %d, want the reloaded 8192", got)
	}
}

// A pinned generation copies only provider metadata that finished loading,
// so it fetches its own instead of waiting on the root's pending fetch.
func TestPinnedGenerationCopiesOnlyLoadedProviderMetadata(t *testing.T) {
	root := NewModelManager(ModelConfig{Provider: "fake", Model: "first"}, ProxyConfig{})
	root.providerSpecFetchStarted = true
	if gen := root.generation(); gen.providerSpecFetchStarted || gen.providerSpecLoaded {
		t.Fatalf("pinned generation copied a pending fetch: started=%t loaded=%t", gen.providerSpecFetchStarted, gen.providerSpecLoaded)
	}
}

// Queued work never waits for foreground admission: a memory recap runs while
// the user agent is busy with a request.
func TestRecapDoesNotWaitForTheUserAgent(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	model := &scriptedModel{responses: []*llms.ContentResponse{contentResponse("DONE")}}
	runtime := &Runtime{models: &testModelResolver{model: model}}
	busy, release := make(chan struct{}), make(chan struct{})
	runtime.userController = useragent.New[RunRequest, RunResult](useragent.Classic)
	runtime.userController.Bind(useragent.Classic, useragent.EngineFunc[RunRequest, RunResult](func(context.Context, RunRequest) (RunResult, error) {
		close(busy)
		<-release
		return RunResult{}, nil
	}))
	defer close(release)
	go func() { _, _ = runtime.Run(context.Background(), RunRequest{Input: "hello", WaitForIdle: true}) }()
	<-busy
	result, err := runtime.Run(ctx, RunRequest{Input: "consolidate", Worker: &agenttask.Request{Kind: agenttask.KindRecap, SystemPrompt: "Recap.", Prompt: "consolidate"}})
	if err != nil || result.Output != "DONE" {
		t.Fatalf("recap behind a busy user agent: result=%+v err=%v", result, err)
	}
}

// Recap and background workers do not take the Worker lane, which serializes
// device work, so they run while a GUI task holds it.
func TestInMemoryWorkersDoNotWaitForTheGUILane(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	model := &scriptedModel{responses: []*llms.ContentResponse{contentResponse("DONE"), contentResponse("DONE")}}
	runtime := &Runtime{models: &testModelResolver{model: model}}
	unlock, err := runtime.devicePermission.acquire(ctx, "gui-task")
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	for _, kind := range []agenttask.Kind{agenttask.KindRecap, agenttask.KindBackground} {
		if _, err := runtime.RunWorker(ctx, "task-"+string(kind), RunRequest{Input: "work", Worker: &agenttask.Request{Kind: kind, SystemPrompt: "Work.", Prompt: "work"}}); err != nil {
			t.Fatalf("%s waited for the GUI lane: %v", kind, err)
		}
	}
}

// The output reservation comes from the pinned generation's configuration,
// not from a configuration reloaded after the worker started.
func TestWorkerOutputReservationFollowsThePinnedGeneration(t *testing.T) {
	root := NewModelManager(ModelConfig{Provider: "fake", Model: "first", MaxResponseTokens: 4096}, ProxyConfig{})
	pinned := root.generation()
	root.replaceConfig(ModelConfig{Provider: "fake", Model: "second", MaxResponseTokens: 512}, t.TempDir())
	live := Config{Model: ModelConfig{Provider: "fake", Model: "second", MaxResponseTokens: 512}}
	if got := workerOutputReservation(pinned, live, 0); got != 4096 {
		t.Fatalf("reservation = %d, want the pinned generation's 4096", got)
	}
	if got := workerOutputReservation(pinned, live, 1000); got != 1000 {
		t.Fatalf("task budget = %d, want 1000", got)
	}
}

// Threshold and overflow compaction of an in-memory worker keep the summary
// in memory: no chunk reaches the root Runtime's searchable history.
func TestEphemeralCompactionWritesNoChunk(t *testing.T) {
	configDir := ensureTestConfigDir(t, t.TempDir())
	rt := &Runtime{config: Config{ConfigDir: configDir}}
	summarizer := &scriptedModel{responses: []*llms.ContentResponse{contentResponse("summary of the earlier turns")}}
	list := []messages.Message{{Role: messages.MessageRoleSystem, Content: "Work."}}
	for i := 0; i < 12; i++ {
		list = append(list,
			messages.Message{Role: messages.MessageRoleUser, Content: fmt.Sprintf("private step %d", i), Timestamp: time.Now()},
			messages.Message{Role: messages.MessageRoleAssistant, Content: fmt.Sprintf("done %d", i), Timestamp: time.Now()})
	}
	budget := &runContextBudget{runtime: rt, compactor: compactor.NewCompactor(compactor.DefaultProtectRule, summarizer), ephemeral: true}
	if _, compacted, err := budget.compact(context.Background(), contextmanager.NewInMemory(list), "test"); err != nil || !compacted {
		t.Fatalf("fixture did not compact: compacted=%t err=%v", compacted, err)
	}
	if _, err := os.Stat(filepath.Join(agentpath.ContextManagerSessionFolder(configDir), "chunks")); !os.IsNotExist(err) {
		t.Fatalf("an in-memory worker wrote a chunk to the shared history: %v", err)
	}
}

// A GUI task dispatched without its own tool list uses the catalog current
// when it runs, so a tool that disappeared while it waited does not fail it.
func TestGUIWorkerWithoutAToolListUsesTheCurrentCatalog(t *testing.T) {
	cfg := withTestConfigDir(t, Config{Model: ModelConfig{Provider: "fake"}, Instruction: "Answer directly."})
	model := &scriptedModel{responses: []*llms.ContentResponse{contentResponse("Opened.")}}
	rt := NewRuntimeWithDeps(cfg, &testModelResolver{model: model}, NewMemoryManager(""),
		&ToolSet{tools: map[string]langtools.Tool{"weather": namedTestTool("weather", "sunny")}}, NewSkillIndex())
	t.Cleanup(func() { _ = rt.Close() })
	request := RunRequest{Input: "open settings", Worker: &agenttask.Request{Kind: agenttask.KindGUI, Prompt: "open settings"}}
	if _, err := rt.RunWorker(context.Background(), "task-catalog", request); err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, tool := range model.tools[0] {
		names = append(names, tool.Function.Name)
	}
	if !slices.Contains(names, "weather") {
		t.Fatalf("worker tools = %v, want the current catalog", names)
	}
	if !runtimeModelCallContains(model.messages[0], rt.WorkerSystemPrompt()) {
		t.Fatal("worker did not use the current GUI system prompt")
	}
}

func TestGUIWorkerPreloadsInstalledDeviceCLI(t *testing.T) {
	cfg := withTestConfigDir(t, Config{Model: ModelConfig{Provider: "fake"}})
	dir := filepath.Join(cfg.ConfigDir, "skills")
	cfg.SkillsDirs = []string{dir}
	const body = "Use the installed command reference.\n\n### Output\nCheck the exit status."
	writeSKILL(t, dir, "device-cli", "---\nname: device-cli\ndescription: Read CLI details\n---\n"+body)
	writeSKILL(t, dir, "other", "---\nname: other\ndescription: Other workflow\n---\nOnly on demand.")
	model := &scriptedModel{responses: []*llms.ContentResponse{contentResponse("Opened."), contentResponse("Done.")}}
	rt := NewRuntimeWithDeps(cfg, &testModelResolver{model: model}, NewMemoryManager(""), &ToolSet{tools: map[string]langtools.Tool{}}, NewSkillIndex())
	t.Cleanup(func() { _ = rt.Close() })
	// A new GUI task can be the first run after a skill edit.
	rt.MarkSkillsDirty()
	run := func(id string) string {
		t.Helper()
		req := RunRequest{Input: "Open settings", Worker: &agenttask.Request{Kind: agenttask.KindGUI, Prompt: "Open settings"}}
		if _, err := rt.RunWorker(t.Context(), id, req); err != nil {
			t.Fatal(err)
		}
		first := model.messages[len(model.messages)-1][0]
		if first.Role != llms.ChatMessageTypeSystem {
			t.Fatalf("first message role = %s", first.Role)
		}
		return first.Parts[0].(llms.TextContent).Text
	}
	prompt := run("task-cli")
	if strings.Count(prompt, body) != 1 || strings.Contains(prompt, "- device-cli:") {
		t.Fatal("GUI Worker must receive the full installed skill once, not a discovery entry")
	}
	if !strings.Contains(prompt, "- other: Other workflow") || strings.Contains(prompt, "Only on demand.") {
		t.Fatal("other skills must remain on demand")
	}
	classic := rt.buildAgentProfile(rt.skills, nil, "").SystemPrompt
	if strings.Contains(classic, body) || !strings.Contains(classic, "- device-cli:") {
		t.Fatal("GUI preloading changed the Classic skill catalog")
	}
	saveSkillUsage(filepath.Join(cfg.ConfigDir, "skill-state", "usage.json"), map[string]SkillUsageEntry{
		"device-cli": {State: SkillUsageStateArchived},
	})
	if prompt := run("task-archived"); strings.Contains(prompt, body) || !strings.Contains(prompt, deviceCLICommandReference) {
		t.Fatal("archived skill should leave only the inline CLI reference")
	}
}

// ConAct tools a task names explicitly are unavailable while ConAct is off,
// like any other missing tool, instead of being dropped silently.
func TestGUIWorkerRejectsConActToolsWhileConActIsOff(t *testing.T) {
	cfg := withTestConfigDir(t, Config{Model: ModelConfig{Provider: "fake"}, Instruction: "Answer directly.", Benchmark: BenchmarkConfig{Headless: true}})
	rt := NewRuntimeWithDeps(cfg, &testModelResolver{model: &scriptedModel{}}, NewMemoryManager(""), &ToolSet{tools: map[string]langtools.Tool{}}, NewSkillIndex())
	t.Cleanup(func() { _ = rt.Close() })
	if rt.ConfigSnapshot().supportsConact() {
		t.Fatal("fixture: ConAct is on")
	}
	request := RunRequest{Input: "fold", Worker: &agenttask.Request{Kind: agenttask.KindGUI, Prompt: "fold", Tools: agenttask.NamedTools(conactFold)}}
	if _, err := rt.RunWorker(context.Background(), "task-conact", request); err == nil || !strings.Contains(err.Error(), "unavailable") {
		t.Fatalf("err = %v, want the ConAct tool reported unavailable", err)
	}
}

type windowedTruncatingModel struct {
	window     int
	prompt     int
	maxTokens  []int
	truncateAt int
}

func (m *windowedTruncatingModel) GenerateContent(_ context.Context, _ []llms.MessageContent, opts ...llms.CallOption) (*llms.ContentResponse, error) {
	var options llms.CallOptions
	for _, opt := range opts {
		opt(&options)
	}
	m.maxTokens = append(m.maxTokens, options.MaxTokens)
	reason := "stop"
	if len(m.maxTokens) <= m.truncateAt {
		reason = "length"
	}
	return &llms.ContentResponse{Choices: []*llms.ContentChoice{{Content: "DONE", StopReason: reason, GenerationInfo: map[string]any{"prompt_tokens": m.prompt}}}}, nil
}
func (m *windowedTruncatingModel) Call(context.Context, string, ...llms.CallOption) (string, error) {
	return "", nil
}
func (m *windowedTruncatingModel) CallOptions() []chains.ChainCallOption { return nil }
func (m *windowedTruncatingModel) Spec() model.ModelSpec {
	return model.ModelSpec{ContextWindow: m.window}
}

// A truncated reply is retried with more room only as far as the context
// window allows after the prompt the provider reported.
func TestWorkerTruncationRetryStaysInsideTheContextWindow(t *testing.T) {
	capped := &windowedTruncatingModel{window: 16384, prompt: 10000, truncateAt: 1}
	tracked := &workerModel{Model: capped, maxTokens: 4000}
	if _, err := tracked.GenerateContent(context.Background(), nil); err != nil {
		t.Fatal(err)
	}
	if len(capped.maxTokens) != 2 || capped.maxTokens[0] != 4000 || capped.maxTokens[1] != 6384 {
		t.Fatalf("max tokens per attempt = %v, want [4000 6384]", capped.maxTokens)
	}
	full := &windowedTruncatingModel{window: 16384, prompt: 12384, truncateAt: 1}
	tracked = &workerModel{Model: full, maxTokens: 4000}
	if _, err := tracked.GenerateContent(context.Background(), nil); !errors.Is(err, errModelOutputTruncated) || len(full.maxTokens) != 1 {
		t.Fatalf("err=%v attempts=%v, want truncation without a retry that cannot fit", err, full.maxTokens)
	}
}

// With a known context window but no reported prompt usage, the room left is
// unknown, so a truncated reply fails instead of retrying past the window.
func TestWorkerTruncationWithoutPromptUsageDoesNotRetry(t *testing.T) {
	unreported := &windowedTruncatingModel{window: 16384, truncateAt: 1}
	tracked := &workerModel{Model: unreported, maxTokens: 4000}
	prompt := []llms.MessageContent{llms.TextParts(llms.ChatMessageTypeHuman, "summarize")}
	if _, err := tracked.GenerateContent(context.Background(), prompt); !errors.Is(err, errModelOutputTruncated) || len(unreported.maxTokens) != 1 {
		t.Fatalf("err=%v attempts=%v, want truncation without a retry", err, unreported.maxTokens)
	}
}

// A hardware reload holds the config lock and then waits for the Worker lock.
// A device-bound worker holds the Worker lock, so it must not need the config
// lock: here the config lock is held throughout and the worker still ends.
func TestDeviceWorkerDoesNotNeedTheConfigLock(t *testing.T) {
	model := &scriptedModel{responses: []*llms.ContentResponse{contentResponse("DONE")}}
	runtime := &Runtime{models: &testModelResolver{model: model}}
	runtime.configOperations.Lock()
	defer runtime.configOperations.Unlock()
	ran := make(chan error, 1)
	go func() {
		request := &agenttask.Request{Kind: agenttask.KindBackground, SystemPrompt: "Work.", Prompt: "tap", Tools: agenttask.NamedTools("tap")}
		_, err := runtime.RunWorker(context.Background(), "task-device", RunRequest{Input: "tap", Worker: request})
		ran <- err
	}()
	select {
	case err := <-ran:
		// The bare runtime has no device tools, so resolution fails after
		// the locks were taken.
		if err == nil || !strings.Contains(err.Error(), `worker tool "tap" is unavailable`) {
			t.Fatalf("device worker = %v, want the unavailable tool error", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("the device worker waited for the config lock")
	}
}

// The loop runs one tool call per turn. When a response asks for more, the
// model is told the others did not run, so a recap resends them instead of
// assuming its edits were applied.
func TestWorkerReportsToolCallsThatDidNotRun(t *testing.T) {
	twoCalls := &llms.ContentResponse{Choices: []*llms.ContentChoice{{ToolCalls: []llms.ToolCall{
		{ID: "call_1", Type: "function", FunctionCall: &llms.FunctionCall{Name: "note", Arguments: `{"text":"coffee"}`}},
		{ID: "call_2", Type: "function", FunctionCall: &llms.FunctionCall{Name: "note", Arguments: `{"text":"allergy"}`}},
	}}}}
	model := &scriptedModel{responses: []*llms.ContentResponse{twoCalls, contentResponse("DONE")}}
	runtime := &Runtime{models: &testModelResolver{model: model}}
	var ran []string
	note := workerTool{name: "note", description: "Record a note.", schema: objectArgsSchema(map[string]any{"text": stringArgSchema("text")}, "text"),
		call: func(_ context.Context, input string) (string, error) { ran = append(ran, input); return "ok", nil }}
	request := &agenttask.Request{Kind: agenttask.KindRecap, SystemPrompt: "Work.", Prompt: "work", Tools: []agenttask.Tool{agenttask.Bind(note)}}
	if _, err := runtime.RunWorker(context.Background(), "task-calls", RunRequest{Input: "work", Worker: request}); err != nil {
		t.Fatal(err)
	}
	if len(ran) != 1 {
		t.Fatalf("ran %d calls, want 1", len(ran))
	}
	told := false
	if len(model.messages) == 2 {
		for _, message := range model.messages[1] {
			for _, part := range message.Parts {
				if result, ok := part.(llms.ToolCallResponse); ok && strings.Contains(result.Content, "1 other tool call") {
					told = true
				}
			}
		}
	}
	if !told {
		t.Fatalf("the model was not told a call did not run: %+v", model.messages)
	}
}

func TestSilentWorkerPersistsPrivateTrace(t *testing.T) {
	for _, tc := range []struct {
		name        string
		background  bool
		answer      string
		toolErr     error
		missingTool bool
		wantStatus  string
	}{
		{name: "confirmed", answer: "**DONE!**", wantStatus: "confirmed"},
		{name: "silent background", background: true, answer: "DONE", wantStatus: "confirmed"},
		{name: "unconfirmed", answer: "private final answer", toolErr: errors.New("private tool error"), wantStatus: "unconfirmed"},
		{name: "unavailable tool", missingTool: true, wantStatus: "failed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			plane := NewFilesystemMemoryPlane(filepath.Join(dir, "memory"), DefaultMemoryExtractionConfig(), nil)
			m := &scriptedModel{responses: []*llms.ContentResponse{
				toolCallResponse("review", "inspect", `{"q":"private argument"}`), contentResponse(tc.answer),
			}}
			rt := &Runtime{config: Config{ConfigDir: dir}, memoryPlane: plane, models: &testModelResolver{model: m}}
			manager := rt.TaskManager()
			defer manager.Close()
			tools := []agenttask.Tool{agenttask.Bind(workerTool{name: "inspect", schema: objectArgsSchema(map[string]any{"q": stringArgSchema("Query")}),
				call: func(context.Context, string) (string, error) { return "private tool result", tc.toolErr },
			})}
			if tc.missingTool {
				tools = agenttask.NamedTools("unavailable")
			}
			req := agenttask.Request{Kind: agenttask.KindRecap, Prompt: "Review pending notifications.", Material: "private material", Tools: tools}
			if tc.background {
				req.Kind, req.Silent = agenttask.KindBackground, true
			}
			task, err := manager.Submit(req)
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			if _, err := manager.Wait(ctx, task.ID); err != nil {
				t.Fatal(err)
			}
			files, err := filepath.Glob(filepath.Join(dir, "log", "recap", "*-"+task.ID+"-*.jsonl"))
			if err != nil || len(files) != 1 {
				t.Fatalf("trace for %s: %v, %v", task.ID, files, err)
			}
			data, err := os.ReadFile(files[0])
			if err != nil || strings.Contains(string(data), "private") {
				t.Fatalf("could not read a redacted recap trace: %v, %s", err, data)
			}
			var events []recapTraceEvent
			for _, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
				var event recapTraceEvent
				if err := json.Unmarshal([]byte(line), &event); err != nil {
					t.Fatal(err)
				}
				events = append(events, event)
			}
			first, last := events[0], events[len(events)-1]
			if first.TaskID != task.ID || first.Purpose != task.Prompt || first.Status != "started" || last.Status != tc.wantStatus || last.At.Before(first.At) {
				t.Fatalf("unexpected trace: %s", data)
			}
			if tc.missingTool {
				if last.ErrorCode == "" {
					t.Fatal("missing worker failure reason")
				}
			} else {
				status, code := "tool_returned", ""
				if tc.toolErr != nil {
					status, code = "tool_failed", CodeToolExecutionFailed
				}
				if len(events) != 3 || events[1].Tool != "inspect" || events[1].Status != status || events[1].ErrorCode != code {
					t.Fatalf("unexpected tool result: %s", data)
				}
			}

			server := &Server{episodeStore: NewTaskEpisodeStore(plane.episodes.rootDir)}
			server.SetAgentTasks(manager)
			for _, path := range []string{"/api/agent-tasks/" + task.ID, "/api/agent-tasks/history/" + task.ID} {
				w := httptest.NewRecorder()
				req := httptest.NewRequest(http.MethodGet, path, nil)
				if strings.Contains(path, "/history/") {
					server.handleTaskHistory(w, req)
				} else {
					server.handleAgentTasks(w, req)
				}
				if w.Code != http.StatusNotFound {
					t.Fatalf("GET %s returned %d", path, w.Code)
				}
			}
			w := httptest.NewRecorder()
			server.handleAgentTasks(w, httptest.NewRequest(http.MethodGet, "/api/agent-tasks", nil))
			var queue agentTaskListResponse
			if err := json.Unmarshal(w.Body.Bytes(), &queue); err != nil || len(queue.Tasks) != 0 || queue.HasHistory == nil || *queue.HasHistory {
				t.Fatalf("recap visible in task queue or history: %s", w.Body)
			}
		})
	}
}
