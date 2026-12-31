package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"aico-agent/internal/agent/agentpath"
	"aico-agent/internal/agent/messages"
	"aico-agent/internal/stream"

	"github.com/tmc/langchaingo/llms"
)

func newHistoryPageTestServer(t *testing.T, turns int) *Server {
	t.Helper()
	runtime := NewRuntimeWithDeps(
		withTestConfigDir(t, Config{Model: ModelConfig{Provider: "fake"}}),
		&testModelResolver{model: &scriptedModel{}},
		NewMemoryManager(""),
		NewBuiltinToolSet(HIDConfig{}, AudioConfig{}, SearchConfig{}, ProxyConfig{}),
		NewSkillIndex(),
	)
	manager, err := InitializeContextManager("system", agentpath.ContextManagerSessionFolder(runtime.config.ConfigDir), nil)
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < turns; i++ {
		for _, message := range []messages.Message{
			{Role: messages.MessageRoleUser, Content: fmt.Sprintf("question %d", i)},
			{Role: messages.MessageRoleToolCall, ToolCalls: []messages.ToolCall{{ID: fmt.Sprintf("call-%d", i), Name: "screenshot", Arguments: "{}"}}},
			{Role: messages.MessageRoleToolResult, ToolResults: []messages.ToolResult{{ToolCallID: fmt.Sprintf("call-%d", i), Name: "screenshot", Content: "{}"}}},
			{Role: messages.MessageRoleAssistant, Content: fmt.Sprintf("answer %d", i)},
		} {
			if err := manager.AppendMessage(message); err != nil {
				t.Fatal(err)
			}
		}
	}
	runtime.contextManager = manager
	server := &Server{logger: newTestLogger(), runtime: runtime}
	t.Cleanup(server.Close)
	return server
}

func getHistoryPage(t *testing.T, server *Server, query string) HistoryPage {
	t.Helper()
	rec := httptest.NewRecorder()
	server.handleHistory(rec, httptest.NewRequest(http.MethodGet, "/api/history?"+query, nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/history?%s status = %d body=%s", query, rec.Code, rec.Body.String())
	}
	var page HistoryPage
	if err := json.NewDecoder(rec.Body).Decode(&page); err != nil {
		t.Fatalf("decode page: %v", err)
	}
	return page
}

func TestServerHistoryPagesBackwardWithStableIDs(t *testing.T) {
	server := newHistoryPageTestServer(t, 5)

	newest := getHistoryPage(t, server, "limit=6")
	if newest.SessionID == "" || newest.End != newest.Total || newest.Start != newest.Total-6 || !newest.HasMore || newest.Reset {
		t.Fatalf("newest page = %+v", newest)
	}
	if len(newest.Messages) != 6 || newest.Messages[5].Content != "answer 4" {
		t.Fatalf("newest messages = %#v", newest.Messages)
	}
	if want := fmt.Sprintf("context-backend-%d", newest.Total-1); newest.Messages[5].RequestID != want {
		t.Fatalf("newest RequestID = %q, want absolute index %q", newest.Messages[5].RequestID, want)
	}

	older := getHistoryPage(t, server, fmt.Sprintf("limit=6&before=%d&session_id=%s", newest.Start, newest.SessionID))
	if older.End != newest.Start || older.Start != newest.Start-6 || older.Reset {
		t.Fatalf("older page = %+v, want the 6 messages before %d", older, newest.Start)
	}

	full := server.webHistorySnapshot()
	byID := map[string]string{}
	for _, message := range full {
		byID[message.RequestID] = message.Content
	}
	for _, message := range append(older.Messages, newest.Messages...) {
		if content, ok := byID[message.RequestID]; !ok || content != message.Content {
			t.Fatalf("paged message %q = %q, full snapshot has %q (present=%v)", message.RequestID, message.Content, content, ok)
		}
	}

	first := getHistoryPage(t, server, fmt.Sprintf("limit=200&before=%d&session_id=%s", older.Start, older.SessionID))
	if first.Start != 0 || first.HasMore {
		t.Fatalf("first page = %+v, want start 0 without more", first)
	}
	// The system prompt is hidden from the Web view.
	for _, message := range first.Messages {
		if message.Content == "system" {
			t.Fatalf("first page exposed the system prompt: %#v", first.Messages)
		}
	}
}

func TestServerHistoryIncrementalRefresh(t *testing.T) {
	server := newHistoryPageTestServer(t, 2)
	page := getHistoryPage(t, server, "limit=50")

	unchanged := getHistoryPage(t, server, fmt.Sprintf("after=%d&session_id=%s", page.End, page.SessionID))
	if len(unchanged.Messages) != 0 || unchanged.Start != page.End || unchanged.End != page.End || unchanged.Reset {
		t.Fatalf("unchanged refresh = %+v, want an empty page at %d", unchanged, page.End)
	}

	if err := server.runtime.contextManager.AppendMessage(messages.Message{Role: messages.MessageRoleUser, Content: "next"}); err != nil {
		t.Fatal(err)
	}
	appended := getHistoryPage(t, server, fmt.Sprintf("after=%d&session_id=%s", page.End, page.SessionID))
	if appended.Reset || appended.Start != page.End || appended.End != page.End+1 || len(appended.Messages) != 1 || appended.Messages[0].Content != "next" {
		t.Fatalf("appended refresh = %+v", appended)
	}

	behind := getHistoryPage(t, server, fmt.Sprintf("limit=2&after=1&session_id=%s", page.SessionID))
	if !behind.Reset || behind.End != behind.Total || behind.Start != behind.Total-2 {
		t.Fatalf("refresh more than a page behind = %+v, want reset to the newest page", behind)
	}
}

func TestServerHistoryResetsCursorFromAnotherSession(t *testing.T) {
	server := newHistoryPageTestServer(t, 3)
	for _, query := range []string{"after=2&session_id=stale", "before=4&session_id=stale", "after=9999"} {
		page := getHistoryPage(t, server, "limit=3&"+query)
		if !page.Reset || page.End != page.Total || page.Start != page.Total-3 {
			t.Fatalf("%s: page = %+v, want reset to the newest page", query, page)
		}
	}
}

func TestServerHistoryRejectsInvalidPageQuery(t *testing.T) {
	server := newHistoryPageTestServer(t, 1)
	for _, query := range []string{"limit=0", "limit=abc", "before=-1", "after=x", "before=1&after=1"} {
		rec := httptest.NewRecorder()
		server.handleHistory(rec, httptest.NewRequest(http.MethodGet, "/api/history?"+query, nil))
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("%s: status = %d, want 400", query, rec.Code)
		}
	}
}

