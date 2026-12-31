package agent

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"aico-agent/internal/feed"

	langtools "github.com/tmc/langchaingo/tools"
)

// runManual requests a run and waits for the evaluation it starts.
func (h *feedHarness) runManual(full bool) {
	h.t.Helper()
	if err := h.service.RequestRun(full); err != nil {
		h.t.Fatal(err)
	}
	h.service.maybeEvaluate()
	h.service.wg.Wait()
}

func TestProactiveFeedManualRunEvaluatesBeforeItIsDue(t *testing.T) {
	h := newFeedHarness(t)
	now := h.clock.now()
	// The next check is hours away and nothing is new.
	h.saveState(feed.RunState{LastTickAt: now.Add(-time.Hour), LastFullEvalAt: now.Add(-time.Hour)})
	h.material = func() *feedMaterial { return &feedMaterial{} }
	var trigger string
	h.evaluate = func(_ context.Context, work *feedAgentRun) error {
		trigger = work.trigger
		work.staged = []feed.Item{stagedFeedItem("Trip")}
		return nil
	}
	h.runManual(false)
	if h.evals != 1 || trigger != feedTriggerScheduled {
		t.Fatalf("evals = %d trigger = %q, want one regular evaluation", h.evals, trigger)
	}
	items, _ := h.store.List(10, "")
	if len(items) != 1 || items[0].Trigger != feedTriggerScheduled {
		t.Fatalf("items = %+v, want the item stored as by a regular check", items)
	}
	state := h.state()
	if !state.LastTickAt.Equal(now) || !state.LastFullEvalAt.Equal(now.Add(-time.Hour)) || state.Cursors["f"] != "c" {
		t.Fatalf("state = %+v, want the check committed like a scheduled one", state)
	}
	runs := h.service.debug.summaries(feedDebugEvaluation)
	if len(runs) != 1 || !runs[0].Manual || runs[0].Outcome != feedOutcomeCommitted || runs[0].Published != 1 ||
		runs[0].ID != items[0].RunID || len(runs[0].ItemIDs) != 1 || runs[0].ItemIDs[0] != items[0].ID {
		t.Fatalf("runs = %+v", runs)
	}
}

func TestProactiveFeedManualFullRunIsAFullEvaluation(t *testing.T) {
	h := newFeedHarness(t)
	now := h.clock.now()
	h.saveState(feed.RunState{LastTickAt: now.Add(-time.Hour), LastFullEvalAt: now.Add(-time.Hour)})
	var full []bool
	gather := h.service.gather
	h.service.gather = func(ctx context.Context, cfg Config, req feedCollectRequest) (*feedMaterial, error) {
		full = append(full, req.full)
		return gather(ctx, cfg, req)
	}
	var trigger string
	var discovery bool
	h.evaluate = func(_ context.Context, work *feedAgentRun) error {
		trigger, discovery = work.trigger, work.material.DiscoveryOpen
		return nil
	}
	h.runManual(true)
	if len(full) != 1 || !full[0] || trigger != feedTriggerDaily || !discovery {
		t.Fatalf("full = %v trigger = %q discovery = %t, want a full evaluation", full, trigger, discovery)
	}
	if state := h.state(); !state.LastFullEvalAt.Equal(now) {
		t.Fatalf("state = %+v, want the full evaluation recorded", state)
	}
}

func TestProactiveFeedRequestRunRefusesWhenBusyOrDisabled(t *testing.T) {
	h := newFeedHarness(t)
	if err := h.service.RequestRun(false); err != nil {
		t.Fatal(err)
	}
	if err := h.service.RequestRun(true); !errors.Is(err, errFeedBusy) {
		t.Fatalf("second request = %v, want busy", err)
	}
	h.service.mu.Lock()
	h.service.manual, h.service.evaluating = nil, true
	h.service.mu.Unlock()
	if err := h.service.RequestRun(false); !errors.Is(err, errFeedBusy) {
		t.Fatalf("request while evaluating = %v, want busy", err)
	}
	disabled := false
	h.cfg.ProactiveFeed.Enabled = &disabled
	if err := h.service.RequestRun(false); !errors.Is(err, errFeedDisabled) {
		t.Fatalf("request while disabled = %v, want disabled", err)
	}
}

