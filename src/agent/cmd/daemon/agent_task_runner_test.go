package main

import (
	"context"
	"reflect"
	"strings"
	"testing"
	"time"

	"aico-agent/internal/agent"
	"aico-agent/internal/agenttask"
)

type fakeWorkerRuntime struct{ requests chan agent.RunRequest }

func (f fakeWorkerRuntime) RunWorker(_ context.Context, _ string, req agent.RunRequest) (agent.RunResult, error) {
	f.requests <- req
	return agent.RunResult{Output: "answer"}, nil
}

func TestWorkerRunsSubmittedDefinitionForEveryKind(t *testing.T) {
	runtime := fakeWorkerRuntime{requests: make(chan agent.RunRequest, 1)}
	manager := agenttask.NewManager(runtimeAgentTaskRunner{runtime: runtime})
	defer manager.Close()

	for _, req := range []agenttask.Request{
		{Kind: agenttask.KindRecap, Prompt: "Review notes"},
		{Kind: agenttask.KindGUI, Prompt: "Open the app", Tools: agenttask.NamedTools("shell")},
		{Kind: agenttask.KindBackground, Prompt: "Find the release notes", Tools: agenttask.NamedTools("search")},
		{Kind: agenttask.KindBackground, SystemPrompt: "Review notes", Prompt: "Summarize", Tools: agenttask.NamedTools("view")},
		{Kind: agenttask.KindRecap, SystemPrompt: "Maintain the profile", Prompt: "Review preferences", Tools: agenttask.NamedTools("edit")},
	} {
		task, err := manager.Submit(req)
		if err != nil {
			t.Fatal(err)
		}
		completed := waitWorkerStatus(t, manager, task.ID, agenttask.StatusCompleted)
		if completed.Result != "answer" {
			t.Fatalf("%s result = %q", task.Kind, completed.Result)
		}
		run := <-runtime.requests
		if run.Input != req.Prompt || !reflect.DeepEqual(run.Worker, &task.Request) {
			t.Fatalf("%s run = %+v", task.Kind, run)
		}
	}
}

type rerunWorkerRuntime func(agent.RunRequest) agent.RunResult

func (f rerunWorkerRuntime) RunWorker(_ context.Context, _ string, req agent.RunRequest) (agent.RunResult, error) {
	return f(req), nil
}

// A goal update that lands after the last steer check discards the run. A
// background rerun has no transcript, so it must be told what already happened.
func TestBackgroundRerunKnowsCompletedCreates(t *testing.T) {
	for _, kind := range []agenttask.Kind{agenttask.KindBackground, agenttask.KindGUI} {
		t.Run(string(kind), func(t *testing.T) {
			var manager *agenttask.Manager
			ids := make(chan string, 1)
			var inputs []string
			manager = agenttask.NewManager(runtimeAgentTaskRunner{runtime: rerunWorkerRuntime(func(req agent.RunRequest) agent.RunResult {
				inputs = append(inputs, req.Input)
				switch len(inputs) {
				case 1:
					req.EventHandler(agent.RunEvent{Type: "tool_result", ToolName: "bridge_calendar",
						ToolInput: `{"action":"create","title":"Dentist"}`, Content: `{"event_id":"event-1"}`})
					req.EventHandler(agent.RunEvent{Type: "tool_result", ToolName: "bridge_contacts",
						ToolInput: `{"action":"create","name":"Failed Person"}`, Content: "not connected", IsError: true})
					if _, err := manager.Update(<-ids, "Add the dentist and tell me the weather"); err != nil {
						t.Error(err)
					}
				case 2:
					if _, err := manager.Update(<-ids, "Add the dentist only"); err != nil {
						t.Error(err)
					}
				}
				return agent.RunResult{Output: "answer"}
			})})
			defer manager.Close()
			task, err := manager.Submit(agenttask.Request{Kind: kind, Prompt: "Add the dentist"})
			if err != nil {
				t.Fatal(err)
			}
			ids <- task.ID
			ids <- task.ID
			waitWorkerStatus(t, manager, task.ID, agenttask.StatusCompleted)
			if len(inputs) != 3 {
				t.Fatalf("runs = %d, want 3", len(inputs))
			}
			for _, input := range inputs[1:] {
				for _, want := range []string{"Dentist", "event-1"} {
					if got := strings.Contains(input, want); got != (kind == agenttask.KindBackground) {
						t.Errorf("%s rerun names %q = %t: %s", kind, want, got, input)
					}
				}
				if strings.Contains(input, "Failed Person") {
					t.Errorf("rerun lists a failed create as done: %s", input)
				}
			}
			if !strings.Contains(inputs[2], "Add the dentist only") {
				t.Errorf("last rerun lost the newest goal: %s", inputs[2])
			}
		})
	}
}

func waitWorkerStatus(t *testing.T, manager *agenttask.Manager, id string, status agenttask.Status) agenttask.Task {
	t.Helper()
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		task, ok := manager.Query(id)
		if ok && task.Status == status {
			return task
		}
		time.Sleep(time.Millisecond)
	}
	task, _ := manager.Query(id)
	t.Fatalf("task %s status = %q, want %q (%+v)", id, task.Status, status, task)
	return task
}
