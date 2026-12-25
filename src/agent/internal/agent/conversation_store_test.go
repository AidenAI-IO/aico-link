package agent

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"aico-agent/internal/agent/messages"
	"aico-agent/internal/stream"
)

func newTestConversationStore(t *testing.T, path string, onError func(error)) *conversationStore {
	t.Helper()
	store := newConversationStore(path, onError)
	if store.persistence != nil {
		t.Cleanup(func() {
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			if err := store.persistence.close(ctx); err != nil {
				t.Error(err)
			}
		})
	}
	return store
}

func flushConversation(t *testing.T, store *conversationStore) {
	t.Helper()
	if store.persistence == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := store.persistence.flush(ctx); err != nil {
		t.Fatal(err)
	}
}

func conversationEvent(kind stream.EventKind, text string) stream.Event {
	event := stream.NewEvent(stream.EventIdentity{EventID: "event", Sequence: 1, ConversationID: "test", SessionEpoch: 1, TurnID: "run"}, kind, map[string]string{"text": text})
	event.Origin = "agent.runtime"
	return event
}

func rawPage(t *testing.T, server *Server, query string) conversationPage {
	t.Helper()
	page, err := requestRawPage(server, query)
	if err != nil {
		t.Fatal(err)
	}
	return page
}

func requestRawPage(server *Server, query string) (conversationPage, error) {
	recorder := httptest.NewRecorder()
	server.handleConversation(recorder, httptest.NewRequest(http.MethodGet, "/api/conversation?"+query, nil))
	if recorder.Code != http.StatusOK {
		return conversationPage{}, fmt.Errorf("conversation: %d %s", recorder.Code, recorder.Body.String())
	}
	var page conversationPage
	if err := json.Unmarshal(recorder.Body.Bytes(), &page); err != nil {
		return page, err
	}
	return page, nil
}

func TestRawConversationKeepsStreamIdentityThroughToolBoundaryAndReload(t *testing.T) {
	path := filepath.Join(t.TempDir(), "conversation", "messages.jsonl")
	store := newTestConversationStore(t, path, func(err error) { t.Errorf("journal: %v", err) })
	store.appendMessage(Message{Type: "user", RequestID: "run", Content: "Find the weather"})
	store.observe(conversationEvent(stream.EventReasoningDelta, "I should check"))
	store.observe(conversationEvent(stream.EventTextDelta, "Checking "))
	draft := store.messages[1]
	store.observe(conversationEvent(stream.EventTextDelta, "the weather"))
	store.appendMessage(Message{Type: "tool_call", RequestID: "run", ToolName: "weather", ToolInput: "{}", Content: "Checking the weather", Usage: &messages.Usage{TotalTokens: 9}})
	store.appendMessage(Message{Type: "tool_result", RequestID: "run", ToolName: "weather", Content: "Sunny"})
	store.observe(conversationEvent(stream.EventTextDelta, "It is sunny"))
	answerID := store.messages[4].ID
	store.appendMessage(Message{Type: "assistant", RequestID: "run", Content: "It is sunny", Usage: &messages.Usage{TotalTokens: 12}})
	// Semantic and request-owned transports can report the same final reply.
	store.appendMessage(Message{Type: "assistant", RequestID: "run", Content: "It is sunny", Usage: &messages.Usage{TotalTokens: 12}})
	if len(store.messages) != 5 {
		t.Fatalf("rows=%d, want user, prose, call, result, answer", len(store.messages))
	}
	if store.messages[1].ID != draft.ID || store.messages[4].ID != answerID {
		t.Fatal("stream finalization changed message identity")
	}
	if store.messages[1].ReasoningContent != "I should check" || store.messages[1].Usage.TotalTokens != 9 {
		t.Fatal("tool boundary lost reasoning or usage")
	}
	if !store.messages[1].Timestamp.Equal(draft.Timestamp) {
		t.Fatal("stream finalization changed timestamp")
	}
	flushConversation(t, store)
	reloaded := newTestConversationStore(t, path, func(err error) { t.Fatal(err) })
	if !reflect.DeepEqual(reloaded.messages, store.messages) {
		t.Fatalf("reload changed raw messages\n got %#v\nwant %#v", reloaded.messages, store.messages)
	}
	server := &Server{conversation: reloaded}
	server.conversationOnce.Do(func() {})
	page := rawPage(t, server, "limit=50")
	if len(page.Messages) != 5 || page.Messages[4].ID != answerID {
		t.Fatal("HTTP snapshot changed raw message identities")
	}
	store.observe(conversationEvent(stream.EventTextDelta, " another response"))
	if store.messages[len(store.messages)-1].ID == answerID {
		t.Fatal("a later response reused a finalized segment")
	}
}