func TestProactiveFeedDisableDropsAPendingManualRun(t *testing.T) {
	h := newFeedHarness(t)
	if err := h.service.RequestRun(false); err != nil {
		t.Fatal(err)
	}
	disabled := false
	h.cfg.ProactiveFeed.Enabled = &disabled
	h.service.step()
	if h.service.debugSnapshot().Runtime.ManualPending {
		t.Fatal("a disabled feed kept the manual run")
	}
}

func TestProactiveFeedRecordsEvaluationOutcomes(t *testing.T) {
	h := newFeedHarness(t)
	now := h.clock.now()
	h.saveState(feed.RunState{LastTickAt: now.Add(-5 * time.Hour), LastFullEvalAt: now.Add(-time.Hour)})
	h.material = func() *feedMaterial { return &feedMaterial{} }
	h.service.evaluateOnce(context.Background())

	h.material = func() *feedMaterial { return &feedMaterial{newReasons: []string{"conversation"}} }
	h.evaluate = func(context.Context, *feedAgentRun) error { return errSilentTaskUnconfirmed }
	h.clock.add(feed.TickInterval)
	h.service.evaluateOnce(context.Background())

	runs := h.service.debug.summaries(feedDebugEvaluation)
	if len(runs) != 2 {
		t.Fatalf("runs = %+v", runs)
	}
	if runs[1].Outcome != feedOutcomeNoNewMaterial || runs[1].FinishedAt == nil || runs[1].Manual {
		t.Fatalf("first run = %+v, want a skipped check", runs[1])
	}
	if runs[0].Outcome != feedOutcomeFailed || !strings.Contains(runs[0].Detail, errSilentTaskUnconfirmed.Error()) ||
		len(runs[0].NewReasons) != 1 || !runs[0].HasMaterial {
		t.Fatalf("latest run = %+v, want the failure with its material", runs[0])
	}
}

func TestFeedDebugLogKeepsRecentRunsAndOnlyTheLatestMaterial(t *testing.T) {
	log := &feedDebugLog{now: time.Now}
	var ids []string
	for i := range feedDebugKeep + 2 {
		trace := log.start(feedDebugEvaluation, string(rune('a'+i)), nil)
		trace.setMaterial(map[string]int{"run": i})
		trace.finish(feedOutcomeCommitted, "")
		ids = append(ids, trace.run.ID)
	}
	runs := log.summaries(feedDebugEvaluation)
	if len(runs) != feedDebugKeep || runs[0].ID != ids[len(ids)-1] || runs[len(runs)-1].ID != ids[2] {
		t.Fatalf("runs = %d, newest %q oldest %q", len(runs), runs[0].ID, runs[len(runs)-1].ID)
	}
	if runs[0].Calls != nil || runs[0].Material != nil || !runs[0].HasMaterial || runs[1].HasMaterial {
		t.Fatalf("summaries = %+v, want material on the latest run only", runs[:2])
	}
	latest, ok := log.detail(ids[len(ids)-1])
	if !ok || string(latest.Material) != `{"run":11}` {
		t.Fatalf("detail = %+v", latest)
	}
	if _, ok := log.detail(ids[0]); ok {
		t.Fatal("a run beyond the limit is still kept")
	}
	// A delivery leaves the material alone; the next evaluation drops it even
	// if it ends before collecting its own.
	log.start(feedDebugDelivery, "delivery", nil).finish(feedOutcomeSent, "")
	if runs := log.summaries(feedDebugEvaluation); !runs[0].HasMaterial {
		t.Fatal("a delivery dropped the latest material")
	}
	log.start(feedDebugEvaluation, "skipped", nil).finish(feedOutcomeNoNewMaterial, "")
	for _, run := range log.summaries(feedDebugEvaluation) {
		if run.HasMaterial {
			t.Fatalf("run %q keeps material after a newer evaluation started", run.ID)
		}
	}
}

