package agent

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"aico-agent/internal/feed"
	"aico-agent/internal/stream"
)

func TestFeedHTTPListGetDeleteAndClear(t *testing.T) {
	h := newFeedHarness(t)
	runtime := &Runtime{proactiveFeed: h.service}
	server := &Server{runtime: runtime, semanticEvents: newSemanticEventBroadcaster(16)}
	runtime.OnProactiveFeedChange(server.announceFeedUpdated)
	h.store.OnChange(runtime.proactiveFeedChanged)
	cursor := server.semanticEvents.Cursor()
	var ids []string
	for _, title := range []string{"A", "B", "C"} {
		item, err := h.store.Publish(stagedFeedItem(title))
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, item.ID)
		h.clock.add(time.Second)
	}
	serve := func(method, target string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(method, target, nil)
		if target == "/api/feed" || len(target) > len("/api/feed") && target[len("/api/feed")] == '?' {
			server.handleFeed(rec, req)
		} else {
			server.handleFeedItem(rec, req)
		}
		return rec
	}

	rec := serve(http.MethodGet, "/api/feed?limit=2")
	var page feedPage
	if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &page) != nil || len(page.Items) != 2 || page.Items[0].Title != "C" || page.NextBefore == "" {
		t.Fatalf("page 1 = %d %s", rec.Code, rec.Body.String())
	}
	if rec := serve(http.MethodDelete, "/api/feed/"+ids[1]); rec.Code != http.StatusNoContent {
		t.Fatalf("delete page boundary status = %d", rec.Code)
	}
	rec = serve(http.MethodGet, "/api/feed?limit=2&before="+page.NextBefore)
	page = feedPage{}
	if json.Unmarshal(rec.Body.Bytes(), &page) != nil || len(page.Items) != 1 || page.Items[0].Title != "A" || page.NextBefore != "" {
		t.Fatalf("page 2 = %s", rec.Body.String())
	}
	if rec := serve(http.MethodGet, "/api/feed?limit=0"); rec.Code != http.StatusBadRequest {
		t.Fatalf("limit=0 status = %d", rec.Code)
	}

	rec = serve(http.MethodGet, "/api/feed/"+ids[0])
	var item feed.Item
	if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &item) != nil || item.Title != "A" {
		t.Fatalf("get = %d %s", rec.Code, rec.Body.String())
	}
	if rec := serve(http.MethodDelete, "/api/feed/"+ids[0]); rec.Code != http.StatusNoContent {
		t.Fatalf("delete status = %d", rec.Code)
	}
	if rec := serve(http.MethodDelete, "/api/feed/"+ids[0]); rec.Code != http.StatusNotFound {
		t.Fatalf("second delete status = %d", rec.Code)
	}
	if rec := serve(http.MethodGet, "/api/feed/"+ids[0]); rec.Code != http.StatusNotFound {
		t.Fatalf("get deleted status = %d", rec.Code)
	}
	if rec := serve(http.MethodDelete, "/api/feed"); rec.Code != http.StatusNoContent {
		t.Fatalf("clear status = %d", rec.Code)
	}
	rec = serve(http.MethodGet, "/api/feed")
	if rec.Body.String() != "{\"items\":[]}\n" {
		t.Fatalf("after clear = %s", rec.Body.String())
	}

	replay, _, unsubscribe := server.semanticEvents.Subscribe(&cursor)
	unsubscribe()
	if len(replay.Events) != 6 {
		t.Fatalf("events = %d, want one per change (3 publishes, 2 deletes, clear)", len(replay.Events))
	}
	for _, event := range replay.Events {
		if event.Kind != stream.EventFeedUpdated {
			t.Fatalf("event kind = %s", event.Kind)
		}
	}
}

func TestFeedHTTPUnavailableWithoutRunningFeed(t *testing.T) {
	server := &Server{runtime: &Runtime{}}
	rec := httptest.NewRecorder()
	server.handleFeed(rec, httptest.NewRequest(http.MethodGet, "/api/feed", nil))
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d", rec.Code)
	}
}
