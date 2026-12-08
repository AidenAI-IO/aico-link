package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/tmc/langchaingo/llms"
	langtools "github.com/tmc/langchaingo/tools"
)

func TestHandleEpisodesTaskIDFilterReturnsChronologicalEntries(t *testing.T) {
	store := NewTaskEpisodeStore(filepath.Join(t.TempDir(), "episodes"))
	entries := []TaskEpisode{
		{
			ID:        "ep_task_a_2",
			TaskID:    "task-a",
			Status:    "completed",
			UserGoal:  "second run",
			StartedAt: "2026-12-08T01:02:00Z",
			EndedAt:   "2026-12-08T01:02:05Z",
		},
		{
			ID:        "ep_task_b_1",
			TaskID:    "task-b",
			Status:    "completed",
			UserGoal:  "other task",
			StartedAt: "2026-12-08T01:01:30Z",
			EndedAt:   "2026-12-08T01:01:35Z",
		},
		{
			ID:        "ep_task_a_1",
			TaskID:    "task-a",
			Status:    "completed",
			UserGoal:  "first run",
			StartedAt: "2026-12-08T01:01:00Z",
			EndedAt:   "2026-12-08T01:01:05Z",
		},
	}
	for _, ep := range entries {
		if _, err := store.AddEpisode(context.Background(), ep); err != nil {
			t.Fatalf("AddEpisode(%s): %v", ep.ID, err)
		}
	}
	server := &Server{episodeStore: store}

	req := httptest.NewRequest(http.MethodGet, "/api/episodes?task_id=task-a", nil)
	rec := httptest.NewRecorder()
	server.handleEpisodes(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	var resp EpisodeListResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if len(resp.Episodes) != 2 {
		t.Fatalf("got %d episodes, want 2: %+v", len(resp.Episodes), resp.Episodes)
	}
	if resp.Episodes[0].ID != "ep_task_a_1" || resp.Episodes[1].ID != "ep_task_a_2" {
		t.Fatalf("order=%v,%v want ep_task_a_1,ep_task_a_2", resp.Episodes[0].ID, resp.Episodes[1].ID)
	}
	if resp.Episodes[0].TaskID != "task-a" || resp.Episodes[1].TaskID != "task-a" {
		t.Fatalf("task_ids=%q,%q want task-a", resp.Episodes[0].TaskID, resp.Episodes[1].TaskID)
	}
}

func TestHandleBenchmarkWorkerChatRequiresAuthAndRunsWorkerTools(t *testing.T) {
	cfg := withTestConfigDir(t, Config{
		Model:     ModelConfig{Provider: "fake"},
		Benchmark: BenchmarkConfig{Token: "secret-bench-token"},
	})
	toolCallResp := &llms.ContentResponse{
		Choices: []*llms.ContentChoice{{
			ToolCalls: []llms.ToolCall{{
				ID:   "call-1",
				Type: "function",
				FunctionCall: &llms.FunctionCall{
					Name:      "recall_device_memory",
					Arguments: `{"terms":["QA Notes"]}`,
				},
			}},
		}},
	}
	resolver := &testModelResolver{
		model: &scriptedModel{responses: []*llms.ContentResponse{
			toolCallResp,
			contentResponse("<final_answer>(b)</final_answer>"),
		}},
	}
	tools := NewBuiltinToolSet(HIDConfig{}, AudioConfig{}, SearchConfig{}, ProxyConfig{})
	r := NewRuntimeWithDeps(cfg, resolver, NewMemoryManager(""), tools, NewSkillIndex())
	defer r.Close()
	if err := r.initializeUserAgent(); err != nil {
		t.Fatal(err)
	}
	// Foreground User Agent intentionally has no worker-only device memory tool.
	r.ConfigureUserAgent([]langtools.Tool{}, "Foreground prompt")

	server := NewServer(r, ":0")
	defer server.Close()

	seedBody := `{"store":"device","id":"devmem_123","type":"procedure","title":"QA Notes save","content":"Preview then Edit then Save","tags":["QA Notes"]}`
	seedReq := httptest.NewRequest(http.MethodPost, "/api/benchmark/seed_memory", strings.NewReader(seedBody))
	seedReq.Header.Set("Authorization", "Bearer secret-bench-token")
	seedRec := httptest.NewRecorder()
	server.handleBenchmarkSeedMemory(seedRec, seedReq)
	if seedRec.Code != http.StatusOK {
		t.Fatalf("seed_memory status=%d body=%s", seedRec.Code, seedRec.Body.String())
	}

	// Unauthorized request must be rejected.
	unauthReq := httptest.NewRequest(http.MethodPost, "/api/benchmark/worker_chat", strings.NewReader(`{"message":"quiz"}`))
	unauthRec := httptest.NewRecorder()
	server.handleBenchmarkWorkerChat(unauthRec, unauthReq)
	if unauthRec.Code != http.StatusUnauthorized {
		t.Fatalf("unauthorized status=%d want 401", unauthRec.Code)
	}

	body, _ := json.Marshal(ChatRequest{RequestID: "bench-worker-1", Message: "Choose the verified sequence."})
	req := httptest.NewRequest(http.MethodPost, "/api/benchmark/worker_chat", bytes.NewReader(body))
	req.Header.Set("Authorization", "Bearer secret-bench-token")
	rec := httptest.NewRecorder()
	server.handleBenchmarkWorkerChat(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("worker_chat status=%d body=%s", rec.Code, rec.Body.String())
	}
	var startResp map[string]string
	if err := json.Unmarshal(rec.Body.Bytes(), &startResp); err != nil {
		t.Fatalf("decode start response: %v", err)
	}
	if startResp["request_id"] != "bench-worker-1" {
		t.Fatalf("request_id=%q want bench-worker-1", startResp["request_id"])
	}

	// Poll /api/chat/result?wait=true for completion.
	resultReq := httptest.NewRequest(http.MethodGet, "/api/chat/result?request_id=bench-worker-1&wait=true", nil)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	resultReq = resultReq.WithContext(ctx)
	resultRec := httptest.NewRecorder()
	server.handleChatResult(resultRec, resultReq)
	if resultRec.Code != http.StatusOK {
		t.Fatalf("chat/result status=%d body=%s", resultRec.Code, resultRec.Body.String())
	}
	var resultResp ChatResultResponse
	if err := json.Unmarshal(resultRec.Body.Bytes(), &resultResp); err != nil {
		t.Fatalf("decode result: %v", err)
	}
	if resultResp.Status != "complete" {
		t.Fatalf("result status=%q error=%q", resultResp.Status, resultResp.Error)
	}
	if resultResp.Response != "<final_answer>(b)</final_answer>" {
		t.Fatalf("response=%q want <final_answer>(b)</final_answer>", resultResp.Response)
	}
	sawWorkerTool := false
	for _, msg := range resultResp.History {
		if msg.Type == "tool_result" && msg.ToolName == "recall_device_memory" && strings.Contains(msg.Content, "devmem_123") {
			sawWorkerTool = true
		}
	}
	if !sawWorkerTool {
		t.Fatalf("worker tool result missing from history: %+v", resultResp.History)
	}
	// Worker probe must not pollute the foreground user conversation.
	for _, msg := range r.UserContextDump().Messages {
		if strings.Contains(msg.Content, "Choose the verified sequence.") {
			t.Fatal("benchmark worker_chat leaked into user conversation")
		}
	}
}