func TestFeedTraceClipsCallsAndKeepsTheirURLs(t *testing.T) {
	log := &feedDebugLog{now: time.Now}
	trace := log.start(feedDebugEvaluation, "run", nil)
	output := `{"url":"https://example.com/a?x=1\u0026y=2"} see https://example.com/b. ` + strings.Repeat("长", feedDebugTextLimit)
	trace.call(feedCallerModel, "web_search", `{"query":"q"}`, output, errors.New("partial"), time.Now())
	run, _ := log.detail("run")
	call := run.Calls[0]
	if call.Tool != "web_search" || call.Caller != feedCallerModel || call.Input != `{"query":"q"}` || call.Error != "partial" {
		t.Fatalf("call = %+v", call)
	}
	if call.OutputBytes != len(output) || !call.OutputClipped || len(call.Output) > feedDebugTextLimit+len("…") || !strings.HasSuffix(call.Output, "…") {
		t.Fatalf("output kept %d of %d bytes", len(call.Output), call.OutputBytes)
	}
	if strings.Join(call.URLs, " ") != "https://example.com/a?x=1&y=2 https://example.com/b" {
		t.Fatalf("urls = %v", call.URLs)
	}
	if run.CallCount != 1 {
		t.Fatalf("call count = %d", run.CallCount)
	}
	// A result just over the limit is clipped even though the preview, with
	// its ellipsis, is not shorter than the result.
	trace.call(feedCallerModel, "web_scraper", "", strings.Repeat("a", feedDebugTextLimit+1), nil, time.Now())
	trace.call(feedCallerModel, "weather", "", "北京", nil, time.Now())
	run, _ = log.detail("run")
	if !run.Calls[1].OutputClipped || run.Calls[2].OutputClipped {
		t.Fatalf("clipped = %t, %t; want only the long result clipped", run.Calls[1].OutputClipped, run.Calls[2].OutputClipped)
	}
}

type fakeFeedReadTool struct{ result string }

func (fakeFeedReadTool) Name() string        { return "web_scraper" }
func (fakeFeedReadTool) Description() string { return "" }
func (t fakeFeedReadTool) Call(context.Context, string) (string, error) {
	return t.result, nil
}

var _ langtools.Tool = fakeFeedReadTool{}

func TestFeedEvaluationRecordsEveryToolCall(t *testing.T) {
	log := &feedDebugLog{now: time.Now}
	work := &feedAgentRun{now: time.Now(), material: &feedMaterial{}, trace: log.start(feedDebugEvaluation, "run", nil)}
	read := feedPageTool{Tool: fakeFeedReadTool{result: "page at https://example.com/page"}, pages: &work.pages, trace: work.trace}
	if _, err := read.Call(context.Background(), `{"url":"https://example.com/page"}`); err != nil {
		t.Fatal(err)
	}
	var publish langtools.Tool
	for _, tool := range feedTools.bind(work) {
		if tool.Name() == "feed_publish" {
			publish = tool.Implementation
		}
	}
	if _, err := publish.Call(context.Background(), `{"title":"Fair","body":"b","sources":[{"type":"memory"}],"timing":"now"}`); err != nil {
		t.Fatal(err)
	}
	if _, err := publish.Call(context.Background(), `not json`); err == nil {
		t.Fatal("malformed arguments were accepted")
	}
	run, _ := log.detail("run")
	if len(run.Calls) != 3 {
		t.Fatalf("calls = %+v", run.Calls)
	}
	if run.Calls[0].Tool != "web_scraper" || len(run.Calls[0].URLs) != 1 || !work.pages.seen("https://example.com/page") {
		t.Fatalf("read call = %+v", run.Calls[0])
	}
	if run.Calls[1].Tool != "feed_publish" || run.Calls[1].Output != "Rejected: dedupe_key is required." {
		t.Fatalf("publish call = %+v, want the rejection kept", run.Calls[1])
	}
	if run.Calls[2].Error == "" {
		t.Fatalf("malformed call = %+v, want its decoding error", run.Calls[2])
	}
}

type stubFeedPhone struct{}

func (stubFeedPhone) CompanionAppFacts() CompanionFacts { return CompanionFacts{} }
func (stubFeedPhone) Read(_ context.Context, command string, _ any, _ time.Duration) (map[string]any, error) {
	if command == "health_query" {
		return nil, errors.New("not shared")
	}
	return map[string]any{"city": "Hangzhou"}, nil
}

