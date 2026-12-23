package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"aico-agent/internal/agent"
	"aico-agent/internal/agenttask"
)

func TestUserAgentQuerySummarizesWorkerProgress(t *testing.T) {
	type request struct {
		Messages []json.RawMessage `json:"messages"`
		Tools    []json.RawMessage `json:"tools"`
		Model    string            `json:"model"`
		Stream   bool              `json:"stream"`
	}
	var summaryCalls atomic.Int32
	var failFirstSummary, truncateFirstSummary atomic.Bool
	workerTurns := make(chan request, 2)
	summaryTurns := make(chan request, 8)
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body request
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil || len(body.Messages) == 0 {
			t.Errorf("invalid provider request: %v", err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		last := string(body.Messages[len(body.Messages)-1])
		first := strings.Contains(string(body.Messages[0]), "first worker instructions")
		if strings.Contains(last, "Summarize the current progress") {
			summaryCalls.Add(1)
			select {
			case summaryTurns <- body:
			default:
				t.Error("unexpected extra summary request")
			}
			if first && failFirstSummary.Load() {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			label, finishReason := "second summary", "stop"
			if first {
				label = "first summary"
				if truncateFirstSummary.Load() {
					label, finishReason = "<think>unfinished reasoning", "length"
				}
			}
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprintf(w, `data: {"choices":[{"index":0,"delta":{"content":%q},"finish_reason":%q}]}`+"\n\ndata: [DONE]\n\n", label, finishReason)
			return
		}
		if strings.Contains(last, `"role":"tool"`) {
			workerTurns <- body
			<-r.Context().Done()
			return
		}
		toolName := "second_observation"
		if first {
			toolName = "first_observation"
		}
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprintf(w, `data: {"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call_test","type":"function","function":{"name":%q,"arguments":"{}"}}]},"finish_reason":"tool_calls"}]}`+"\n\ndata: [DONE]\n\n", toolName)
	}))
	defer provider.Close()

	cfg := agent.DefaultConfig()
	cfg.ConfigDir = t.TempDir()
	cfg.Model = agent.ModelConfig{
		Provider: "openai", Model: "progress-test", HelperModel: "summary-test", APIKey: "test-key",
		BaseURL: provider.URL + "/v1", APIMode: "chat_completions",
		ContextWindow: 32768, ModelMaxOutputTokens: 1024,
	}
	runtime := agent.NewRuntimeWithDeps(cfg, agent.NewModelManager(cfg.Model, agent.ProxyConfig{}), agent.NewMemoryManager(""), nil, agent.NewSkillIndex())
	defer runtime.Close()
	tasks := newAgentTaskManager(runtime, nil)
	defer tasks.Close()
	query := realtimeVoiceToolExecutor{runtime: runtime, tasks: tasks}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	call := func(args string, wantTasks, wantCalls int) []realtimeTask {
		t.Helper()
		before := summaryCalls.Load()
		output := query.call(ctx, realtimeQueryTaskTool, args)
		var result realtimeTaskQuery
		if err := json.Unmarshal([]byte(output), &result); err != nil || len(result.Tasks) != wantTasks || result.Tasks == nil {
			t.Fatalf("query result = %s, err = %v", output, err)
		}
		if calls := summaryCalls.Load() - before; int(calls) != wantCalls {
			t.Fatalf("query made %d summary requests, want %d", calls, wantCalls)
		}
		return result.Tasks
	}
	call(`{}`, 0, 0)

	workerPrefixes := make(map[string]request)
	start := func(label string) string {
		t.Helper()
		task, err := tasks.Submit(agenttask.Request{
			Kind: agenttask.KindBackground, Prompt: label + " goal", SystemPrompt: label + " worker instructions",
			Tools: []agenttask.Tool{agenttask.Bind(&fakeRealtimeTool{name: label + "_observation", output: label + " milestone"})},
		})
		if err != nil {
			t.Fatal(err)
		}
		select {
		case workerPrefixes[label] = <-workerTurns:
		case <-ctx.Done():
			t.Fatal("worker did not make its second model request")
		}
		return task.ID
	}
	first, second := start("first"), start("second")
	// A stale task ID should refresh the foreground's list without forking
	// the active workers just to report the error.
	output := query.call(ctx, realtimeCancelTaskTool, `{"task_id":"missing"}`)
	var rejected struct {
		Error string         `json:"error"`
		Tasks []realtimeTask `json:"tasks"`
	}
	if err := json.Unmarshal([]byte(output), &rejected); err != nil || rejected.Error == "" ||
		len(rejected.Tasks) != 2 || rejected.Tasks[0].ID != second || rejected.Tasks[1].ID != first || summaryCalls.Load() != 0 {
		t.Fatalf("stale cancellation = %s, summary calls = %d, err = %v", output, summaryCalls.Load(), err)
	}
	assertFork := func(fork request) {
		t.Helper()
		label := "second"
		if strings.Contains(string(fork.Messages[0]), "first worker instructions") {
			label = "first"
		}
		prefix := workerPrefixes[label]
		if prefix.Model != cfg.Model.Model || fork.Model != cfg.Model.HelperModel {
			t.Fatalf("worker model = %q, summary model = %q", prefix.Model, fork.Model)
		}
		if fork.Stream != prefix.Stream || !reflect.DeepEqual(fork.Tools, prefix.Tools) || len(fork.Tools) != 2 { // Its own tool and finish.
			t.Fatalf("fork changed %s worker streaming or tools", label)
		}
		if len(fork.Messages) != len(prefix.Messages)+1 || !reflect.DeepEqual(fork.Messages[:len(prefix.Messages)], prefix.Messages) {
			t.Fatalf("fork changed %s worker message prefix: %s", label, fork.Messages)
		}
	}
	for range 2 {
		views := call(fmt.Sprintf(`{"task_id":%q}`, first), 1, 1)
		if got := views[0]; got.ID != first || got.Summary != "first summary" || got.SummaryError != "" {
			t.Fatalf("unexpected first task query result: %+v", got)
		}
		assertFork(<-summaryTurns)
	}
	truncateFirstSummary.Store(true)
	views := call(fmt.Sprintf(`{"task_id":%q}`, first), 1, 1)
	if got := views[0]; got.Summary != "" || got.SummaryError == "" {
		t.Fatalf("truncated output must return a summary error: %+v", got)
	}
	assertFork(<-summaryTurns)
	failFirstSummary.Store(true)
	for _, view := range call(`{}`, 2, 2) {
		switch view.ID {
		case first:
			if view.SummaryError == "" || view.Summary != "" {
				t.Fatalf("first task should report a summary error: %+v", view)
			}
		case second:
			if view.Summary != "second summary" || view.SummaryError != "" {
				t.Fatalf("second task should have its own summary: %+v", view)
			}
		default:
			t.Fatalf("unexpected task in batch result: %+v", view)
		}
		assertFork(<-summaryTurns)
	}
}
