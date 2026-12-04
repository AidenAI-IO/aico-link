package agent

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"aico-agent/internal/agent/messages"
	"aico-agent/internal/agent/model"
	"aico-agent/internal/agenttask"
	"github.com/tmc/langchaingo/llms"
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

func TestWorkerUserMessageKeepsAFollowUpWithItsGoal(t *testing.T) {
	if got := WorkerUserMessage("open the app", "open the app"); got != "open the app" {
		t.Fatalf("first run = %q", got)
	}
	got := WorkerUserMessage("open the app", "The user finished signing in.")
	if !strings.Contains(got, "open the app") || !strings.Contains(got, "finished signing in") {
		t.Fatalf("follow-up = %q", got)
	}
	updated := "The task goal has been updated. Replace the previous goal with this complete new goal:\nopen settings"
	if got := WorkerUserMessage("open settings", updated); got != updated {
		t.Fatalf("goal update was wrapped again: %q", got)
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

func TestWorkerBackgroundRunsBoundToolWithoutDevice(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	lookup := toolCallResponse("lookup", "lookup", `{}`)
	lookup.Choices[0].ReasoningContent = "provider reasoning for lookup"
	model := &workerReplayModel{scriptedModel: &scriptedModel{responses: []*llms.ContentResponse{lookup, contentResponse("ready")}}}
	manager := testWorkerTasks(t, model, nil)
	task, err := manager.Submit(agenttask.Request{Kind: agenttask.KindBackground, SystemPrompt: "Check the release.", Prompt: "Get the status.", Tools: []agenttask.Tool{agenttask.Bind(memoryTool{
		name: "lookup", description: "Look up the release", schema: objectArgsSchema(nil),
		call: func(string) (string, error) { return "release-available", nil },
	})}})
	if err != nil {
		t.Fatal(err)
	}
	result, err := manager.Wait(ctx, task.ID)
	if err != nil || result.Result != "ready" || len(model.messages) != 2 || !runtimeModelCallToolResponseContains(model.messages[1], "release-available") {
		t.Fatalf("background task=%+v calls=%d err=%v", result, len(model.messages), err)
	}
	for _, msg := range model.history {
		if msg.ReasoningContent == lookup.Choices[0].ReasoningContent {
			return
		}
	}
	t.Fatal("second tool turn lost the provider's reasoning content")
}