func TestFeedTracedPhoneRecordsReadsOfTheRunInContext(t *testing.T) {
	log := &feedDebugLog{now: time.Now}
	trace := log.start(feedDebugEvaluation, "run", nil)
	phone := feedTracedPhone{stubFeedPhone{}}
	if _, err := phone.Read(context.Background(), "location_get", nil, time.Second); err != nil {
		t.Fatal(err)
	}
	ctx := withFeedTrace(context.Background(), trace)
	_, _ = phone.Read(ctx, "location_get", map[string]bool{"include_address": true}, time.Second)
	_, _ = phone.Read(ctx, "health_query", nil, time.Second)
	run, _ := log.detail("run")
	if len(run.Calls) != 2 {
		t.Fatalf("calls = %+v, want only the reads of the run", run.Calls)
	}
	if call := run.Calls[0]; call.Caller != feedCallerBoard || call.Input != `{"include_address":true}` || call.Output != `{"city":"Hangzhou"}` {
		t.Fatalf("location call = %+v", call)
	}
	if call := run.Calls[1]; call.Error != "not shared" || call.Output != "" {
		t.Fatalf("health call = %+v", call)
	}
}

func TestProactiveFeedRecordsDeliveries(t *testing.T) {
	h := newFeedHarness(t)
	item, err := h.store.Publish(stagedFeedItem("Trip"))
	if err != nil {
		t.Fatal(err)
	}
	h.service.deliver(context.Background(), h.cfg)
	runs := h.service.debug.summaries(feedDebugDelivery)
	if len(runs) != 1 || runs[0].Outcome != feedOutcomeSent || len(runs[0].ItemIDs) != 1 || runs[0].ItemIDs[0] != item.ID {
		t.Fatalf("deliveries = %+v", runs)
	}
	run, _ := h.service.debug.detail(runs[0].ID)
	if len(run.Calls) != 1 || run.Calls[0].Tool != "notification_send" || !strings.Contains(run.Calls[0].Input, item.ID) {
		t.Fatalf("calls = %+v", run.Calls)
	}
	// A step without due items records nothing.
	h.service.deliver(context.Background(), h.cfg)
	if got := len(h.service.debug.summaries(feedDebugDelivery)); got != 1 {
		t.Fatalf("deliveries = %d, want none for a step with nothing due", got)
	}
}

func TestProactiveFeedMergesRepeatedDeliveriesWithoutRoute(t *testing.T) {
	h := newFeedHarness(t)
	h.notifier.available = false
	if _, err := h.store.Publish(stagedFeedItem("Trip")); err != nil {
		t.Fatal(err)
	}
	for range 3 {
		h.service.deliver(context.Background(), h.cfg)
	}
	runs := h.service.debug.summaries(feedDebugDelivery)
	if len(runs) != 1 || runs[0].Outcome != feedOutcomeNoRoute || runs[0].Repeats != 2 {
		t.Fatalf("deliveries = %+v, want one record repeated twice", runs)
	}
	h.notifier.available = true
	h.service.deliver(context.Background(), h.cfg)
	if runs = h.service.debug.summaries(feedDebugDelivery); len(runs) != 2 || runs[0].Outcome != feedOutcomeSent {
		t.Fatalf("deliveries = %+v, want the send recorded separately", runs)
	}
}

