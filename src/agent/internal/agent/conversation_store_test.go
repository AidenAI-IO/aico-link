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
	store := newConversationStore(path, func(err error) { t.Errorf("journal: %v", err) })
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
	reloaded := newConversationStore(path, func(err error) { t.Fatal(err) })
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
	store := newConversationStore(path, nil)
	store.appendMessage(Message{Type: "user", RequestID: "first", Content: "original"})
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
	store = newConversationStore(path, func(err error) { t.Fatal(err) })
	store.appendMessage(Message{Type: "user", RequestID: "second", Content: "after restart"})
	if got := newConversationStore(path, func(err error) { t.Fatal(err) }); len(got.messages) != 2 {
		t.Fatal("valid records were lost after truncated suffix")
	}
	if err := store.reset(); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(data), "original") || len(newConversationStore(path, nil).messages) != 0 {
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
	store := newConversationStore("", nil)
	store.observe(conversationEvent(stream.EventReasoningReset, ""))
	if len(store.messages) != 0 {
		t.Fatal("a reasoning reset created an empty reply")
	}
	store.observe(conversationEvent(stream.EventReasoningDelta, "discarded reasoning"))
	store.observe(conversationEvent(stream.EventReasoningReset, ""))
	store.observe(conversationEvent(stream.EventTextDelta, "Hello"))
	transcript := conversationEvent(stream.EventTranscriptFinal, "Hi")
	transcript.ItemID, transcript.Origin = "input-1", "realtimevoice"
	store.observe(transcript)
	store.appendMessage(Message{Type: "assistant", RequestID: "run", Content: "Hello", Timestamp: time.Now()})
	if len(store.messages) != 2 || store.messages[0].Type != "user" || store.messages[1].Content != "Hello" || store.messages[1].ReasoningContent != "" {
		t.Fatalf("transcript order/reset=%+v", store.messages)
	}
}

func TestRawConversationUncorrelatedFinalsRemainSeparate(t *testing.T) {
	store := newConversationStore("", nil)
	for range 2 {
		store.appendMessage(Message{Type: "assistant", Content: "Done"})
	}
	if len(store.messages) != 2 || store.messages[0].ID == store.messages[1].ID {
		t.Fatal("identical replies without request correlation were merged")
	}
}

func TestRawConversationRealtimeToolsCloseThePrecedingSegment(t *testing.T) {
	store := newConversationStore("", nil)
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
}

func TestRawConversationCheckpointsSurviveRestartWithoutReorderingConcurrentReplies(t *testing.T) {
	path := filepath.Join(t.TempDir(), "messages.jsonl")
	store := newConversationStore(path, func(err error) { t.Fatal(err) })
	store.observe(conversationEvent(stream.EventTextDelta, "first"))
	first := store.messages[0]
	second := conversationEvent(stream.EventTextDelta, "second")
	second.TurnID = "another-run"
	store.observe(second)
	store.appendMessage(Message{Type: "assistant", RequestID: "another-run", Content: "second"})
	store.checkpoints[first.ID] = time.Now().Add(-2 * time.Second)
	store.observe(conversationEvent(stream.EventTextDelta, " checkpoint"))
	if err := os.WriteFile(filepath.Join(path+".pending", "000-bad.json"), []byte("invalid checkpoint"), 0600); err != nil {
		t.Fatal(err)
	}
	var recoveryErrors []error
	reloaded := newConversationStore(path, func(err error) { recoveryErrors = append(recoveryErrors, err) })
	if len(recoveryErrors) != 1 {
		t.Fatalf("checkpoint error was not reported: %v", recoveryErrors)
	}
	if len(reloaded.messages) != 2 || reloaded.messages[0].ID != first.ID || reloaded.messages[0].Content != "first checkpoint" || reloaded.messages[0].Status != "interrupted" || reloaded.messages[1].Content != "second" {
		t.Fatalf("recovered messages=%+v", reloaded.messages)
	}
}

func TestRawConversationSteerDoesNotReplaceTheOriginalInput(t *testing.T) {
	store := newConversationStore("", nil)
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
	store := newConversationStore("", nil)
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
	store := newConversationStore(path, func(err error) { t.Fatal(err) })
	store.observe(conversationEvent(stream.EventTextDelta, "checkpointed"))
	store.observe(conversationEvent(stream.EventTextDelta, " uncheckpointed"))
	oldSession, oldRevision := store.sessionID, store.revision
	recovered := newConversationStore(path, func(err error) { t.Fatal(err) })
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
	store := newConversationStore(path, nil)
	if !store.appendDisabled {
		t.Fatal("unreadable journal still accepts appends")
	}
	if err := store.reset(); err != nil {
		t.Fatal(err)
	}
	store.appendMessage(Message{Type: "user", RequestID: "new", Content: "after clear"})
	reloaded := newConversationStore(path, func(err error) { t.Fatal(err) })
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
	store := newConversationStore(path, func(err error) { t.Fatal(err) })
	store.appendMessage(Message{Type: "user", Content: "first"})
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
	if restored := newConversationStore(path, func(err error) { t.Fatal(err) }); len(restored.messages) != 2 || restored.messages[1].Content != "second" {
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
}