func TestRawConversationChangesAndClearAreIndependentOfContext(t *testing.T) {
	server := &Server{}
	store := server.rawConversation()
	store.appendMessage(Message{Type: "user", RequestID: "run", Content: "question"})
	store.observe(conversationEvent(stream.EventTextDelta, "partial"))
	page := rawPage(t, server, "limit=1")
	if page.Start != 1 || !page.HasMore {
		t.Fatalf("bad newest page: %+v", page)
	}
	store.observe(conversationEvent(stream.EventTextDelta, " reply"))
	changes := rawPage(t, server, "since="+strconv.FormatUint(page.Revision, 10)+"&session_id="+page.SessionID)
	if !changes.Changes || len(changes.Messages) != 1 || changes.Messages[0].ID != page.Messages[0].ID || changes.Messages[0].Content != "partial reply" {
		t.Fatalf("changes=%+v", changes)
	}
	before := rawPage(t, server, "before=1&limit=1&session_id="+page.SessionID)
	if len(before.Messages) != 1 || before.Messages[0].Type != "user" {
		t.Fatalf("older page=%+v", before)
	}
	if err := store.reset(); err != nil {
		t.Fatal(err)
	}
	// A canceled run's late callback must not repopulate a cleared conversation.
	store.observe(conversationEvent(stream.EventTextDelta, "late"))
	store.appendMessage(Message{Type: "assistant", RequestID: "run", Content: "late final"})
	reset := rawPage(t, server, "since="+strconv.FormatUint(page.Revision, 10)+"&session_id="+page.SessionID)
	if !reset.Reset || len(reset.Messages) != 0 || reset.SessionID == page.SessionID {
		t.Fatalf("reset=%+v", reset)
	}
	// The endpoint works without any Runtime or ContextManager at all.
	store.appendMessage(Message{Type: "user", RequestID: "new", Content: "new question"})
	if got := rawPage(t, server, "limit=50"); len(got.Messages) != 1 {
		t.Fatalf("new conversation=%+v", got)
	}
}

func TestRawConversationRecoversPartialJournalAndClearRemovesOldData(t *testing.T) {
	path := filepath.Join(t.TempDir(), "messages.jsonl")
	store := newTestConversationStore(t, path, nil)
	store.appendMessage(Message{Type: "user", RequestID: "first", Content: "original"})
	flushConversation(t, store)
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := file.WriteString(`{"unfinished":`); err != nil {
		t.Fatal(err)
	}
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}
	flushConversation(t, store)
	store = newTestConversationStore(t, path, func(err error) { t.Fatal(err) })
	store.appendMessage(Message{Type: "user", RequestID: "second", Content: "after restart"})
	flushConversation(t, store)
	if got := newTestConversationStore(t, path, func(err error) { t.Fatal(err) }); len(got.messages) != 2 {
		t.Fatal("valid records were lost after truncated suffix")
	}
	if err := store.reset(); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(data), "original") || len(newTestConversationStore(t, path, nil).messages) != 0 {
		t.Fatal("clear retained old raw conversation")
	}
	info, _ := os.Stat(path)
	if info.Mode().Perm() != 0600 {
		t.Fatalf("journal permissions=%o", info.Mode().Perm())
	}
}

func TestRawConversationConcurrentSnapshotsAndSlowSubscribers(t *testing.T) {
	server := &Server{}
	store := server.rawConversation()
	channel := make(chan conversationUpdate, 1)
	store.subscribers[channel] = struct{}{}
	var group sync.WaitGroup
	failures := make(chan error, 1)
	group.Add(2)
	go func() {
		defer group.Done()
		for range 20 {
			store.observe(conversationEvent(stream.EventTextDelta, "x"))
		}
	}()
	go func() {
		defer group.Done()
		for range 20 {
			if _, err := requestRawPage(server, "limit=50"); err != nil {
				failures <- err
				return
			}
		}
	}()
	group.Wait()
	select {
	case err := <-failures:
		t.Fatal(err)
	default:
	}
	if len(store.subscribers) != 0 {
		t.Fatal("slow subscriber was not disconnected for resync")
	}
	<-channel
	if _, open := <-channel; open {
		t.Fatal("slow channel is not closed")
	}
	if len(store.messages) != 1 || len(store.messages[0].Content) != 20 {
		t.Fatal("slow observer lost producer text")
	}
}