func TestFeedDebugHTTP(t *testing.T) {
	h := newFeedHarness(t)
	h.notifier.status = PhoneBridgeStatus{Connected: true, AppState: "background"}
	server := &Server{runtime: &Runtime{proactiveFeed: h.service}}
	serve := func(handler http.HandlerFunc, method, target, body string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		handler(rec, httptest.NewRequest(method, target, strings.NewReader(body)))
		return rec
	}
	if _, err := h.store.Publish(stagedFeedItem("Trip")); err != nil {
		t.Fatal(err)
	}

	rec := serve(server.handleDebugFeed, http.MethodGet, "/api/debug/feed", "")
	var snapshot feedDebugSnapshot
	if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &snapshot) != nil {
		t.Fatalf("snapshot = %d %s", rec.Code, rec.Body.String())
	}
	if !snapshot.Enabled || snapshot.Frequency != feed.FrequencyMedium || len(snapshot.Items) != 1 || snapshot.Notifications.Pending != 1 ||
		snapshot.Phone == nil || !snapshot.Phone.Connected || snapshot.Schedule.NextTrigger != feedTriggerDaily || snapshot.Timezone != "UTC" {
		t.Fatalf("snapshot = %s", rec.Body.String())
	}

	if rec := serve(server.handleDebugFeedRun, http.MethodPost, "/api/debug/feed/run", `{"full":true}`); rec.Code != http.StatusAccepted {
		t.Fatalf("run = %d %s", rec.Code, rec.Body.String())
	}
	if rec := serve(server.handleDebugFeedRun, http.MethodPost, "/api/debug/feed/run", ""); rec.Code != http.StatusConflict {
		t.Fatalf("second run = %d, want conflict", rec.Code)
	}
	if rec := serve(server.handleDebugFeedRun, http.MethodPost, "/api/debug/feed/run", `{"fast":true}`); rec.Code != http.StatusBadRequest {
		t.Fatalf("unknown field = %d, want bad request", rec.Code)
	}
	for _, body := range []string{`{"full":true} x`, `{"full":true}{}`} {
		if rec := serve(server.handleDebugFeedRun, http.MethodPost, "/api/debug/feed/run", body); rec.Code != http.StatusBadRequest {
			t.Fatalf("trailing data %q = %d, want bad request", body, rec.Code)
		}
	}
	if rec := serve(server.handleDebugFeedRun, http.MethodGet, "/api/debug/feed/run", ""); rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("GET run = %d", rec.Code)
	}
	h.service.maybeEvaluate()
	h.service.wg.Wait()

	rec = serve(server.handleDebugFeed, http.MethodGet, "/api/debug/feed", "")
	snapshot = feedDebugSnapshot{}
	if json.Unmarshal(rec.Body.Bytes(), &snapshot) != nil || len(snapshot.Evaluations) != 1 || !snapshot.Evaluations[0].Full || snapshot.Runtime.ManualPending {
		t.Fatalf("snapshot after run = %s", rec.Body.String())
	}
	id := snapshot.Evaluations[0].ID
	rec = serve(server.handleDebugFeedRunDetail, http.MethodGet, "/api/debug/feed/runs/"+id, "")
	var run feedDebugRun
	if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &run) != nil || run.ID != id || len(run.Material) == 0 {
		t.Fatalf("detail = %d %s", rec.Code, rec.Body.String())
	}
	if rec := serve(server.handleDebugFeedRunDetail, http.MethodGet, "/api/debug/feed/runs/missing", ""); rec.Code != http.StatusNotFound {
		t.Fatalf("missing run = %d", rec.Code)
	}

	unavailable := &Server{runtime: &Runtime{}}
	if rec := serve(unavailable.handleDebugFeed, http.MethodGet, "/api/debug/feed", ""); rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("without a feed = %d", rec.Code)
	}
}

func TestFeedDebugSnapshotShowsTodaysDiscoveryQuota(t *testing.T) {
	h := newFeedHarness(t)
	state := h.state()
	state.RecordDiscovery(h.clock.now(), time.UTC, true)
	h.saveState(state)
	got := h.service.debugSnapshot().Schedule.Discovery
	if want := (feedDebugDiscovery{ItemsLeft: 2, NotificationsLeft: 0}); got != want {
		t.Fatalf("discovery = %+v, want %+v", got, want)
	}
}

