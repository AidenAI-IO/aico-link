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

// Background work the foreground submits is queued with its complete
// definition: the lookup prompt, only the registered lookup tools, and the
// current local time. The queued task runs with exactly that definition.
func TestBackgroundWorkerRequestAssemblesTheLookupDefinition(t *testing.T) {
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

	req := rt.BackgroundWorkerRequest("Find today's weather in Hangzhou.")
	if req.Kind != agenttask.KindBackground || req.Prompt != "Find today's weather in Hangzhou." || req.SystemPrompt != backgroundWorkerSystemPrompt {
		t.Fatalf("request = %+v", req)
	}
	if !strings.HasPrefix(req.Material, "Current local time: ") {
		t.Fatalf("material = %q, want the current local time", req.Material)
	}
	var names []string
	for _, tool := range req.Tools {
		names = append(names, tool.Name())
	}
	if !slices.Contains(names, "web_search") || !slices.Contains(names, "recall_memory") {
		t.Fatalf("tools = %v, want the registered lookup tools", names)
	}
	for _, name := range names {
		if !slices.Contains(backgroundWorkerToolNames, name) {
			t.Fatalf("tools = %v, %q is not a lookup tool", names, name)
		}
	}

	result, err := rt.RunWorker(context.Background(), "task-weather", RunRequest{Input: req.Prompt, Worker: &req})
	if err != nil || result.Output != "Hangzhou is sunny today." {
		t.Fatalf("result = %+v, err = %v", result, err)
	}
	if got := modelToolNames(m.tools[0]); !slices.Equal(got, names) {
		t.Fatalf("model saw tools %v, want the queued %v", got, names)
	}
	if !runtimeModelCallContains(m.messages[0], "cannot see or operate the phone") ||
		!runtimeModelCallContains(m.messages[0], "Find today's weather in Hangzhou.") ||
		!runtimeModelCallContains(m.messages[0], "Current local time: ") {
		t.Fatalf("first call lacks the prompt, goal or time: %+v", m.messages[0])
	}
	if !runtimeModelCallToolResponseContains(m.messages[1], "sunny, 18C") {
		t.Fatalf("lookup result did not reach the model: %+v", m.messages[1])
	}
}

// A background task submitted without a definition is not given one when it
// runs: every producer, the foreground included, defines its worker.
func TestBackgroundTaskWithoutADefinitionRunsWithoutTools(t *testing.T) {
	cfg := withTestConfigDir(t, Config{Model: ModelConfig{Provider: "fake"}})
	m := &scriptedModel{responses: []*llms.ContentResponse{contentResponse("summary")}}
	rt := NewRuntimeWithDeps(cfg, &testModelResolver{model: m}, NewMemoryManager(""),
		&ToolSet{tools: map[string]langtools.Tool{"web_search": namedTestTool("web_search", "x")}}, NewSkillIndex())
	t.Cleanup(func() { _ = rt.Close() })

	worker := &agenttask.Request{Kind: agenttask.KindBackground, SystemPrompt: "Summarize the notes.", Prompt: "Summarize."}
	if _, err := rt.RunWorker(context.Background(), "task-summary", RunRequest{Input: worker.Prompt, Worker: worker}); err != nil {
		t.Fatal(err)
	}
	if len(m.tools[0]) != 0 || runtimeModelCallContains(m.messages[0], "cannot see or operate the phone") {
		t.Fatalf("the run added a definition: tools=%v messages=%+v", modelToolNames(m.tools[0]), m.messages[0])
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