func TestRawConversationReasoningResetAndLateTranscript(t *testing.T) {
	store := newTestConversationStore(t, "", nil)
	store.observe(conversationEvent(stream.EventReasoningReset, ""))
	if len(store.messages) != 0 {
		t.Fatal("a reasoning reset created an empty reply")
	}
	store.observe(conversationEvent(stream.EventReasoningDelta, "discarded reasoning"))
	store.observe(conversationEvent(stream.EventReasoningReset, ""))
	store.observe(conversationEvent(stream.EventTextDelta, "Hello"))
	store.appendMessage(Message{Type: "tool_call", RequestID: "run", ToolName: "weather"})
	store.appendMessage(Message{Type: "tool_result", RequestID: "run", ToolName: "weather", Content: "Sunny"})
	store.observe(conversationEvent(stream.EventTextDelta, "Follow-up"))
	transcript := conversationEvent(stream.EventTranscriptFinal, "Hi")
	transcript.ItemID, transcript.Origin = "input-1", "realtimevoice"
	store.observe(transcript)
	store.appendMessage(Message{Type: "assistant", RequestID: "run", Content: "Follow-up", Timestamp: time.Now()})
	if len(store.messages) != 5 || store.messages[0].Type != "user" || store.messages[1].Content != "Hello" || store.messages[1].ReasoningContent != "" || store.messages[4].Content != "Follow-up" {
		t.Fatalf("transcript order/reset=%+v", store.messages)
	}
}

func TestRawConversationUncorrelatedFinalsRemainSeparate(t *testing.T) {
	store := newTestConversationStore(t, "", nil)
	for range 2 {
		store.appendMessage(Message{Type: "assistant", Content: "Done"})
	}
	if len(store.messages) != 2 || store.messages[0].ID == store.messages[1].ID {
		t.Fatal("identical replies without request correlation were merged")
	}
}

func TestRawConversationRealtimeToolsCloseThePrecedingSegment(t *testing.T) {
	store := newTestConversationStore(t, "", nil)
	emit := func(kind stream.EventKind, text string) {
		event := conversationEvent(kind, text)
		event.Origin, event.ResponseID, event.CallID = "realtimevoice", "response", "call"
		event.Payload = map[string]string{"Text": text, "Name": "weather", "Arguments": "{}"}
		store.observe(event)
	}
	emit(stream.EventTextDelta, "Checking")
	prose := store.messages[0]
	emit(stream.EventToolCallReady, "")
	emit(stream.EventToolCompleted, "Sunny")
	// The segment's final can arrive after the call that closed it.
	emit(stream.EventTextFinal, "Checking")
	emit(stream.EventTextDelta, "It is sunny")
	emit(stream.EventTextFinal, "It is sunny")
	store.appendMessage(Message{Type: "assistant", RequestID: "run", Content: "It is sunny", AudioFile: "answer.wav", Usage: &messages.Usage{TotalTokens: 7}})
	emit(stream.EventTextFinal, "It is sunny")
	if len(store.messages) != 4 || store.messages[0].ID != prose.ID || store.messages[0].Content != "Checking" || store.messages[0].Status != "" || store.messages[3].ID == prose.ID {
		t.Fatalf("realtime tool boundary=%+v", store.messages)
	}
	if store.messages[3].AudioFile != "answer.wav" || store.messages[3].Usage == nil || store.messages[3].Usage.TotalTokens != 7 {
		t.Fatal("duplicate final lost completed metadata")
	}
	if store.messages[1].ToolCallID != "call" || store.messages[2].ToolCallID != "call" {
		t.Fatal("tool invocation lost its call ID")
	}
}