func TestServerHistoryWithoutPageQueryKeepsFullArray(t *testing.T) {
	server := newHistoryPageTestServer(t, 60)
	rec := httptest.NewRecorder()
	server.handleHistory(rec, httptest.NewRequest(http.MethodGet, "/api/history", nil))
	var history []Message
	if err := json.NewDecoder(rec.Body).Decode(&history); err != nil {
		t.Fatalf("legacy response must stay an array: %v", err)
	}
	if len(history) != 240 {
		t.Fatalf("legacy history length = %d, want 240", len(history))
	}
}

func TestWebHistoryTurnSnapshotStartsAtLatestUserMessage(t *testing.T) {
	server := newHistoryPageTestServer(t, 3)
	turn := server.webHistoryTurnSnapshot()
	if len(turn) != 4 || turn[0].Type != "user" || turn[0].Content != "question 2" || turn[3].Content != "answer 2" {
		t.Fatalf("turn snapshot = %#v, want only the last turn", turn)
	}
}

func TestServerHistoryResetsCursorWithoutReadableSession(t *testing.T) {
	runtime := NewRuntimeWithDeps(
		withTestConfigDir(t, Config{Model: ModelConfig{Provider: "fake"}}),
		&testModelResolver{model: &scriptedModel{}},
		NewMemoryManager(""),
		NewBuiltinToolSet(HIDConfig{}, AudioConfig{}, SearchConfig{}, ProxyConfig{}),
		NewSkillIndex(),
	)
	server := &Server{logger: newTestLogger(), runtime: runtime}

	held := getHistoryPage(t, server, "after=12&session_id=s1")
	if !held.Reset || held.SessionID != "" || len(held.Messages) != 0 {
		t.Fatalf("cursor without a readable session = %+v, want an empty reset page", held)
	}
	fresh := getHistoryPage(t, server, "limit=50")
	if fresh.Reset {
		t.Fatalf("first page without a session = %+v, want no reset", fresh)
	}
}

func TestChatResultServesTheTurnCapturedAtCompletion(t *testing.T) {
	server := newHistoryPageTestServer(t, 2)
	const requestID = "done-before-next"
	server.pendingResults = map[string]*chatPendingResult{
		requestID: {done: true, turn: server.webHistoryTurnSnapshot()},
	}
	// The next request has started its turn by the time this one is polled.
	if err := server.runtime.contextManager.AppendMessage(messages.Message{Role: messages.MessageRoleUser, Content: "next question"}); err != nil {
		t.Fatal(err)
	}

	rec := httptest.NewRecorder()
	server.handleChatResult(rec, httptest.NewRequest(http.MethodGet, "/api/chat/result?request_id="+requestID, nil))
	var resp ChatResultResponse
	if err := json.NewDecoder(rec.Body).Decode(&resp); err != nil {
		t.Fatalf("decode chat result: %v", err)
	}
	if resp.Status != "complete" || resp.Response != "answer 1" || len(resp.History) != 4 || resp.History[0].Content != "question 1" {
		t.Fatalf("chat result = %+v, want the completed turn", resp)
	}
}

