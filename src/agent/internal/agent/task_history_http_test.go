package agent

import (
	"context"
	"encoding/json"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"aico-agent/internal/agenttask"
	"github.com/tmc/langchaingo/llms"
)

func TestAgentTaskHistoryAvailabilityExcludesActiveTasks(t *testing.T) {
	store := NewTaskEpisodeStore(t.TempDir())
	tasks := &fakeAgentTasks{tasks: []agenttask.Task{{ID: "task_one", Status: agenttask.StatusRunning}}}
	server := &Server{episodeStore: store}
	server.SetAgentTasks(tasks)

	check := func(want bool) {
		t.Helper()
		response := httptest.NewRecorder()
		server.handleAgentTasks(response, httptest.NewRequest(http.MethodGet, "/api/agent-tasks", nil))
		var got agentTaskListResponse
		if err := json.Unmarshal(response.Body.Bytes(), &got); err != nil {
			t.Fatal(err)
		}
		if response.Code != http.StatusOK || got.HasHistory == nil || *got.HasHistory != want {
			t.Fatalf("has_history should be %t, got %d %s", want, response.Code, response.Body)
		}
	}
	for _, id := range []string{"", "benchmark-123"} {
		_, err := store.AddEpisode(context.Background(), TaskEpisode{
			ID: "ep_hidden_" + id, TaskID: id, UserGoal: "Non-task execution",
			StartedAt: "2026-11-20T02:39:00Z", EndedAt: "2026-11-20T02:39:02Z",
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	check(false)
	episode := TaskEpisode{
		ID: "ep_one", TaskID: tasks.tasks[0].ID, UserGoal: "Check the weather",
		StartedAt: "2026-11-20T02:40:00Z", EndedAt: "2026-11-20T02:40:02Z",
		Outcome: TaskEpisodeOutcome{Success: true},
	}
	if _, err := store.AddEpisode(context.Background(), episode); err != nil {
		t.Fatal(err)
	}
	check(false)
	tasks.tasks = nil
	check(true)
}

func TestAgentTaskHistoryGroupsExecutionsAndProjectsToolFailures(t *testing.T) {
	store := NewTaskEpisodeStore(t.TempDir())
	created := "2026-11-20T02:45:47Z"
	longResult := strings.TrimSpace(strings.Repeat("Weather app result\n", 60))
	first := TaskEpisode{
		ID: "ep_first", TaskID: "task_weather", TaskCreatedAt: created,
		UserGoal: "Check the weather", StartedAt: "2026-11-20T02:45:57Z", EndedAt: "2026-11-20T02:46:00Z",
		Outcome: TaskEpisodeOutcome{Success: true},
		Extra: map[string]interface{}{
			"model_name": "gpt-6-luna", "model_provider_host": "apibest.ai", "total_duration_ms": 3000,
			"prompt_tokens": 14000, "cached_prompt_tokens": 14000, "completion_tokens": 0,
			"official_price_estimate_usd": 0.001,
		},
	}
	resumed := TaskEpisode{
		ID: "ep_resumed", TaskID: first.TaskID, TaskCreatedAt: created,
		UserGoal: "Continue", StartedAt: "2026-11-20T02:46:10Z", EndedAt: "2026-11-20T02:46:30Z",
		Outcome: TaskEpisodeOutcome{Success: true},
		Extra: map[string]interface{}{
			"model_name": "gpt-6-luna", "model_provider_host": "apibest.ai", "total_duration_ms": 20000,
			"prompt_tokens": 60156, "cached_prompt_tokens": 57552, "completion_tokens": 71,
		},
		Events: []TaskEpisodeEvent{
			{Type: "tool_result", ToolName: toolBridgeContacts, Content: "Private contact payload"},
			{Type: "tool_result", ToolName: "open_app", Content: longResult},
			{Type: runEventToolCall, ToolName: "weather", ToolInput: "Private tool argument"},
			{Type: "tool_result", ToolName: "weather", Ts: "2026-11-20T02:46:22Z", IsError: true,
				ToolError: NewToolError(CodeToolExecutionFailed, "Get https://weather.example/private?secret=secret: net/http: TLS handshake timeout")},
		},
	}
	active := TaskEpisode{
		ID: "ep_waiting", TaskID: "task_waiting", UserGoal: "Waiting for a user",
		StartedAt: "2026-11-20T02:41:00Z", EndedAt: "2026-11-20T02:42:00Z",
		Outcome: TaskEpisodeOutcome{Success: true},
	}
	legacy := TaskEpisode{
		ID: "ep_legacy", UserGoal: "An older run", StartedAt: "2026-11-19T02:45:57Z", EndedAt: "2026-11-19T02:46:00Z",
		Outcome: TaskEpisodeOutcome{FailureReason: "context canceled"},
	}
	for _, episode := range []TaskEpisode{first, resumed, active, legacy} {
		if _, err := store.AddEpisode(context.Background(), episode); err != nil {
			t.Fatal(err)
		}
	}
	server := &Server{episodeStore: NewTaskEpisodeStore(store.rootDir)}
	server.SetAgentTasks(&fakeAgentTasks{tasks: []agenttask.Task{{ID: active.TaskID, Status: agenttask.StatusRunning}}})
	get := func(path string, target interface{}) string {
		t.Helper()
		response := httptest.NewRecorder()
		server.handleTaskHistory(response, httptest.NewRequest(http.MethodGet, path, nil))
		if response.Code != http.StatusOK {
			t.Fatalf("GET %s returned %d: %s", path, response.Code, response.Body)
		}
		if err := json.Unmarshal(response.Body.Bytes(), target); err != nil {
			t.Fatal(err)
		}
		return response.Body.String()
	}
	var page taskHistoryPage
	get("/api/agent-tasks/history", &page)
	if len(page.Tasks) != 1 {
		t.Fatalf("unexpected history: %+v", page.Tasks)
	}
	row := page.Tasks[0]
	if row.ID != first.TaskID || row.Prompt != first.UserGoal || row.Status != "tool_error" ||
		row.DurationMS != 43000 || row.Tokens == nil || row.Tokens.Total != 74227 ||
		row.Cost != nil {
		t.Fatalf("unexpected task summary: %+v", row)
	}
	var detail taskHistoryDetail
	body := get("/api/agent-tasks/history/"+row.ID, &detail)
	if detail.ExecutionMS != 23000 || detail.Error != "TLS handshake timeout" ||
		len(detail.Steps) != 3 || detail.Steps[0].Detail != "" || detail.Steps[1].Detail != longResult ||
		detail.Steps[2].Status != "failed" || detail.Steps[2].Tool != "weather" ||
		detail.Steps[2].Detail != "TLS handshake timeout" {
		t.Fatalf("unexpected task detail: %+v", detail)
	}
	for _, private := range []string{"Private contact payload", "Private tool argument", "weather.example"} {
		if strings.Contains(body, private) {
			t.Fatalf("history exposed %q in %s", private, body)
		}
	}
}

func TestAgentTaskHistoryPreservesWorkerProgress(t *testing.T) {
	plane := NewFilesystemMemoryPlane(t.TempDir(), DefaultMemoryExtractionConfig(), nil)
	model := &scriptedModel{responses: []*llms.ContentResponse{
		contentResponse("<progress>Found the order.</progress>"),
		contentResponse("<progress>Checked shipping.</progress>\nIt shipped today."),
	}}
	rt := &Runtime{models: &testModelResolver{model: model}, memoryPlane: plane}
	task := &agenttask.Request{Kind: agenttask.KindBackground, Prompt: "Check the order."}
	if _, err := rt.RunWorker(t.Context(), "task_order", RunRequest{Worker: task, Input: task.Prompt}); err != nil {
		t.Fatal(err)
	}
	server := &Server{episodeStore: NewTaskEpisodeStore(plane.episodes.rootDir)}
	response := httptest.NewRecorder()
	server.handleTaskHistory(response, httptest.NewRequest(http.MethodGet, "/api/agent-tasks/history/task_order", nil))
	var detail taskHistoryDetail
	if err := json.Unmarshal(response.Body.Bytes(), &detail); err != nil {
		t.Fatalf("history response: %s, %v", response.Body, err)
	}
	if detail.Result != "It shipped today." || len(detail.Steps) != 2 ||
		detail.Steps[0].Kind != "progress" || detail.Steps[0].Detail != "Found the order." ||
		detail.Steps[1].Detail != "Checked shipping." || detail.Steps[1].At == "" {
		t.Fatalf("unexpected saved task details: %+v", detail)
	}
}

func TestAgentTaskHistoryUsesTelemetryCostFallback(t *testing.T) {
	provider := map[string]any{"cost_usd": 0.0, "estimated_cost": 1.0}
	estimate := map[string]any{"estimated_cost": 0.125}
	for _, tc := range []struct {
		name  string
		calls []map[string]any
		want  *taskHistoryCost
	}{
		{"provider first", []map[string]any{provider}, &taskHistoryCost{Source: "provider"}},
		{"telemetry estimate", []map[string]any{estimate}, &taskHistoryCost{USD: 0.125, Estimated: true, Source: "telemetry"}},
		{"mixed", []map[string]any{provider, estimate, nil}, &taskHistoryCost{USD: 0.125, Estimated: true, Source: "mixed", Partial: true}},
		{"unavailable", []map[string]any{{"total_tokens": 12000}}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			metrics := &RunMetrics{}
			for _, info := range tc.calls {
				res := &llms.ContentResponse{Choices: []*llms.ContentChoice{{GenerationInfo: info}}}
				recordModelCallMetrics(metrics, res, time.Now())
			}
			episode := NewEpisodeRecorder(MemoryRetrieveRequest{Input: "task"}, MemoryContext{}).
				Finish("", metrics, nil, nil, nil)
			got, ok := taskHistoryEpisodeCost(episode)
			if tc.want == nil {
				if ok {
					t.Fatalf("cost = %+v, want unavailable", got)
				}
				return
			}
			if !ok || got != *tc.want {
				t.Fatalf("cost = %+v (%t), want %+v", got, ok, *tc.want)
			}
			if got.Estimated && metrics.CostUSD != nil {
				t.Fatal("telemetry estimates must not appear as provider billing")
			}
		})
	}
	if got := telemetryCostDetailsFromMap(provider)["total"]; math.Abs(got) > 0 {
		t.Fatalf("Langfuse telemetry replaced the provider's zero cost: %v", got)
	}
}

func TestAgentTaskHistoryDelete(t *testing.T) {
	memoryDir := t.TempDir()
	store := NewTaskEpisodeStore(filepath.Join(memoryDir, "episodes"))
	for _, episode := range []TaskEpisode{
		{ID: "ep_first", TaskID: "task_weather", StartedAt: "2026-11-20T02:40:00Z", EndedAt: "2026-11-20T02:41:00Z"},
		{ID: "ep_cited", TaskID: "task_weather", StartedAt: "2026-11-20T02:42:00Z", EndedAt: "2026-11-20T02:43:00Z"},
		// A partial deletion hid only the execution newer than the weather cursor.
		{ID: "ep_other_hidden", TaskID: "task_other", HistoryHidden: true, StartedAt: "2026-11-20T02:48:00Z", EndedAt: "2026-11-20T02:49:00Z"},
		{ID: "ep_other", TaskID: "task_other", StartedAt: "2026-11-20T02:38:00Z", EndedAt: "2026-11-20T02:39:00Z"},
		{ID: "ep_older", TaskID: "task_older", StartedAt: "2026-11-20T02:36:00Z", EndedAt: "2026-11-20T02:37:00Z"},
		{ID: "ep_newer", TaskID: "task_newer", StartedAt: "2026-11-20T02:44:00Z", EndedAt: "2026-11-20T02:45:00Z"},
		{ID: "ep_active", TaskID: "task_active", StartedAt: "2026-11-20T02:46:00Z", EndedAt: "2026-11-20T02:47:00Z"},
	} {
		episode.UserGoal, episode.Outcome.Success = "Check the weather", true
		if _, err := store.AddEpisode(t.Context(), episode); err != nil {
			t.Fatal(err)
		}
	}
	longTerm := NewLongTermMemoryStore(filepath.Join(memoryDir, "long_term"))
	if _, err := longTerm.AddMemory(t.Context(), MemoryItem{
		Type: "fact", Priority: 50, Title: "evidence", Content: "cites an execution",
		EvidenceExcerpts: []string{"e"},
		EvidenceRefs:     []MemorySourceRef{{Type: "episode", ID: "ep_cited"}},
	}); err != nil {
		t.Fatal(err)
	}
	server := &Server{episodeStore: store, userFilesMemoryDir: memoryDir}
	server.SetAgentTasks(&fakeAgentTasks{tasks: []agenttask.Task{{ID: "task_active", Status: agenttask.StatusRunning}}})
	request := func(method, path string) *httptest.ResponseRecorder {
		response := httptest.NewRecorder()
		server.handleTaskHistory(response, httptest.NewRequest(method, "/api/agent-tasks/history"+path, nil))
		return response
	}
	for _, check := range []struct {
		path string
		want int
	}{
		{"", http.StatusMethodNotAllowed},
		{"/task_active", http.StatusNotFound},
		{"/task_missing", http.StatusNotFound},
		{"/task_weather", http.StatusNoContent},
		{"/task_weather", http.StatusNotFound},
	} {
		if got := request(http.MethodDelete, check.path); got.Code != check.want {
			t.Fatalf("DELETE %q = %d %s, want %d", check.path, got.Code, got.Body, check.want)
		}
	}
	// Rebuilding the index from disk must not bring the task back.
	if err := store.RebuildIndex(t.Context()); err != nil {
		t.Fatal(err)
	}
	checkPage := func(query string, want ...string) {
		t.Helper()
		var page taskHistoryPage
		if err := json.Unmarshal(request(http.MethodGet, query).Body.Bytes(), &page); err != nil {
			t.Fatal(err)
		}
		var got []string
		for _, task := range page.Tasks {
			got = append(got, task.ID)
		}
		if !slices.Equal(got, want) {
			t.Fatalf("history %q = %v, want %v", query, got, want)
		}
	}
	checkPage("", "task_newer", "task_other", "task_older")
	checkPage("?before=task_weather", "task_other", "task_older")
	checkPage("?before=task_other", "task_older")
	if got := request(http.MethodDelete, "/task_other"); got.Code != http.StatusNoContent {
		t.Fatalf("delete partially hidden task = %d %s", got.Code, got.Body)
	}
	checkPage("?before=task_other", "task_older")
	if err := store.RebuildIndex(t.Context()); err != nil {
		t.Fatal(err)
	}
	checkPage("?before=task_other", "task_older")
	for _, id := range []string{"ep_first", "ep_cited", "ep_other"} {
		if _, err := os.Stat(filepath.Join(store.rootDir, "2026", id, "episode.yaml")); err != nil {
			t.Fatal(err)
		}
	}
}

type historyQueue struct{ fakeAgentTasks }

func (q *historyQueue) Submit(req agenttask.Request) (agenttask.Task, error) {
	task := agenttask.Task{Request: req, ID: "task_next", Status: agenttask.StatusQueued}
	q.tasks = append(q.tasks, task)
	return task, nil
}

func TestAgentTaskHistoryContinue(t *testing.T) {
	plane := NewFilesystemMemoryPlane(t.TempDir(), DefaultMemoryExtractionConfig(), nil)
	rt := &Runtime{memoryPlane: plane, models: &testModelResolver{model: &scriptedModel{responses: []*llms.ContentResponse{toolCallResponse("lookup", "lookup", `{}`)}}}}
	var lookedUp, steered bool
	req := agenttask.Request{Kind: agenttask.KindBackground, Prompt: "Find my order", Tools: []agenttask.Tool{agenttask.Bind(workerTool{
		name: "lookup", description: "Read order", schema: objectArgsSchema(nil),
		call: func(context.Context, string) (string, error) {
			lookedUp = true
			return "order-456", nil
		},
	})}}
	const correction = "Only check the delivery date."
	if _, err := rt.RunWorker(t.Context(), "task_order", RunRequest{
		Worker: &req, Input: req.Prompt,
		SteerProvider: func(context.Context) (RunSteerMessage, bool) {
			if !lookedUp || steered {
				return RunSteerMessage{}, false
			}
			steered = true
			return RunSteerMessage{Content: correction}, true
		},
	}); err == nil || !steered {
		t.Fatal("expected model failure after accepting the steer")
	}
	server := &Server{runtime: rt, episodeStore: plane.episodes}
	queue := &historyQueue{}
	server.SetAgentTasks(queue)
	call := func(method, suffix string) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		server.handleTaskHistory(w, httptest.NewRequest(method, "/api/agent-tasks/history"+suffix, nil))
		return w
	}
	for _, suffix := range []string{"", "/task_order"} {
		if body := call("GET", suffix).Body.String(); !strings.Contains(body, `"can_resume":true`) {
			t.Fatal(body)
		}
	}
	if w := call("POST", "/task_order/resume"); w.Code != 200 {
		t.Fatal(w.Body)
	}
	if w := call("POST", "/task_order/resume"); w.Code != 409 || len(queue.tasks) != 1 {
		t.Fatal(w.Code)
	}
	if body := call("GET", "").Body.String(); strings.Contains(body, "task_order") {
		t.Fatal(body)
	}
	next := queue.tasks[0]
	if next.HistoryID != "task_order" || !strings.Contains(string(next.HistoryTranscript), "order-456") {
		t.Fatal("lost task context")
	}
	model := &workerReplayModel{scriptedModel: &scriptedModel{responses: []*llms.ContentResponse{contentResponse("Order shipped.")}}}
	rt.models = &testModelResolver{model: model}
	// A queued goal replacement changes the request before the runner starts.
	next.Prompt = "Check the tracking number instead."
	if _, err := rt.RunWorker(t.Context(), next.ID, RunRequest{Worker: &next.Request, Input: next.Prompt}); err != nil {
		t.Fatal(err)
	}
	if len(model.messages) != 1 || !runtimeModelCallToolResponseContains(model.messages[0], "order-456") {
		t.Fatal("model lost completed lookup")
	}
	if !runtimeModelCallContains(model.messages[0], correction) {
		t.Error("continuation lost the accepted steer")
	}
	turn := model.messages[0]
	last := turn[len(turn)-1:]
	if !runtimeModelCallContains(last, next.Prompt) || !runtimeModelCallContains(last, "no longer authoritative") || !runtimeModelCallContains(last, "Do not repeat") {
		t.Errorf("queued goal update missing from continuation: %v", last)
	}
	queue.tasks = nil
	var page taskHistoryPage
	if err := json.Unmarshal(call("GET", "").Body.Bytes(), &page); err != nil || len(page.Tasks) != 1 || page.Tasks[0].CanResume || page.Tasks[0].Status != "completed" || page.Tasks[0].ID != "task_order" {
		t.Fatalf("unexpected history: %+v, %v", page, err)
	}
	if w := call("POST", "/task_order/resume"); w.Code != 409 {
		t.Fatal(w.Code)
	}
}