func TestRawConversationCheckpointsSurviveRestartWithoutReorderingConcurrentReplies(t *testing.T) {
	path := filepath.Join(t.TempDir(), "messages.jsonl")
	store := newTestConversationStore(t, path, func(err error) { t.Fatal(err) })
	store.observe(conversationEvent(stream.EventTextDelta, "first"))
	first := store.messages[0]
	second := conversationEvent(stream.EventTextDelta, "second")
	second.TurnID = "another-run"
	store.observe(second)
	store.appendMessage(Message{Type: "assistant", RequestID: "another-run", Content: "second"})
	store.checkpoints[first.ID] = time.Now().Add(-2 * time.Second)
	store.observe(conversationEvent(stream.EventTextDelta, " checkpoint"))
	flushConversation(t, store)
	if err := os.WriteFile(filepath.Join(path+".pending", "000-bad.json"), []byte("invalid checkpoint"), 0600); err != nil {
		t.Fatal(err)
	}
	var recoveryErrors []error
	flushConversation(t, store)
	reloaded := newTestConversationStore(t, path, func(err error) { recoveryErrors = append(recoveryErrors, err) })
	if len(recoveryErrors) != 1 {
		t.Fatalf("checkpoint error was not reported: %v", recoveryErrors)
	}
	if len(reloaded.messages) != 2 || reloaded.messages[0].ID != first.ID || reloaded.messages[0].Content != "first checkpoint" || reloaded.messages[0].Status != "interrupted" || reloaded.messages[1].Content != "second" {
		t.Fatalf("recovered messages=%+v", reloaded.messages)
	}
}

func TestRawConversationSteerDoesNotReplaceTheOriginalInput(t *testing.T) {
	store := newTestConversationStore(t, "", nil)
	store.appendMessage(Message{Type: "user", RequestID: "run", Content: "original task"})
	store.observe(conversationEvent(stream.EventTextDelta, "before steer"))
	firstID := store.messages[1].ID
	store.appendMessage(Message{Type: "user", RequestID: "run", Content: "correction"})
	store.observe(conversationEvent(stream.EventTextDelta, "after steer"))
	store.appendMessage(Message{Type: "assistant", RequestID: "run", Content: "after steer"})
	if len(store.messages) != 4 || store.messages[0].Content != "original task" || store.messages[2].Content != "correction" || store.messages[2].ID == store.messages[0].ID || store.messages[1].ID != firstID || store.messages[3].ID == firstID {
		t.Fatalf("steer changed earlier messages: %+v", store.messages)
	}
}

func TestRawConversationRuntimeRetryPreservesInterruptedText(t *testing.T) {
	store := newTestConversationStore(t, "", nil)
	sink := newSemanticEventBroadcaster(16)
	sink.observe = store.observe
	handler := &runtimeCallbackHandler{
		streamEmitter: newStreamEventEmitter(sink, stream.EventScope{}, "run", "run", "episode"),
		eventHandler: func(event RunEvent) {
			if message := messageFromRunEvent(event, "episode", "run"); message.Type != "" {
				store.appendMessage(message)
			}
		},
	}
	handler.HandleStreamingFunc(context.Background(), []byte("interrupted partial"))
	firstID := store.messages[0].ID
	handler.AbortStreamingResponse(context.Background())
	handler.HandleStreamingFunc(context.Background(), []byte("retried answer"))
	handler.HandleAssistantOutput(context.Background(), "retried answer")
	if len(store.messages) != 2 || store.messages[0].ID != firstID || store.messages[0].Content != "interrupted partial" || store.messages[0].Status != "interrupted" || store.messages[1].Content != "retried answer" || store.messages[1].Status != "" {
		t.Fatalf("retry rewrote previously received text: %+v", store.messages)
	}
}

func TestRawConversationRestartInvalidatesUncheckpointedRevision(t *testing.T) {
	path := filepath.Join(t.TempDir(), "messages.jsonl")
	store := newTestConversationStore(t, path, func(err error) { t.Fatal(err) })
	store.observe(conversationEvent(stream.EventTextDelta, "checkpointed"))
	store.observe(conversationEvent(stream.EventTextDelta, " uncheckpointed"))
	oldSession, oldRevision := store.sessionID, store.revision
	flushConversation(t, store)
	recovered := newTestConversationStore(t, path, func(err error) { t.Fatal(err) })
	server := &Server{conversation: recovered}
	server.conversationOnce.Do(func() {})
	page := rawPage(t, server, "since="+strconv.FormatUint(oldRevision, 10)+"&session_id="+oldSession)
	if !page.Reset || page.SessionID == oldSession || len(page.Messages) != 1 || page.Messages[0].Status != "interrupted" || page.Messages[0].Content != "checkpointed" {
		t.Fatalf("reconnect retained stale revision: %+v", page)
	}
}

