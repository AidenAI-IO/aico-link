package main

import (
	"context"
	"reflect"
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

func (fakeWorkerRuntime) WorkerSessionID(string) string { return "" }

func (fakeWorkerRuntime) ValidateWorkerContext(string, string) error { return nil }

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
