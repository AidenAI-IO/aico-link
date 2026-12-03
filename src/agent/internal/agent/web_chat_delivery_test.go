package agent

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
)

func TestRawConversationWebDeliveryReservationAndRetry(t *testing.T) {
	server := &Server{}
	claim := func() (*httptest.ResponseRecorder, func(), bool) {
		req := httptest.NewRequest(http.MethodPost, "/api/chat", nil)
		req.Header.Set("Idempotency-Key", "retry")
		rec := httptest.NewRecorder()
		release, ok := server.claimWebChatDelivery(rec, req, "retry")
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
	release()
	rec, _, ok = claim()
	if ok || !strings.Contains(rec.Body.String(), "request_already_accepted") {
		t.Fatal("accepted delivery could execute twice")
	}
	req := httptest.NewRequest(http.MethodPost, "/api/chat", nil)
	legacyRelease, ok := server.claimWebChatDelivery(httptest.NewRecorder(), req, "retry")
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