func TestRawConversationClearRepairsAnUnreadableJournal(t *testing.T) {
	path := filepath.Join(t.TempDir(), "messages.jsonl")
	if err := os.WriteFile(path, []byte("broken record\n"), 0600); err != nil {
		t.Fatal(err)
	}
	store := newTestConversationStore(t, path, nil)
	if !store.appendDisabled {
		t.Fatal("unreadable journal still accepts appends")
	}
	if err := store.reset(); err != nil {
		t.Fatal(err)
	}
	store.appendMessage(Message{Type: "user", RequestID: "new", Content: "after clear"})
	flushConversation(t, store)
	reloaded := newTestConversationStore(t, path, func(err error) { t.Fatal(err) })
	if len(reloaded.messages) != 1 || reloaded.messages[0].Content != "after clear" {
		t.Fatalf("clear failed to repair disk journal: %+v", reloaded.messages)
	}
}

type shortConversationWrite struct{ *os.File }

func (file shortConversationWrite) Write(data []byte) (int, error) {
	n, err := file.File.Write(data[:5])
	if err != nil {
		return n, err
	}
	return n, io.ErrShortWrite
}

func TestRawConversationFailedAppendDoesNotCorruptFollowingRecords(t *testing.T) {
	path := filepath.Join(t.TempDir(), "messages.jsonl")
	store := newTestConversationStore(t, path, func(err error) { t.Fatal(err) })
	store.appendMessage(Message{Type: "user", Content: "first"})
	flushConversation(t, store)
	file, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		t.Fatal(err)
	}
	writeErr, healthy := appendConversationRecord(shortConversationWrite{file}, []byte("partial failed JSON\n"))
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}
	if writeErr == nil || !healthy {
		t.Fatalf("partial append was not repaired: %v, healthy=%v", writeErr, healthy)
	}
	store.appendMessage(Message{Type: "user", Content: "second"})
	flushConversation(t, store)
	if restored := newTestConversationStore(t, path, func(err error) { t.Fatal(err) }); len(restored.messages) != 2 || restored.messages[1].Content != "second" {
		t.Fatal("failed append corrupted a later record")
	}
}

func TestRawConversationStablePagingIncludesLateTranscript(t *testing.T) {
	server := &Server{}
	store := server.rawConversation()
	store.appendMessage(Message{Type: "user", Content: "A"})
	store.observe(conversationEvent(stream.EventTextDelta, "B"))
	page := rawPage(t, server, "limit=1")
	store.observe(conversationEvent(stream.EventTranscriptFinal, "late input"))
	older := rawPage(t, server, "limit=1&before_id="+url.QueryEscape(page.Messages[0].ID)+"&session_id="+page.SessionID)
	if len(older.Messages) != 1 || older.Messages[0].Content != "late input" || !older.HasMore {
		t.Fatalf("late insertion skipped by cursor: %+v", older)
	}
	oldest := rawPage(t, server, "limit=1&before_id="+url.QueryEscape(older.Messages[0].ID)+"&session_id="+page.SessionID)
	if len(oldest.Messages) != 1 || oldest.Messages[0].Content != "A" || oldest.HasMore {
		t.Fatalf("oldest page=%+v", oldest)
	}
}

func TestRawConversationSSEAndHistoryUseTheSameRecord(t *testing.T) {
	server := &Server{}
	endpoint := httptest.NewServer(http.HandlerFunc(server.handleConversationEvents))
	defer endpoint.Close()
	client := &http.Client{Timeout: 3 * time.Second}
	response, err := client.Get(endpoint.URL)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	reader := bufio.NewReader(response.Body)
	read := func() conversationUpdate {
		t.Helper()
		for {
			line, err := reader.ReadString('\n')
			if err != nil {
				t.Fatal(err)
			}
			if !strings.HasPrefix(line, "data: ") {
				continue
			}
			var update conversationUpdate
			if err := json.Unmarshal([]byte(strings.TrimPrefix(line, "data: ")), &update); err != nil {
				t.Fatal(err)
			}
			return update
		}
	}
	connected := read()
	server.rawConversation().observe(conversationEvent(stream.EventTextDelta, "streamed"))
	live := read()
	server.rawConversation().appendMessage(Message{Type: "assistant", RequestID: "run", Content: "streamed"})
	final := read()
	page := rawPage(t, server, "limit=50")
	if live.Message.ID != final.Message.ID || final.Message.ID != page.Messages[0].ID || connected.SessionID != page.SessionID || !reflect.DeepEqual(*final.Message, page.Messages[0]) {
		t.Fatal("SSE final and history are different projections")
	}
	for _, kind := range []string{"tool_call", "tool_result"} {
		server.rawConversation().appendMessage(Message{Type: kind, RequestID: "run", ToolCallID: "call-1", ToolName: "search"})
		if update := read(); update.Message.ToolCallID != "call-1" || update.Message.Type != kind {
			t.Fatalf("SSE lost invocation identity: %+v", update.Message)
		}
	}
}

