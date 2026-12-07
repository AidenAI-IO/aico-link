package agent

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestRawConversationWebDeliveryConfirmsDiskBeforeExecution(t *testing.T) {
	for _, failed := range []bool{false, true} {
		t.Run(map[bool]string{false: "durable", true: "write failure"}[failed], func(t *testing.T) {
			server := newHistoryPageTestServer(t, 0)
			defer server.runtime.Close()
			defer server.Close()
			store := server.rawConversation()
			var restore func()
			if failed {
				restore = blockConversationJournal(t, store)
				defer func() {
					if restore != nil {
						restore()
					}
				}()
			}
			called := false
			server.SetRealtimeChatHandler(func(context.Context, RealtimeChatRequest) (<-chan RealtimeChatEvent, error) {
				called = true
				// Open immediately, without draining the original store first.
				restored := newTestConversationStore(t, store.path, nil)
				if _, exists := restored.indices["user:accepted"]; !exists {
					t.Error("execution started before acceptance reached disk")
				}
				events := make(chan RealtimeChatEvent, 1)
				events <- RealtimeChatEvent{Type: RealtimeChatEventDone, Response: "done"}
				close(events)
				return events, nil
			})
			timeout := 5 * time.Second
			if failed {
				timeout = 50 * time.Millisecond
			}
			ctx, cancel := context.WithTimeout(context.Background(), timeout)
			defer cancel()
			req := httptest.NewRequestWithContext(ctx, http.MethodPost, "/api/chat", strings.NewReader(`{"message":"question","request_id":"accepted"}`))
			req.Header.Set("Idempotency-Key", "accepted")
			rec := httptest.NewRecorder()
			server.handleChatStream(rec, req)
			if failed {
				if called || rec.Code != http.StatusServiceUnavailable {
					t.Fatalf("failed acceptance executed=%t status=%d", called, rec.Code)
				}
				changed := httptest.NewRequest(http.MethodPost, "/api/chat", strings.NewReader(`{"message":"different command","request_id":"accepted"}`))
				changed.Header.Set("Idempotency-Key", "accepted")
				conflict := httptest.NewRecorder()
				server.handleChatStream(conflict, changed)
				if called || conflict.Code != http.StatusConflict {
					t.Fatalf("changed retry executed=%t status=%d", called, conflict.Code)
				}
				restore()
				restore = nil
				// The same key must resume the input that never reached execution.
				retry := httptest.NewRequest(http.MethodPost, "/api/chat", strings.NewReader(`{"message":"question","request_id":"accepted"}`))
				retry.Header.Set("Idempotency-Key", "accepted")
				retried := httptest.NewRecorder()
				server.handleChatStream(retried, retry)
				if !called || retried.Code != http.StatusOK {
					t.Fatalf("recovery did not resume: called=%t status=%d body=%s", called, retried.Code, retried.Body)
				}
			} else if !called || rec.Code != http.StatusOK {
				t.Fatalf("durable acceptance executed=%t status=%d", called, rec.Code)
			}
			retry := httptest.NewRequest(http.MethodPost, "/api/chat", strings.NewReader(`{"message":"question","request_id":"accepted"}`))
			retry.Header.Set("Idempotency-Key", "accepted")
			duplicate := httptest.NewRecorder()
			server.handleChatStream(duplicate, retry)
			if duplicate.Code != http.StatusConflict || !strings.Contains(duplicate.Body.String(), "request_already_accepted") {
				t.Fatalf("executed request was resumable: %d %s", duplicate.Code, duplicate.Body)
			}
			users := 0
			for _, item := range rawPage(t, server, "limit=50").Messages {
				if item.Type == "user" {
					users++
				}
			}
			if users != 1 {
				t.Fatalf("retry duplicated user input: %d", users)
			}
		})
	}
}

func TestRawConversationWebDeliveryReservationAndRetry(t *testing.T) {
	server := &Server{}
	claim := func() (*httptest.ResponseRecorder, func(), bool) {
		req := httptest.NewRequest(http.MethodPost, "/api/chat", nil)
		req.Header.Set("Idempotency-Key", "retry")
		rec := httptest.NewRecorder()
		release, ok := server.claimWebChatDelivery(rec, req, ChatRequest{RequestID: "retry"})
		return rec, release, ok
	}
	_, release, ok := claim()
	if !ok {
		t.Fatal("first delivery rejected")
	}
	rec, _, ok := claim()
	if ok || rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "request_pending") {
		t.Fatal("concurrent delivery was not held")
	}
	release()
	_, release, ok = claim()
	if !ok {
		t.Fatal("rejected delivery could not be retried")
	}
	server.rawConversation().appendMessage(Message{Type: "user", RequestID: "retry", Content: "question"})
	confirmation := httptest.NewRequest(http.MethodPost, "/api/chat", nil)
	confirmation.Header.Set("Idempotency-Key", "retry")
	if err := server.confirmWebChatDelivery(context.Background(), confirmation, "retry"); err != nil {
		t.Fatal(err)
	}
	release()
	rec, _, ok = claim()
	if ok || !strings.Contains(rec.Body.String(), "request_already_accepted") {
		t.Fatal("accepted delivery could execute twice")
	}
	req := httptest.NewRequest(http.MethodPost, "/api/chat", nil)
	legacyRelease, ok := server.claimWebChatDelivery(httptest.NewRecorder(), req, ChatRequest{RequestID: "retry"})
	if !ok {
		t.Fatal("legacy request-ID reuse changed")
	}
	legacyRelease()
}

func TestRawConversationWebRetryRecognizesAcceptedRequestAfterRestart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "messages.jsonl")
	first := newTestConversationStore(t, path, func(err error) { t.Fatal(err) })
	first.appendMessage(Message{Type: "user", RequestID: "accepted", Content: "question"})
	flushConversation(t, first)
	server := &Server{conversation: newTestConversationStore(t, path, func(err error) { t.Fatal(err) })}
	server.conversationOnce.Do(func() {})
	req := httptest.NewRequest(http.MethodPost, "/api/chat", strings.NewReader(`{"message":"question","request_id":"accepted"}`))
	req.Header.Set("Idempotency-Key", "accepted")
	rec := httptest.NewRecorder()
	// No Runtime is installed: a duplicate must return before executing tools.
	server.handleChatStream(rec, req)
	var body struct {
		Error string `json:"error"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if rec.Code != http.StatusConflict || body.Error != "request_already_accepted" {
		t.Fatalf("duplicate = %d %s", rec.Code, rec.Body.String())
	}
	if len(server.rawConversation().messages) != 1 {
		t.Fatal("retry changed the raw history")
	}
}
