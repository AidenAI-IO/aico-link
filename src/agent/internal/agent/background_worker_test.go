package agent

import (
	"context"
	"slices"
	"strings"
	"testing"

	"aico-agent/internal/agenttask"

	"github.com/tmc/langchaingo/llms"
	langtools "github.com/tmc/langchaingo/tools"
)

func namedTestTool(name, output string) langtools.Tool {
	return memoryTool{
		name: name, description: "Test tool " + name, schema: objectArgsSchema(nil),
		call: func(context.Context, string) (string, error) { return output, nil },
	}
}

func modelToolNames(tools []llms.Tool) []string {
	names := make([]string, 0, len(tools))
	for _, tool := range tools {
		if tool.Function != nil {
			names = append(names, tool.Function.Name)
		}
	}
	return names
}

// Background work created by the foreground carries no definition. Its worker
// gets the built-in lookup definition: only device-free lookup and recall
// tools, no user channel, and the current local time in its task message.
func TestForegroundBackgroundTaskUsesTheBuiltInDefinition(t *testing.T) {
	cfg := withTestConfigDir(t, Config{Model: ModelConfig{Provider: "fake"}})
	m := &scriptedModel{responses: []*llms.ContentResponse{
		toolCallResponse("search-1", "web_search", `{}`),
		contentResponse("Hangzhou is sunny today."),
	}}
	registered := map[string]langtools.Tool{
		"web_search":          namedTestTool("web_search", "sunny, 18C"),
		"recall_memory":       namedTestTool("recall_memory", "no memories"),
		"shell":               namedTestTool("shell", "ran"),
		"schedule":            namedTestTool("schedule", "scheduled"),
		"request_user_action": NewHumanHandoffTool(),
	}
	rt := NewRuntimeWithDeps(cfg, &testModelResolver{model: m}, NewMemoryManager(""), &ToolSet{tools: registered}, NewSkillIndex())
	t.Cleanup(func() { _ = rt.Close() })

	worker := &agenttask.Request{Kind: agenttask.KindBackground, Prompt: "Find today's weather in Hangzhou."}
	result, err := rt.RunWorker(context.Background(), "task-weather", RunRequest{Input: worker.Prompt, Worker: worker})
	if err != nil || result.Output != "Hangzhou is sunny today." {
		t.Fatalf("result = %+v, err = %v", result, err)
	}
	got := modelToolNames(m.tools[0])
	if !slices.Contains(got, "web_search") || !slices.Contains(got, "recall_memory") {
		t.Fatalf("background tools = %v, want the registered lookup tools", got)
	}
	for _, name := range got {
		if !slices.Contains(backgroundWorkerToolNames, name) {
			t.Fatalf("background tools = %v, %q is not a lookup tool", got, name)
		}
	}
	if !runtimeModelCallContains(m.messages[0], "cannot see or operate the phone") {
		t.Fatalf("background worker missed its system prompt: %+v", m.messages[0])
	}
	if !runtimeModelCallContains(m.messages[0], "Find today's weather in Hangzhou.") || !runtimeModelCallContains(m.messages[0], "Current local time: ") {
		t.Fatalf("background task message lacks the goal or the current time: %+v", m.messages[0])
	}
	if !runtimeModelCallToolResponseContains(m.messages[1], "sunny, 18C") {
		t.Fatalf("lookup result did not reach the model: %+v", m.messages[1])
	}
	if worker.SystemPrompt != "" || len(worker.Tools) != 0 {
		t.Fatalf("the stored task definition changed: %+v", worker)
	}
}

// A producer that defines its own background worker keeps that definition.
func TestProducerBackgroundTaskKeepsItsDefinition(t *testing.T) {
	cfg := withTestConfigDir(t, Config{Model: ModelConfig{Provider: "fake"}})
	m := &scriptedModel{responses: []*llms.ContentResponse{contentResponse("summary")}}
	rt := NewRuntimeWithDeps(cfg, &testModelResolver{model: m}, NewMemoryManager(""),
		&ToolSet{tools: map[string]langtools.Tool{"web_search": namedTestTool("web_search", "x")}}, NewSkillIndex())
	t.Cleanup(func() { _ = rt.Close() })

	worker := &agenttask.Request{Kind: agenttask.KindBackground, SystemPrompt: "Summarize the notes.", Prompt: "Summarize."}
	if _, err := rt.RunWorker(context.Background(), "task-summary", RunRequest{Input: worker.Prompt, Worker: worker}); err != nil {
		t.Fatal(err)
	}
	if len(m.tools[0]) != 0 || !runtimeModelCallContains(m.messages[0], "Summarize the notes.") || runtimeModelCallContains(m.messages[0], "cannot see or operate the phone") {
		t.Fatalf("producer definition was replaced: tools=%v messages=%+v", modelToolNames(m.tools[0]), m.messages[0])
	}
}

// Background work must never wait for the device lane, and it cannot pause:
// its in-memory conversation does not survive a user-action resume.
func TestBackgroundWorkerToolsNeedNoDevice(t *testing.T) {
	for _, name := range backgroundWorkerToolNames {
		if workerToolRequiresDevice(name) {
			t.Errorf("background tool %q requires the device", name)
		}
		if strings.Contains(name, "user_action") {
			t.Errorf("background tool %q would pause an in-memory conversation", name)
		}
	}
}