func TestRawConversationToolCallIDsSurvivePagingAndRestart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "messages.jsonl")
	store := newTestConversationStore(t, path, nil)
	for _, item := range []struct {
		kind stream.EventKind
		call string
	}{
		{stream.EventToolCallReady, "a"}, {stream.EventToolCallReady, "b"},
		{stream.EventToolCompleted, "b"}, {stream.EventToolCompleted, "a"},
	} {
		event := conversationEvent(item.kind, "result for "+item.call)
		event.Origin, event.CallID = "realtimevoice", item.call
		event.Payload = map[string]string{"tool": "search"}
		if item.kind == stream.EventToolCompleted {
			event.Payload = map[string]string{"tool": "search", "output": "result for " + item.call}
		}
		store.observe(event)
	}
	flushConversation(t, store)
	restored := newTestConversationStore(t, path, nil)
	server := &Server{conversation: restored}
	server.conversationOnce.Do(func() {})
	for _, query := range []string{"limit=2", "limit=2&before=2"} {
		page := rawPage(t, server, query)
		if len(page.Messages) != 2 {
			t.Fatalf("page=%+v", page)
		}
		for _, message := range page.Messages {
			if message.ToolCallID != "a" && message.ToolCallID != "b" {
				t.Fatalf("paged invocation=%+v", message)
			}
		}
	}
	if restored.messages[0].ToolCallID != "a" || restored.messages[2].ToolCallID != "b" || restored.messages[3].ToolCallID != "a" {
		t.Fatal("restart changed invocation identity")
	}
	message := messageFromRunEvent(RunEvent{Type: "tool_call", ToolCallID: "runtime-call", ToolName: "search"}, "episode", "run")
	if message.ToolCallID != "runtime-call" {
		t.Fatal("runtime projection dropped call ID")
	}
}

func TestRawConversationResetClearsJournalBeforeInputsResume(t *testing.T) {
	for _, path := range []string{"/api/clear", "/api/clear-all", "/api/handoff-reset"} {
		t.Run(path, func(t *testing.T) {
			configDir := t.TempDir()
			runtime := NewRuntimeWithDeps(
				withTestConfigDir(t, Config{ConfigDir: configDir, Model: ModelConfig{Provider: "fake"}}),
				&testModelResolver{model: &scriptedModel{}}, NewMemoryManager(configDir),
				NewBuiltinToolSet(HIDConfig{}, AudioConfig{}, SearchConfig{}, ProxyConfig{}), NewSkillIndex(),
			)
			defer runtime.Close()
			server := &Server{runtime: runtime}
			defer server.Close()
			store := server.rawConversation()
			store.appendMessage(Message{Type: "user", RequestID: "previous-user", Content: "private question"})
			event := conversationEvent(stream.EventTextDelta, "private draft")
			event.TurnID = "previous-user"
			store.observe(event)
			previous := store.sessionID
			coordinated := false
			coordinate := func(ctx context.Context, reset func(context.Context) error) error {
				coordinated = true
				if err := reset(ctx); err != nil {
					return err
				}
				if page := rawPage(t, server, "limit=50"); len(page.Messages) != 0 || page.SessionID == previous {
					t.Errorf("raw conversation not reset inside input pause: %+v", page)
				}
				if path != "/api/handoff-reset" {
					// Model a message arriving as the lifecycle resumes inputs.
					store.appendMessage(Message{Type: "user", RequestID: "resumed-input", Content: "new question"})
				}
				return nil
			}
			server.SetHistoryClear(coordinate)
			server.SetHandoffReset(coordinate)
			handler := server.handleClear
			switch path {
			case "/api/clear-all":
				handler = server.handleClearAll
			case "/api/handoff-reset":
				handler = server.handleHandoffReset
			}
			recorder := httptest.NewRecorder()
			handler(recorder, httptest.NewRequest(http.MethodPost, path, nil))
			if recorder.Code != http.StatusOK || !coordinated {
				t.Fatalf("reset: %d %s, coordinated=%t", recorder.Code, recorder.Body.String(), coordinated)
			}
			store.appendMessage(Message{Type: "assistant", RequestID: "previous-user", Content: "late private answer"})
			flushConversation(t, store)
			page := rawPage(t, server, "limit=50")
			want := 0
			if path != "/api/handoff-reset" {
				want = 1
			}
			if len(page.Messages) != want || page.SessionID == previous {
				t.Fatalf("reset retained old data or lost resumed input: %+v", page)
			}
			if want == 1 && page.Messages[0].Content != "new question" {
				t.Fatalf("resumed input changed: %+v", page.Messages[0])
			}
			restored := newTestConversationStore(t, store.path, nil)
			if !reflect.DeepEqual(restored.messages, page.Messages) && !(len(restored.messages) == 0 && want == 0) {
				t.Fatalf("journal after reset differs on restart: %+v", restored.messages)
			}
		})
	}
}

