package agent

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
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
	if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &item) != nil || item.Title != "A" || item.Kind != feed.KindOrdinary {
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

func TestFeedHTTPFeedbackLifecycle(t *testing.T) {
	h := newFeedHarness(t)
	server := &Server{runtime: &Runtime{proactiveFeed: h.service}}
	handler := server.Handler()
	it := stagedFeedItem("Flight")
	it.FeedbackTopic = "travel_prep"
	it.Sources = []feed.Source{{Type: feed.SourceCalendar}}
	facts := CompanionFacts{Known: true, Current: true, ConnectedApps: []string{feed.SourceCalendar}}
	h.service.phoneFacts = func() CompanionFacts { return facts }
	saved, err := h.store.Publish(it)
	if err != nil {
		t.Fatal(err)
	}
	var events int
	h.store.OnChange(func() { events++ })
	request := func(method, path, body string, want int) string {
		t.Helper()
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, httptest.NewRequest(method, path, strings.NewReader(body)))
		if rec.Code != want {
			t.Fatalf("%s %s = %d %s, want %d", method, path, rec.Code, rec.Body.String(), want)
		}
		return rec.Body.String()
	}
	path := "/api/feed/" + saved.ID
	vote := path + "/feedback"
	if got := request("GET", path, "", 200); !strings.Contains(got, `"feedback":null`) {
		t.Fatalf("missing neutral state: %s", got)
	}
	for _, bad := range []string{"", `{}`, `{"value":"skip"}`, `{"value":"like","kind":"discovery"}`, `{"value":"like"} {}`} {
		request("PUT", vote, bad, 400)
	}
	request("DELETE", vote, "", 204)
	for range 2 {
		got := request("PUT", vote, `{"value":"like"}`, 200)
		if !strings.Contains(got, `"feedback":"like"`) {
			t.Fatal(got)
		}
	}
	if events != 1 {
		t.Fatalf("duplicate and invalid writes emitted events: %d", events)
	}
	request("PUT", vote, `{"value":"dislike"}`, 200)
	for _, url := range []string{path, "/api/feed"} {
		got := request("GET", url, "", 200)
		if !strings.Contains(got, `"feedback":"dislike"`) || !strings.Contains(got, `"feedback_topic":"travel_prep"`) {
			t.Fatal(got)
		}
	}
	request("DELETE", vote, "", 204)
	request("PUT", vote, `{"value":"like"}`, 200)
	request("DELETE", "/api/feed", "", 204)
	request("PUT", vote, `{"value":"like"}`, 404)
	// A retained vote still depends on the latest sharing report.
	facts.Current = false
	if got := request("GET", "/api/feed-preferences", "", 200); strings.TrimSpace(got) != `{"feed_preferences":{}}` {
		t.Fatalf("counted an unconfirmed source: %s", got)
	}
	facts.Current = true
	if got := request("GET", "/api/feed-preferences", "", 200); !strings.Contains(got, `"prefer":["travel_prep"]`) {
		t.Fatal(got)
	}
	request("DELETE", "/api/feed-feedback", "", 204)
	request("DELETE", "/api/feed-feedback", "", 204)
	if got := request("GET", "/api/feed-preferences", "", 200); strings.TrimSpace(got) != `{"feed_preferences":{}}` {
		t.Fatal(got)
	}
	if events != 6 || len(h.store.Dismissed()) != 1 {
		t.Fatalf("events=%d dismissals=%v", events, h.store.Dismissed())
	}
}