func TestRuntimeOnRunCompleteRunsWhileTheRunOwnsTheGate(t *testing.T) {
	model := &scriptedModel{responses: []*llms.ContentResponse{contentResponse("done")}}
	runtime := NewRuntimeWithDeps(
		withTestConfigDir(t, Config{Model: ModelConfig{Provider: "fake"}, Instruction: "test"}),
		&testModelResolver{model: model},
		NewMemoryManager(""),
		NewBuiltinToolSet(HIDConfig{}, AudioConfig{}, SearchConfig{}, ProxyConfig{}),
		NewSkillIndex(),
	)
	server := &Server{logger: newTestLogger(), runtime: runtime}

	var gateHeld bool
	var turn []Message
	_, err := runtime.Run(context.Background(), RunRequest{
		Input: "which turn is this",
		OnRunComplete: func() {
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
			defer cancel()
			unlock, err := runtime.lockRun(ctx)
			if err == nil {
				unlock()
			}
			gateHeld = err != nil
			turn = server.webHistoryTurnSnapshot()
		},
	})
	if err != nil {
		t.Fatalf("Run() error = %v", err)
	}
	if !gateHeld {
		t.Fatal("OnRunComplete ran after the run released the gate")
	}
	if len(turn) == 0 || turn[0].Type != "user" || !strings.Contains(turn[0].Content, "which turn is this") {
		t.Fatalf("turn captured in OnRunComplete = %#v, want this run's turn", turn)
	}
}

func TestLiveActivityManagerFailTaskUnlessSettledKeepsCanceledState(t *testing.T) {
	manager := NewLiveActivityManager(LiveActivityConfig{}, "en-US", newTestLogger())
	manager.StartTask("req-cancel", "Do a task")

	manager.CancelTask("req-cancel")
	state := manager.FailTaskUnlessSettled("req-cancel")

	if state == nil || state.Status != LiveActivityStatusCanceled {
		t.Fatalf("status = %#v, want the task to stay canceled", state)
	}
	if state.Display.Stage != LiveActivityStageCanceled || state.Display.Detail != "Canceled" {
		t.Fatalf("display = %#v, want the cancellation kept", state.Display)
	}
}

func TestLiveActivityManagerFailTaskUnlessSettledStillFailsRunningTask(t *testing.T) {
	manager := NewLiveActivityManager(LiveActivityConfig{}, "en-US", newTestLogger())
	manager.StartTask("req-run", "Do a task")

	state := manager.FailTaskUnlessSettled("req-run")

	if state == nil || state.Status != LiveActivityStatusFailed {
		t.Fatalf("status = %#v, want failed", state)
	}
	if state.Display.Stage != LiveActivityStageFailed {
		t.Fatalf("display = %#v, want failed", state.Display)
	}
}

func TestRealtimeChatStreamMarksLiveActivityFailedOnError(t *testing.T) {
	server := newHistoryPageTestServer(t, 0)
	server.liveActivity = NewLiveActivityManager(LiveActivityConfig{}, "en-US", newTestLogger())
	server.SetRealtimeChatHandler(func(context.Context, RealtimeChatRequest) (<-chan RealtimeChatEvent, error) {
		return nil, errors.New("connect realtime voice model: context deadline exceeded")
	})

	const requestID = "realtime-stream-failure"
	rec := httptest.NewRecorder()
	server.handleRealtimeChatStream(rec, httptest.NewRequest(http.MethodPost, "/api/chat", nil), ChatRequest{RequestID: requestID}, TurnInput{InputText: "我叫啥"}, nil)

	state := server.liveActivity.Snapshot(requestID)
	if state == nil {
		t.Fatalf("live activity state = nil, want a failed task")
	}
	if state.Status != LiveActivityStatusFailed {
		t.Fatalf("live activity status = %q, want %q", state.Status, LiveActivityStatusFailed)
	}
	if state.EndedAt == nil || state.ShowsProgress {
		t.Fatalf("live activity = %#v, want a finished task without progress", state)
	}
}