// Providers can start a reply before finalizing the user's audio transcript.
func TestConversationAnchorsLateTranscriptAboveItsReply(t *testing.T) {
	store := newConversationStore("", nil)
	emit := func(kind stream.EventKind, itemID, responseID, text string) {
		event := stream.NewEvent(stream.EventIdentity{EventID: "event", Sequence: 1, ConversationID: "test", SessionEpoch: 1, ItemID: itemID, ResponseID: responseID}, kind, map[string]string{"text": text})
		event.Origin = "realtimevoice"
		store.observe(event)
	}
	emit(stream.EventTurnCommitted, "item-1", "", "")
	emit(stream.EventResponseStarted, "", "resp-1", "")
	emit(stream.EventTextDelta, "", "resp-1", "first reply")
	emit(stream.EventTranscriptFinal, "item-1", "", "first question")
	emit(stream.EventResponseTerminal, "", "resp-1", "")
	// A transcript that arrives before its reply keeps arrival order, and the
	// next response must not be bound to that already-placed item.
	emit(stream.EventTurnCommitted, "item-2", "", "")
	emit(stream.EventTranscriptFinal, "item-2", "", "second question")
	emit(stream.EventResponseStarted, "", "resp-2", "")
	emit(stream.EventTextDelta, "", "resp-2", "second reply")
	emit(stream.EventResponseTerminal, "", "resp-2", "")
	// Qwen Live has no input item ID or commit. The adapter associates
	// lagging ASR with the reply using their media timestamps.
	emit(stream.EventResponseStarted, "", "resp-3", "")
	emit(stream.EventTextDelta, "", "resp-3", "third reply")
	emit(stream.EventTranscriptFinal, "", "resp-3", "third question")
	emit(stream.EventTextFinal, "", "resp-3", "third reply, complete")
	var got []string
	for _, message := range store.messages {
		got = append(got, message.Content)
	}
	want := []string{"first question", "first reply", "second question", "second reply", "third question", "third reply, complete"}
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Fatalf("order = %q, want %q", got, want)
	}
	if store.messages[4].BeforeID != store.messages[5].ID {
		t.Fatal("live clients need the assistant row ID to place late ASR")
	}
}

func TestRawConversationLateOutputUpdatesCompletedReply(t *testing.T) {
	path := filepath.Join(t.TempDir(), "history.jsonl")
	store := newTestConversationStore(t, path, nil)
	emit := func(id string, kind stream.EventKind, text string, late bool) {
		e := conversationEvent(kind, text)
		e.Origin, e.TurnID, e.ResponseID = "realtimevoice", "", id
		e.Payload = map[string]any{"Text": text, "LateTranscript": late}
		store.observe(e)
	}
	emit("one", stream.EventTextDelta, "first", false)
	id := store.messages[0].ID
	emit("one", stream.EventResponseTerminal, "", false)
	emit("one", stream.EventTextDelta, " reply", true)
	emit("one", stream.EventTextFinal, "first reply!", true)
	emit("two", stream.EventResponseTerminal, "", false)
	emit("two", stream.EventTextDelta, "only late", true)
	flushConversation(t, store)
	got := newTestConversationStore(t, path, nil).messages
	if len(got) != 2 || got[0].ID != id || got[0].Content != "first replyfirst reply!" || got[1].Content != "only late" || got[0].Status != "" || got[1].Status != "" {
		t.Fatalf("reloaded replies: %+v", got)
	}
}