func TestFeedDebugSnapshotShowsFeedbackAndPreferences(t *testing.T) {
	h := newFeedHarness(t)
	topic := feed.FeedbackTopics(feed.KindOrdinary)[0]
	liked := stagedFeedItem("Liked")
	liked.FeedbackTopic = topic
	saved, err := h.store.Publish(liked)
	if err != nil {
		t.Fatal(err)
	}
	untouched, err := h.store.Publish(stagedFeedItem("Untouched"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.store.SetFeedback(saved.ID, feed.Like); err != nil {
		t.Fatal(err)
	}
	snapshot := h.service.debugSnapshot()
	if prefs := snapshot.Preferences; prefs == nil || prefs.Ordinary == nil || !slices.Equal(prefs.Ordinary.Prefer, []string{topic}) {
		t.Fatalf("preferences = %+v, want %s preferred", prefs, topic)
	}
	feedback := map[string]feedDebugItem{}
	for _, item := range snapshot.Items {
		feedback[item.ID] = item
	}
	if got := feedback[saved.ID]; got.Feedback != feed.Like || !got.FeedbackUsed || got.FeedbackTopic != topic {
		t.Fatalf("liked item = %+v", got)
	}
	if got := feedback[untouched.ID]; got.Feedback != "" || got.FeedbackUsed {
		t.Fatalf("untouched item = %+v", got)
	}
}

func TestProactiveFeedFinishesACappedManualFullReview(t *testing.T) {
	h := newFeedHarness(t)
	now := h.clock.now()
	h.saveState(feed.RunState{LastTickAt: now.Add(-time.Hour), LastFullEvalAt: now.Add(-time.Hour)})
	var full []bool
	gather := h.service.gather
	h.service.gather = func(ctx context.Context, cfg Config, req feedCollectRequest) (*feedMaterial, error) {
		full = append(full, req.full)
		return gather(ctx, cfg, req)
	}
	h.evaluate = func(_ context.Context, work *feedAgentRun) error {
		work.capped = len(full) == 1
		return nil
	}
	h.runManual(true)
	if state := h.state(); state.RecheckAt.IsZero() || !state.FullEvalDue(h.clock.now()) {
		t.Fatalf("state = %+v, want the capped full review still due", state)
	}
	h.clock.add(feed.FollowUpDelay)
	h.service.evaluateOnce(context.Background())
	if len(full) != 2 || !full[1] {
		t.Fatalf("full = %v, want the follow-up to finish the full review", full)
	}
	if state := h.state(); state.FullEvalDue(h.clock.now()) || !state.LastFullEvalAt.Equal(h.clock.now()) {
		t.Fatalf("state = %+v, want the full review finished", state)
	}
}

func TestProactiveFeedManualRunRetriesDroppedMaterial(t *testing.T) {
	h := newFeedHarness(t)
	now := h.clock.now()
	key := h.material().key()
	h.saveState(feed.RunState{LastTickAt: now.Add(-time.Hour), LastFullEvalAt: now.Add(-time.Hour), Failures: feedMaxFailures, FailedMaterial: key})
	h.runManual(false)
	if h.evals != 1 {
		t.Fatalf("evals = %d, want a manual run to call the model on material past the failure limit", h.evals)
	}
	if state := h.state(); state.Failures != 0 || state.FailedMaterial != "" {
		t.Fatalf("state = %+v, want the successful run to clear the failures", state)
	}
	if runs := h.service.debug.summaries(feedDebugEvaluation); runs[0].Outcome != feedOutcomeCommitted {
		t.Fatalf("outcome = %q, want committed", runs[0].Outcome)
	}
}

func TestProactiveFeedClearForgetsTheDebugHistoryAndAPendingManualRun(t *testing.T) {
	h := newFeedHarness(t)
	h.runManual(false)
	if _, err := h.store.Publish(stagedFeedItem("Trip")); err != nil {
		t.Fatal(err)
	}
	h.service.deliver(context.Background(), h.cfg)
	evaluation := h.service.debug.summaries(feedDebugEvaluation)
	if len(evaluation) != 1 || !evaluation[0].HasMaterial || len(h.service.debug.summaries(feedDebugDelivery)) != 1 {
		t.Fatal("the runs to clear were not recorded")
	}
	if err := h.service.RequestRun(true); err != nil {
		t.Fatal(err)
	}
	if err := h.service.Clear(); err != nil {
		t.Fatal(err)
	}
	// The runs came from the conversation, memory and phone data the reset
	// removed.
	snapshot := h.service.debugSnapshot()
	if len(snapshot.Evaluations) != 0 || len(snapshot.Deliveries) != 0 {
		t.Fatalf("evaluations = %d deliveries = %d, want none after a clear", len(snapshot.Evaluations), len(snapshot.Deliveries))
	}
	if _, ok := h.service.debug.detail(evaluation[0].ID); ok {
		t.Fatal("the run detail with its material is still served after a clear")
	}
	// A run requested before the clear must not skip the wait it sets.
	if snapshot.Runtime.ManualPending {
		t.Fatal("a clear kept the pending manual run")
	}
	evals := h.evals
	h.service.maybeEvaluate()
	h.service.wg.Wait()
	if h.evals != evals {
		t.Fatal("the manual run requested before the clear still started")
	}
}

func TestFeedDebugDetailIsACopy(t *testing.T) {
	log := &feedDebugLog{now: time.Now}
	trace := log.start(feedDebugEvaluation, "run", nil)
	trace.setMaterial(map[string]string{"a": "b"})
	trace.call(feedCallerModel, "web_search", "", "https://example.com/a", nil, time.Now())
	detail, _ := log.detail("run")
	detail.Material[0] = 'x'
	detail.Calls[0].URLs[0] = "changed"
	kept, _ := log.detail("run")
	if string(kept.Material) != `{"a":"b"}` || kept.Calls[0].URLs[0] != "https://example.com/a" {
		t.Fatalf("material = %s urls = %v, want the log unchanged by edits to a detail", kept.Material, kept.Calls[0].URLs)
	}
}