// TestRealtimeChatStreamCancelKeepsCanceledState covers the race between
// /api/chat/cancel and the stream handler: cancellation settles the task, then
// the handler observes runCtx.Done() for the same request. The handler must not
// overwrite canceled with failed.
func TestRealtimeChatStreamCancelKeepsCanceledState(t *testing.T) {
	server := newHistoryPageTestServer(t, 0)
	server.liveActivity = NewLiveActivityManager(LiveActivityConfig{}, "en-US", newTestLogger())

	const requestID = "realtime-stream-cancel"
	server.SetRealtimeChatHandler(func(context.Context, RealtimeChatRequest) (<-chan RealtimeChatEvent, error) {
		// Reproduce the endpoint winning the race: the task is already canceled
		// by the time the handler observes the run shutting down.
		server.liveActivity.CancelTask(requestID)
		events := make(chan RealtimeChatEvent)
		close(events)
		return events, nil
	})

	server.handleRealtimeChatStream(httptest.NewRecorder(), httptest.NewRequest(http.MethodPost, "/api/chat", nil), ChatRequest{RequestID: requestID}, TurnInput{InputText: "我叫啥"}, nil)

	state := server.liveActivity.Snapshot(requestID)
	if state == nil {
		t.Fatalf("live activity state = nil, want a settled task")
	}
	if state.Status != LiveActivityStatusCanceled {
		t.Fatalf("live activity status = %q, want %q; the stream handler overwrote cancellation", state.Status, LiveActivityStatusCanceled)
	}
}

func TestRealtimeChatResultServesTheRequestTurn(t *testing.T) {
	for _, tc := range []struct {
		path      string
		segmented bool
	}{{"async", false}, {"async", true}, {"stream", false}, {"stream", true}} {
		path, segmented := tc.path, tc.segmented
		t.Run(fmt.Sprintf("%s/segmented=%t", path, segmented), func(t *testing.T) {
			server := newHistoryPageTestServer(t, 1)
			server.pendingResults = map[string]*chatPendingResult{}
			requestID := "realtime-" + path
			server.SetRealtimeChatHandler(func(context.Context, RealtimeChatRequest) (<-chan RealtimeChatEvent, error) {
				if segmented {
					// The semantic stream presents the reply in two segments around a
					// tool call before the turn completes with the whole text.
					for _, item := range []struct {
						kind stream.EventKind
						text string
					}{{stream.EventTextFinal, "realtime "}, {stream.EventToolCallReady, ""}, {stream.EventTextFinal, "answer"}} {
						event := conversationEvent(item.kind, item.text)
						event.TurnID, event.Origin, event.CallID = requestID, "realtimevoice", "call"
						server.rawConversation().observe(event)
					}
				}
				events := make(chan RealtimeChatEvent, 1)
				events <- RealtimeChatEvent{Type: RealtimeChatEventDone, Response: "realtime answer"}
				close(events)
				return events, nil
			})

			request := ChatRequest{RequestID: requestID}
			input := TurnInput{InputText: "realtime question"}
			if path == "stream" {
				recorder := httptest.NewRecorder()
				server.handleRealtimeChatStream(recorder, httptest.NewRequest(http.MethodPost, "/api/chat", nil), request, input, nil)
				var done ChatStreamEvent
				for _, line := range strings.Split(recorder.Body.String(), "\n") {
					var event ChatStreamEvent
					if json.Unmarshal([]byte(line), &event) == nil && event.Type == "done" {
						done = event
					}
				}
				if done.Response != "realtime answer" {
					t.Fatalf("stream done = %+v, want the whole reply", done)
				}
			} else {
				server.handleRealtimeChatAsync(httptest.NewRecorder(), request, input, nil)
				var resp ChatResultResponse
				deadline := time.Now().Add(2 * time.Second)
				for time.Now().Before(deadline) {
					rec := httptest.NewRecorder()
					server.handleChatResult(rec, httptest.NewRequest(http.MethodGet, "/api/chat/result?request_id="+requestID, nil))
					if err := json.NewDecoder(rec.Body).Decode(&resp); err != nil {
						t.Fatalf("decode chat result: %v", err)
					}
					if resp.Status == "complete" {
						break
					}
					time.Sleep(10 * time.Millisecond)
				}
				if resp.Status != "complete" || resp.Response != "realtime answer" || len(resp.History) != 2 || resp.History[0].Content != "realtime question" {
					t.Fatalf("realtime chat result = %+v, want the request's own turn", resp)
				}
			}

			var replies []string
			for _, message := range rawPage(t, server, "").Messages {
				if message.Type == "assistant" {
					replies = append(replies, message.Content)
				}
			}
			want := []string{"realtime answer"}
			if segmented {
				want = []string{"realtime ", "answer"}
			}
			if !reflect.DeepEqual(replies, want) {
				t.Fatalf("conversation replies = %q, want %q", replies, want)
			}
			store := server.rawConversation()
			flushConversation(t, store)
			reloaded := newTestConversationStore(t, store.path, func(err error) { t.Error(err) })
			var saved []string
			for _, message := range reloaded.messages {
				if message.Type == "assistant" {
					saved = append(saved, message.Content)
				}
			}
			if !reflect.DeepEqual(saved, want) {
				t.Fatalf("reloaded replies = %q, want %q", saved, want)
			}
		})
	}
}
