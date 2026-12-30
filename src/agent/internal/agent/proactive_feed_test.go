package agent

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"aico-agent/internal/feed"
	"aico-agent/internal/routines"
)

type feedTestClock struct {
	mu sync.Mutex
	at time.Time
}

func (c *feedTestClock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.at
}

func (c *feedTestClock) add(d time.Duration) {
	c.mu.Lock()
	c.at = c.at.Add(d)
	c.mu.Unlock()
}

type fakeFeedSystem struct {
	mu            sync.Mutex
	saved         []time.Time
	cancels       int
	nextCancelErr error
	handlers      map[string]func(routines.Routine)
}

func (f *fakeFeedSystem) HandleSystem(owner string, fn func(routines.Routine)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.handlers == nil {
		f.handlers = map[string]func(routines.Routine){}
	}
	f.handlers[owner] = fn
}

func (f *fakeFeedSystem) SaveSystem(_ context.Context, owner string, at time.Time) (routines.Routine, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.saved = append(f.saved, at)
	return routines.Routine{Owner: owner, RunAt: at}, nil
}

func (f *fakeFeedSystem) CancelSystem(context.Context, string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.cancels++
	err := f.nextCancelErr
	f.nextCancelErr = nil
	return err
}

func (f *fakeFeedSystem) lastSaved() time.Time {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.saved) == 0 {
		return time.Time{}
	}
	return f.saved[len(f.saved)-1]
}

type fakeFeedNotifier struct {
	mu        sync.Mutex
	status    PhoneBridgeStatus
	available bool
	sendErr   error
	sent      []feedNotification
	// onSend runs while Send is in progress, and onStatus while Status is
	// read, both without the notifier lock.
	onSend   func()
	onStatus func()
}

func (f *fakeFeedNotifier) Status() PhoneBridgeStatus {
	if f.onStatus != nil {
		f.onStatus()
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.status
}

func (f *fakeFeedNotifier) RouteAvailable(context.Context) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.available
}

func (f *fakeFeedNotifier) Send(_ context.Context, n feedNotification) error {
	if f.onSend != nil {
		f.onSend()
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.sendErr != nil {
		return f.sendErr
	}
	f.sent = append(f.sent, n)
	return nil
}

func (f *fakeFeedNotifier) OnAvailabilityChange(func()) {}

type feedHarness struct {
	t        *testing.T
	service  *proactiveFeedService
	store    *feed.Store
	clock    *feedTestClock
	cfg      Config
	material func() *feedMaterial
	evaluate func(context.Context, *feedAgentRun) error
	evals    int
	system   *fakeFeedSystem
	notifier *fakeFeedNotifier
}

func newFeedHarness(t *testing.T) *feedHarness {
	t.Helper()
	dir := t.TempDir()
	clock := &feedTestClock{at: time.Date(2026, 12, 21, 10, 0, 0, 0, time.UTC)}
	store, err := feed.Open(dir, clock.now)
	if err != nil {
		t.Fatal(err)
	}
	h := &feedHarness{t: t, store: store, clock: clock, system: &fakeFeedSystem{}, notifier: &fakeFeedNotifier{available: true}}
	h.cfg.Timezone = "UTC"
	h.material = func() *feedMaterial { return &feedMaterial{newReasons: []string{"conversation"}} }
	h.evaluate = func(context.Context, *feedAgentRun) error { return nil }
	service := newProactiveFeedService(dir, store)
	service.now = clock.now
	service.config = func() Config { return h.cfg }
	service.gather = func(_ context.Context, _ Config, req feedCollectRequest) (*feedMaterial, error) {
		m := h.material()
		m.FullEvaluation = req.full
		if m.progress.Cursors == nil {
			m.progress.Cursors = map[string]string{"f": "c"}
		}
		return m, nil
	}
	service.evaluate = func(ctx context.Context, work *feedAgentRun) error {
		h.evals++
		return h.evaluate(ctx, work)
	}
	service.system = h.system
	service.notifier = h.notifier
	h.service = service
	t.Cleanup(service.stop)
	return h
}

func (h *feedHarness) state() feed.RunState {
	h.t.Helper()
	state, err := feed.LoadState(h.service.dir)
	if err != nil {
		h.t.Fatal(err)
	}
	return state
}

func (h *feedHarness) saveState(state feed.RunState) {
	h.t.Helper()
	if err := feed.SaveState(h.service.dir, state); err != nil {
		h.t.Fatal(err)
	}
}

func stagedFeedItem(title string) feed.Item {
	return feed.Item{Title: title, Body: "body of " + title, DedupeKey: "matter:" + title, Sources: []feed.Source{{Type: feed.SourceMemory, Ref: "mem_1"}}}
}

func TestProactiveFeedSkipsTickWithoutNewMaterial(t *testing.T) {
	h := newFeedHarness(t)
	now := h.clock.now()
	h.saveState(feed.RunState{LastTickAt: now.Add(-5 * time.Hour), LastFullEvalAt: now.Add(-time.Hour)})
	h.material = func() *feedMaterial { return &feedMaterial{} }
	h.service.evaluateOnce(context.Background(), nil)
	if h.evals != 0 {
		t.Fatalf("model called %d times without new material", h.evals)
	}
	state := h.state()
	if !state.LastTickAt.Equal(now) || state.Cursors["f"] != "c" {
		t.Fatalf("state = %+v, want tick recorded and progress kept", state)
	}
}

func TestProactiveFeedFullEvaluationRunsWithoutNewMaterial(t *testing.T) {
	h := newFeedHarness(t)
	now := h.clock.now()
	h.saveState(feed.RunState{LastTickAt: now.Add(-5 * time.Hour), LastFullEvalAt: now.Add(-25 * time.Hour)})
	h.material = func() *feedMaterial { return &feedMaterial{} }
	var trigger string
	h.evaluate = func(_ context.Context, work *feedAgentRun) error {
		trigger = work.trigger
		return nil
	}
	h.service.evaluateOnce(context.Background(), nil)
	if h.evals != 1 || trigger != feedTriggerDaily {
		t.Fatalf("evals = %d trigger = %q, want one daily evaluation", h.evals, trigger)
	}
	if state := h.state(); !state.LastFullEvalAt.Equal(now) || !state.LastEvalAt.Equal(now) {
		t.Fatalf("state = %+v", state)
	}
}

func TestProactiveFeedCommitsStagedItemsAndResumesRegularChecks(t *testing.T) {
	h := newFeedHarness(t)
	now := h.clock.now()
	h.saveState(feed.RunState{LastTickAt: now.Add(-5 * time.Hour), LastFullEvalAt: now.Add(-time.Hour), Failures: 2, FailedMaterial: "old"})
	h.evaluate = func(_ context.Context, work *feedAgentRun) error {
		work.staged = []feed.Item{stagedFeedItem("Trip"), stagedFeedItem("Parcel")}
		return nil
	}
	h.service.evaluateOnce(context.Background(), nil)
	items, _ := h.store.List(10, "")
	if len(items) != 2 {
		t.Fatalf("items = %d, want 2", len(items))
	}
	if items[0].Trigger != feedTriggerScheduled || items[0].RunID == "" {
		t.Fatalf("item provenance = %q/%q", items[0].Trigger, items[0].RunID)
	}
	state := h.state()
	if !state.RecheckAt.IsZero() || state.Failures != 0 || state.FailedMaterial != "" || state.Cursors["f"] != "c" {
		t.Fatalf("state = %+v", state)
	}
	if !state.NextEvalAt(now).Equal(now.Add(feed.TickInterval)) {
		t.Fatalf("next evaluation = %s, want the regular check", state.NextEvalAt(now))
	}
}

func TestProactiveFeedTruncatedMaterialSchedulesFollowUp(t *testing.T) {
	h := newFeedHarness(t)
	now := h.clock.now()
	h.saveState(feed.RunState{LastTickAt: now.Add(-5 * time.Hour), LastFullEvalAt: now.Add(-time.Hour)})
	h.material = func() *feedMaterial {
		return &feedMaterial{newReasons: []string{"memory"}, truncated: true}
	}
	h.service.evaluateOnce(context.Background(), nil)
	if state := h.state(); !state.RecheckAt.Equal(now.Add(feed.FollowUpDelay)) {
		t.Fatalf("recheck = %s, want a follow-up for the records not shown", state.RecheckAt)
	}
}

func TestProactiveFeedCappedRunKeepsMaterialForTheFollowUp(t *testing.T) {
	h := newFeedHarness(t)
	now := h.clock.now()
	h.saveState(feed.RunState{LastTickAt: now.Add(-5 * time.Hour), LastFullEvalAt: now.Add(-time.Hour)})
	h.evaluate = func(_ context.Context, work *feedAgentRun) error {
		work.staged = []feed.Item{stagedFeedItem("Trip")}
		work.capped = true
		return nil
	}
	h.service.evaluateOnce(context.Background(), nil)
	state := h.state()
	if state.Cursors != nil || !state.RecheckAt.Equal(now.Add(feed.FollowUpDelay)) {
		t.Fatalf("state = %+v, want the capped material kept for the follow-up", state)
	}
	if items, _ := h.store.List(10, ""); len(items) != 1 {
		t.Fatalf("items = %d, want the staged item stored", len(items))
	}
	// A follow-up that hits the cap again on the same material commits it,
	// so a model that keeps overflowing cannot loop.
	h.clock.add(feed.FollowUpDelay)
	h.service.evaluateOnce(context.Background(), nil)
	if state := h.state(); state.Cursors["f"] != "c" || !state.RecheckAt.IsZero() {
		t.Fatalf("state after the second capped run = %+v", state)
	}
}

func TestProactiveFeedUnconfirmedRunCommitsNothing(t *testing.T) {
	h := newFeedHarness(t)
	h.evaluate = func(_ context.Context, work *feedAgentRun) error {
		work.staged = []feed.Item{stagedFeedItem("Trip")}
		return errSilentTaskUnconfirmed
	}
	h.service.evaluateOnce(context.Background(), nil)
	if items, _ := h.store.List(10, ""); len(items) != 0 {
		t.Fatalf("unconfirmed run published %d items", len(items))
	}
	state := h.state()
	if state.Failures != 1 || state.FailedMaterial == "" || state.Cursors != nil {
		t.Fatalf("state = %+v, want one counted failure and no progress", state)
	}
}

func TestProactiveFeedDropsMaterialAfterRepeatedFailures(t *testing.T) {
	h := newFeedHarness(t)
	h.evaluate = func(context.Context, *feedAgentRun) error { return errSilentTaskUnconfirmed }
	for range feedMaxFailures {
		h.clock.add(feed.TickInterval)
		h.service.evaluateOnce(context.Background(), nil)
	}
	if h.state().Failures != feedMaxFailures {
		t.Fatalf("failures = %d", h.state().Failures)
	}
	h.clock.add(feed.TickInterval)
	h.service.evaluateOnce(context.Background(), nil)
	if h.evals != feedMaxFailures {
		t.Fatalf("evals = %d, want the failing material not evaluated again", h.evals)
	}
	if state := h.state(); state.Failures != 0 || state.Cursors["f"] != "c" {
		t.Fatalf("state = %+v, want the material dropped", state)
	}
}

func TestProactiveFeedDefinitiveFailureConsumesDueRecheck(t *testing.T) {
	h := newFeedHarness(t)
	now := h.clock.now()
	h.saveState(feed.RunState{LastTickAt: now.Add(-time.Hour), LastFullEvalAt: now.Add(-time.Hour), RecheckAt: now.Add(-time.Minute)})
	h.evaluate = func(context.Context, *feedAgentRun) error { return errSilentTaskUnconfirmed }
	h.service.evaluateOnce(context.Background(), nil)
	state := h.state()
	if state.Failures != 1 || !state.RecheckAt.IsZero() {
		t.Fatalf("state = %+v, want the failure counted and the due recheck consumed", state)
	}
	if next := state.NextEvalAt(now); !next.Equal(now.Add(feed.TickInterval)) {
		t.Fatalf("next evaluation = %s, want the regular tick", next)
	}
}

func TestProactiveFeedDroppingMaterialConsumesDueRecheck(t *testing.T) {
	h := newFeedHarness(t)
	now := h.clock.now()
	key := h.material().key()
	h.saveState(feed.RunState{LastTickAt: now.Add(-time.Hour), LastFullEvalAt: now.Add(-time.Hour), RecheckAt: now.Add(-time.Minute), Failures: feedMaxFailures, FailedMaterial: key})
	h.service.evaluateOnce(context.Background(), nil)
	if h.evals != 0 {
		t.Fatalf("evals = %d, want the material dropped", h.evals)
	}
	if state := h.state(); !state.RecheckAt.IsZero() || state.Failures != 0 {
		t.Fatalf("state = %+v, want the due recheck consumed", state)
	}
}

func TestProactiveFeedFailedPublishKeepsMaterialForRetry(t *testing.T) {
	h := newFeedHarness(t)
	now := h.clock.now()
	h.saveState(feed.RunState{LastTickAt: now.Add(-5 * time.Hour), LastFullEvalAt: now.Add(-time.Hour)})
	dismissed, err := h.store.Publish(feed.Item{Title: "Old", Body: "x", DedupeKey: "old", Sources: []feed.Source{{Type: feed.SourceMemory}}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.store.Delete(dismissed.ID); err != nil {
		t.Fatal(err)
	}
	h.evaluate = func(_ context.Context, work *feedAgentRun) error {
		stale := stagedFeedItem("Stale")
		expired := now.Add(-time.Minute)
		stale.ExpiresAt = &expired
		again := stagedFeedItem("Old again")
		again.DedupeKey = "old"
		work.staged = []feed.Item{stagedFeedItem("Trip"), stale, again}
		return nil
	}
	h.service.evaluateOnce(context.Background(), nil)
	items, _ := h.store.List(10, "")
	if len(items) != 1 || items[0].Title != "Trip" {
		t.Fatalf("items = %+v, want the successful item stored", items)
	}
	state := h.state()
	if state.Cursors != nil || !state.RecheckAt.Equal(now.Add(feed.FollowUpDelay)) {
		t.Fatalf("state = %+v, want progress kept back and a retry soon", state)
	}
	h.clock.add(feed.FollowUpDelay)
	h.evaluate = func(_ context.Context, work *feedAgentRun) error {
		work.staged = []feed.Item{stagedFeedItem("Trip")}
		return nil
	}
	h.service.evaluateOnce(context.Background(), nil)
	if items, _ := h.store.List(10, ""); len(items) != 1 {
		t.Fatalf("retry stored %d items, want the Trip item updated in place", len(items))
	}
	if state := h.state(); state.Cursors["f"] != "c" {
		t.Fatalf("state after retry = %+v", state)
	}
}

func TestProactiveFeedStateWriteFailureKeepsTheNextDeadline(t *testing.T) {
	h := newFeedHarness(t)
	path := filepath.Join(h.service.dir, "run-state.json")
	// Block just the state file's atomic rename, even when running as root.
	if err := os.Mkdir(path, 0o700); err != nil {
		t.Fatal(err)
	}
	h.service.evaluateOnce(context.Background(), nil)
	h.service.reschedule()
	if got := h.system.lastSaved(); !got.Equal(h.clock.now().Add(feed.TickInterval)) {
		t.Fatalf("next evaluation = %s, want the regular tick", got)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	// A later delivery should persist both its own state and the evaluation.
	h.service.update(0, func(st *feed.RunState) { st.Delivery = st.Delivery.Record(h.clock.now()) })
	if state := h.state(); state.Cursors["f"] != "c" || len(state.Delivery.Recent) != 1 {
		t.Fatalf("state after storage recovered = %+v", state)
	}
}

func TestProactiveFeedDismissedPublishStillCommitsProgress(t *testing.T) {
	h := newFeedHarness(t)
	now := h.clock.now()
	h.saveState(feed.RunState{LastTickAt: now.Add(-5 * time.Hour), LastFullEvalAt: now.Add(-time.Hour)})
	old, err := h.store.Publish(feed.Item{Title: "Old", Body: "x", DedupeKey: "old", Sources: []feed.Source{{Type: feed.SourceMemory}}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.store.Delete(old.ID); err != nil {
		t.Fatal(err)
	}
	h.evaluate = func(_ context.Context, work *feedAgentRun) error {
		again := stagedFeedItem("Old again")
		again.DedupeKey = "old"
		work.staged = []feed.Item{again}
		return nil
	}
	h.service.evaluateOnce(context.Background(), nil)
	if state := h.state(); state.Cursors["f"] != "c" {
		t.Fatalf("state = %+v, want progress committed after a dismissed item", state)
	}
}

func TestProactiveFeedTemporaryFailureRetriesWithoutNewMaterial(t *testing.T) {
	for _, phase := range []string{"collection", "evaluation"} {
		t.Run(phase, func(t *testing.T) {
			h := newFeedHarness(t)
			now := h.clock.now()
			h.saveState(feed.RunState{LastTickAt: now.Add(-feed.TickInterval), LastFullEvalAt: now.Add(-time.Hour)})
			outage := errors.New("connection refused")
			gather := h.service.gather
			if phase == "collection" {
				h.service.gather = func(context.Context, Config, feedCollectRequest) (*feedMaterial, error) {
					return nil, outage
				}
			} else {
				h.evaluate = func(context.Context, *feedAgentRun) error { return outage }
			}
			h.service.maybeEvaluate()
			h.service.wg.Wait()
			h.service.reschedule()
			if state := h.state(); state.Failures != 0 || !h.system.lastSaved().Equal(now.Add(feed.FollowUpDelay)) {
				t.Fatalf("state = %+v wake-up = %v", state, h.system.lastSaved())
			}

			h.service.gather = gather
			h.material = func() *feedMaterial { return &feedMaterial{} }
			var trigger string
			h.evaluate = func(_ context.Context, work *feedAgentRun) error {
				trigger = work.trigger
				return nil
			}
			h.clock.add(feed.FollowUpDelay)
			h.service.maybeEvaluate()
			h.service.wg.Wait()
			if state := h.state(); trigger != feedTriggerRecheck || !state.NextEvalAt(h.clock.now()).Equal(h.clock.now().Add(feed.TickInterval)) {
				t.Fatalf("retry trigger = %q state = %+v", trigger, state)
			}
		})
	}
}

func TestProactiveFeedClearDuringEvaluationDiscardsResult(t *testing.T) {
	h := newFeedHarness(t)
	h.evaluate = func(_ context.Context, work *feedAgentRun) error {
		if err := h.service.Clear(); err != nil {
			t.Fatal(err)
		}
		work.staged = []feed.Item{stagedFeedItem("Trip")}
		return nil
	}
	h.service.evaluateOnce(context.Background(), nil)
	if items, _ := h.store.List(10, ""); len(items) != 0 {
		t.Fatalf("cleared feed got %d items", len(items))
	}
	if state := h.state(); state.Cursors != nil || !state.LastTickAt.Equal(h.clock.now()) {
		t.Fatalf("state = %+v, want the cleared state", state)
	}
}

func TestProactiveFeedSourceChangeDiscardsInFlightEvaluation(t *testing.T) {
	h := newFeedHarness(t)
	cfg := DefaultConfig()
	cfg.ConfigDir = t.TempDir()
	r := &Runtime{config: cfg, proactiveFeed: h.service}
	defer r.Close()
	h.service.config = r.ConfigSnapshot
	h.evaluate = func(ctx context.Context, work *feedAgentRun) error {
		cfg.ProactiveFeed.Sources.Calendar = boolPtr(false)
		if err := r.applyConfig(context.Background(), cfg); err != nil {
			t.Error(err)
			return err
		}
		if ctx.Err() == nil {
			t.Error("the running evaluation was not cancelled")
		}
		// A completed response may race with cancellation.
		work.staged = []feed.Item{stagedFeedItem("Old calendar event")}
		return nil
	}
	h.service.maybeEvaluate()
	h.service.wg.Wait()
	if items, _ := h.store.List(1, ""); len(items) > 0 || !h.state().LastTickAt.IsZero() {
		t.Fatal("the run with the old sources published or consumed the tick")
	}
}

func TestProactiveFeedRescheduleArmsEarliestWakeUp(t *testing.T) {
	h := newFeedHarness(t)
	now := h.clock.now()
	h.saveState(feed.RunState{LastTickAt: now})
	h.service.reschedule()
	if got := h.system.lastSaved(); !got.Equal(now.Add(feed.TickInterval)) {
		t.Fatalf("wake-up = %s, want next tick", got)
	}
	notify := now.Add(time.Hour)
	item := stagedFeedItem("Trip")
	item.NotifyAt = notify
	if _, err := h.store.Publish(item); err != nil {
		t.Fatal(err)
	}
	h.service.reschedule()
	if got := h.system.lastSaved(); !got.Equal(notify) {
		t.Fatalf("wake-up = %s, want notification time", got)
	}
	saves := len(h.system.saved)
	h.service.reschedule()
	if len(h.system.saved) != saves {
		t.Fatal("an unchanged wake-up was saved again")
	}
	h.cfg.ProactiveFeed.Enabled = boolPtr(false)
	h.service.step()
	if h.system.cancels == 0 {
		t.Fatal("disabling the feed kept the wake-up")
	}
}

func TestProactiveFeedRetriesFailedWakeCancellation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newFeedHarness(t)
		h.cfg.ProactiveFeed.Enabled = boolPtr(false)
		h.system.nextCancelErr = errors.New("cannot save routine")
		h.service.start()
		time.Sleep(3 * feedCancelRetry)
		synctest.Wait()
		if h.system.cancels != 2 || len(h.system.saved) != 0 || h.evals != 0 {
			t.Fatalf("disabled feed: cancels=%d saves=%d evaluations=%d", h.system.cancels, len(h.system.saved), h.evals)
		}
	})
}

func TestProactiveFeedDeliversInAppWhenForeground(t *testing.T) {
	h := newFeedHarness(t)
	h.notifier.status = PhoneBridgeStatus{Connected: true, AppState: "active"}
	if _, err := h.store.Publish(stagedFeedItem("Trip")); err != nil {
		t.Fatal(err)
	}
	h.service.deliver(context.Background(), h.cfg)
	items, _ := h.store.List(10, "")
	if items[0].Notification.Status != feed.NotifyInApp || len(h.notifier.sent) != 0 {
		t.Fatalf("notification = %+v sent = %d", items[0].Notification, len(h.notifier.sent))
	}
	if len(h.state().Delivery.Recent) != 1 {
		t.Fatal("in-app delivery not counted")
	}
}

func TestProactiveFeedMergesDueItemsIntoOneNotification(t *testing.T) {
	h := newFeedHarness(t)
	for _, title := range []string{"Trip", "Parcel"} {
		if _, err := h.store.Publish(stagedFeedItem(title)); err != nil {
			t.Fatal(err)
		}
	}
	h.service.deliver(context.Background(), h.cfg)
	if len(h.notifier.sent) != 1 || len(h.notifier.sent[0].IDs) != 2 || !strings.HasPrefix(h.notifier.sent[0].Body, "2 new updates") {
		t.Fatalf("sent = %+v", h.notifier.sent)
	}
	items, _ := h.store.List(10, "")
	for _, item := range items {
		if item.Notification.Status != feed.NotifySent {
			t.Fatalf("notification = %+v", item.Notification)
		}
	}
}

func TestProactiveFeedFrequencyDefersAndSkipsExpiring(t *testing.T) {
	h := newFeedHarness(t)
	now := h.clock.now()
	h.saveState(feed.RunState{Delivery: feed.DeliveryLog{Recent: []time.Time{now.Add(-time.Hour)}}})
	later := stagedFeedItem("Later")
	soon := stagedFeedItem("Soon")
	expires := now.Add(30 * time.Minute)
	soon.ExpiresAt = &expires
	for _, item := range []feed.Item{later, soon} {
		if _, err := h.store.Publish(item); err != nil {
			t.Fatal(err)
		}
	}
	h.service.deliver(context.Background(), h.cfg)
	if len(h.notifier.sent) != 0 {
		t.Fatal("sent within the medium frequency gap")
	}
	items, _ := h.store.List(10, "")
	for _, item := range items {
		switch item.Title {
		case "Later":
			if item.Notification.Status != feed.NotifyPending || !item.NotifyAt.Equal(now.Add(time.Hour)) {
				t.Fatalf("later = %+v at %s", item.Notification, item.NotifyAt)
			}
		case "Soon":
			if item.Notification.Status != feed.NotifySkipped {
				t.Fatalf("soon = %+v", item.Notification)
			}
		}
	}
}

func TestProactiveFeedWithoutRouteStaysPendingUntilAvailable(t *testing.T) {
	h := newFeedHarness(t)
	h.notifier.available = false
	if _, err := h.store.Publish(stagedFeedItem("Trip")); err != nil {
		t.Fatal(err)
	}
	h.service.deliver(context.Background(), h.cfg)
	if !h.service.routeBlocked {
		t.Fatal("route not marked blocked")
	}
	items, _ := h.store.List(10, "")
	if items[0].Notification.Status != feed.NotifyPending {
		t.Fatalf("notification = %+v", items[0].Notification)
	}
	h.service.reschedule()
	if got := h.system.lastSaved(); !got.Equal(h.clock.now()) {
		t.Fatalf("wake-up = %s, want the evaluation, not the blocked notification", got)
	}
}

func TestProactiveFeedAppRejectionMarksFailed(t *testing.T) {
	h := newFeedHarness(t)
	h.notifier.sendErr = &bridgeAppError{code: "permission_denied", message: "notifications off"}
	if _, err := h.store.Publish(stagedFeedItem("Trip")); err != nil {
		t.Fatal(err)
	}
	h.service.deliver(context.Background(), h.cfg)
	items, _ := h.store.List(10, "")
	if items[0].Notification.Status != feed.NotifyFailed {
		t.Fatalf("notification = %+v", items[0].Notification)
	}
}

func TestProactiveFeedRefreshRevisesBeforeSending(t *testing.T) {
	h := newFeedHarness(t)
	item := stagedFeedItem("Weather")
	item.RefreshBeforeNotify = true
	if _, err := h.store.Publish(item); err != nil {
		t.Fatal(err)
	}
	h.service.refresh = func(_ context.Context, item feed.Item, _ map[string]feedPhoneSnapshot, _ time.Time, _ *time.Location) (feed.Item, bool, error) {
		item.Title, item.Body = "Weather changed", "rain from 15:00"
		return item, true, nil
	}
	h.service.deliver(context.Background(), h.cfg)
	if len(h.notifier.sent) != 1 || h.notifier.sent[0].Title != "Weather changed" {
		t.Fatalf("sent = %+v", h.notifier.sent)
	}
	items, _ := h.store.List(10, "")
	if items[0].Body != "rain from 15:00" {
		t.Fatalf("stored body = %q", items[0].Body)
	}
}

func TestProactiveFeedDoesNotSendItemsDeletedBeforeDispatch(t *testing.T) {
	h := newFeedHarness(t)
	var ids []string
	for _, title := range []string{"Weather", "Parcel"} {
		item := stagedFeedItem(title)
		item.RefreshBeforeNotify = true
		stored, err := h.store.Publish(item)
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, stored.ID)
	}
	h.service.refresh = func(_ context.Context, item feed.Item, _ map[string]feedPhoneSnapshot, _ time.Time, _ *time.Location) (feed.Item, bool, error) {
		if item.ID == ids[0] {
			if _, err := h.service.Delete(item.ID); err != nil {
				t.Error(err)
			}
		}
		return item, false, nil
	}
	h.service.deliver(context.Background(), h.cfg)
	if len(h.notifier.sent) != 1 || len(h.notifier.sent[0].IDs) != 1 || h.notifier.sent[0].IDs[0] != ids[1] {
		t.Fatalf("sent = %+v, want only the item still in the feed", h.notifier.sent)
	}
	if got := len(h.service.state().Delivery.Recent); got != 1 {
		t.Fatalf("delivery count = %d", got)
	}
}

func TestProactiveFeedSkipsSendWhenEveryDueItemWasCleared(t *testing.T) {
	h := newFeedHarness(t)
	item := stagedFeedItem("Weather")
	item.RefreshBeforeNotify = true
	if _, err := h.store.Publish(item); err != nil {
		t.Fatal(err)
	}
	h.service.refresh = func(_ context.Context, item feed.Item, _ map[string]feedPhoneSnapshot, _ time.Time, _ *time.Location) (feed.Item, bool, error) {
		if err := h.service.ClearItems(); err != nil {
			t.Error(err)
		}
		return item, false, nil
	}
	h.service.deliver(context.Background(), h.cfg)
	if len(h.notifier.sent) != 0 {
		t.Fatalf("sent = %+v after the feed was cleared", h.notifier.sent)
	}
	if got := len(h.service.state().Delivery.Recent); got != 0 {
		t.Fatalf("delivery count = %d, want nothing counted", got)
	}
}

func TestProactiveFeedPublishWaitsForDispatchToFinish(t *testing.T) {
	h := newFeedHarness(t)
	if _, err := h.store.Publish(stagedFeedItem("Trip")); err != nil {
		t.Fatal(err)
	}
	later := h.clock.now().Add(time.Hour)
	ready, done := make(chan struct{}), make(chan struct{})
	h.notifier.onSend = func() {
		if h.service.dispatchMu.TryLock() {
			h.service.dispatchMu.Unlock()
			t.Error("Send ran without the dispatch lock")
		}
		go func() {
			defer close(done)
			revised := stagedFeedItem("Trip")
			revised.Body, revised.NotifyAt = "new plan", later
			work := &feedAgentRun{now: h.clock.now(), runID: "r2", trigger: feedTriggerScheduled, staged: []feed.Item{revised}}
			close(ready)
			h.service.commitEvaluation(h.service.generation, h.clock.now(), false, &feedMaterial{}, work)
		}()
		select {
		case <-ready:
		case <-time.After(time.Second):
			t.Error("publisher did not start")
		}
	}
	h.service.deliver(context.Background(), h.cfg)
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("publisher still blocked after the dispatch finished")
	}
	items, _ := h.store.List(10, "")
	if len(items) != 1 || items[0].Body != "new plan" || items[0].Notification.Status != feed.NotifyPending || !items[0].NotifyAt.Equal(later) {
		t.Fatalf("item = %+v, want the newer version still pending at its own time", items)
	}
}

func TestProactiveFeedInAppDeliveryLeavesAPostponedItemPending(t *testing.T) {
	h := newFeedHarness(t)
	h.notifier.status = PhoneBridgeStatus{Connected: true, AppState: "active"}
	if _, err := h.store.Publish(stagedFeedItem("Trip")); err != nil {
		t.Fatal(err)
	}
	later := h.clock.now().Add(10 * time.Hour)
	h.notifier.onStatus = func() {
		h.notifier.onStatus = nil
		postponed := stagedFeedItem("Trip")
		postponed.NotifyAt = later
		if _, err := h.store.Publish(postponed); err != nil {
			t.Error(err)
		}
	}
	h.service.deliver(context.Background(), h.cfg)
	items, _ := h.store.List(10, "")
	if items[0].Notification.Status != feed.NotifyPending || !items[0].NotifyAt.Equal(later) {
		t.Fatalf("item = %+v at %s, want it still pending at its new time", items[0].Notification, items[0].NotifyAt)
	}
}

func TestProactiveFeedDeferLeavesAPostponedItemAlone(t *testing.T) {
	h := newFeedHarness(t)
	now := h.clock.now()
	h.saveState(feed.RunState{Delivery: feed.DeliveryLog{Recent: []time.Time{now.Add(-time.Hour)}}})
	if _, err := h.store.Publish(stagedFeedItem("Trip")); err != nil {
		t.Fatal(err)
	}
	later := now.Add(10 * time.Hour)
	h.notifier.onStatus = func() {
		h.notifier.onStatus = nil
		postponed := stagedFeedItem("Trip")
		postponed.NotifyAt = later
		if _, err := h.store.Publish(postponed); err != nil {
			t.Error(err)
		}
	}
	h.service.deliver(context.Background(), h.cfg)
	items, _ := h.store.List(10, "")
	if items[0].Notification.Status != feed.NotifyPending || !items[0].NotifyAt.Equal(later) {
		t.Fatalf("item = %+v at %s, want its new time kept", items[0].Notification, items[0].NotifyAt)
	}
}

func TestProactiveFeedDisableDuringDeliveryStopsTheSend(t *testing.T) {
	h := newFeedHarness(t)
	item := stagedFeedItem("Weather")
	item.RefreshBeforeNotify = true
	if _, err := h.store.Publish(item); err != nil {
		t.Fatal(err)
	}
	h.service.refresh = func(_ context.Context, item feed.Item, _ map[string]feedPhoneSnapshot, _ time.Time, _ *time.Location) (feed.Item, bool, error) {
		disabled := false
		h.cfg.ProactiveFeed.Enabled = &disabled
		return item, false, nil
	}
	h.service.deliver(context.Background(), h.cfg)
	if len(h.notifier.sent) != 0 {
		t.Fatalf("sent = %+v after the feed was disabled", h.notifier.sent)
	}
	if items, _ := h.store.List(10, ""); items[0].Notification.Status != feed.NotifyPending {
		t.Fatalf("notification = %+v, want it left pending", items[0].Notification)
	}
}

func TestProactiveFeedDoesNotSendAnItemPostponedDuringDelivery(t *testing.T) {
	h := newFeedHarness(t)
	item := stagedFeedItem("Weather")
	item.RefreshBeforeNotify = true
	if _, err := h.store.Publish(item); err != nil {
		t.Fatal(err)
	}
	later := h.clock.now().Add(time.Hour)
	h.service.refresh = func(_ context.Context, item feed.Item, _ map[string]feedPhoneSnapshot, _ time.Time, _ *time.Location) (feed.Item, bool, error) {
		postponed := stagedFeedItem("Weather")
		postponed.NotifyAt = later
		if _, err := h.store.Publish(postponed); err != nil {
			t.Error(err)
		}
		return item, false, nil
	}
	h.service.deliver(context.Background(), h.cfg)
	if len(h.notifier.sent) != 0 {
		t.Fatalf("sent = %+v before the new notify time", h.notifier.sent)
	}
}

func TestComposeFeedNotification(t *testing.T) {
	health := stagedFeedItem("Sleep was short this week")
	health.Sources = []feed.Source{{Type: feed.SourceHealth}}
	if n := composeFeedNotification([]feed.Item{health}, "en"); n.Title != proactiveNotificationTitle || n.Body != health.Title {
		t.Fatalf("health notification = %+v", n)
	}
	long := stagedFeedItem("Trip")
	long.Body = strings.Repeat("x", 500)
	if n := composeFeedNotification([]feed.Item{long}, "en"); n.Title != "Trip" || len([]rune(n.Body)) != proactiveNotificationBodyRunes {
		t.Fatalf("single notification = %+v", n)
	}
	n := composeFeedNotification([]feed.Item{stagedFeedItem("A"), stagedFeedItem("B")}, "zh-CN")
	if n.Body != "2 条新动态：A；B" || len(n.IDs) != 2 {
		t.Fatalf("digest = %+v", n)
	}
}

func TestProactiveFeedClearItemsKeepsProgress(t *testing.T) {
	h := newFeedHarness(t)
	h.saveState(feed.RunState{Progress: feed.Progress{Cursors: map[string]string{"f": "kept"}}, LastTickAt: h.clock.now()})
	if _, err := h.store.Publish(stagedFeedItem("Trip")); err != nil {
		t.Fatal(err)
	}
	if err := h.service.ClearItems(); err != nil {
		t.Fatal(err)
	}
	if items, _ := h.store.List(10, ""); len(items) != 0 {
		t.Fatalf("items = %d", len(items))
	}
	if h.state().Cursors["f"] != "kept" {
		t.Fatal("clearing items reset the evaluation progress")
	}
	if got := h.store.Dismissed(); len(got) != 1 || got[0].Title != "Trip" {
		t.Fatalf("dismissed = %+v, want the cleared item remembered", got)
	}
}

func TestProactiveFeedShowsDismissedItemsToEvaluator(t *testing.T) {
	h := newFeedHarness(t)
	expires := h.clock.now().Add(48 * time.Hour)
	trip := stagedFeedItem("Beijing trip")
	trip.DedupeKey, trip.ExpiresAt = "trip:beijing", &expires
	published, err := h.store.Publish(trip)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.service.Delete(published.ID); err != nil {
		t.Fatal(err)
	}
	var dismissed []feedDismissedSummary
	h.evaluate = func(_ context.Context, work *feedAgentRun) error {
		dismissed = work.material.Dismissed
		return nil
	}
	h.service.evaluateOnce(context.Background(), nil)
	if len(dismissed) != 1 || dismissed[0].DedupeKey != "trip:beijing" || dismissed[0].Title != "Beijing trip" {
		t.Fatalf("dismissed material = %+v", dismissed)
	}
}

func TestProactiveFeedWaitsForPhoneBeforeReadingIt(t *testing.T) {
	h := newFeedHarness(t)
	h.notifier.available = false
	h.service.phoneWanted = func(Config, bool) bool { return true }
	h.service.phoneFacts = func() CompanionFacts {
		h.cfg.ProactiveFeed.Sources.Calendar = boolPtr(false)
		return CompanionFacts{Current: true}
	}
	h.service.routePoll = time.Millisecond
	go func() {
		time.Sleep(20 * time.Millisecond)
		h.notifier.mu.Lock()
		h.notifier.available = true
		h.notifier.mu.Unlock()
	}()
	var routeAtGather bool
	h.service.gather = func(ctx context.Context, cfg Config, _ feedCollectRequest) (*feedMaterial, error) {
		routeAtGather = h.notifier.RouteAvailable(ctx)
		if cfg.ProactiveFeed.Sources.CalendarOrDefault() {
			t.Error("collection used the calendar switch from before the wait")
		}
		return &feedMaterial{newReasons: []string{"conversation"}}, nil
	}
	h.service.evaluateOnce(context.Background(), nil)
	if !routeAtGather {
		t.Fatal("material was gathered before the phone reconnected")
	}
}

func TestProactiveFeedDoesNotWaitWithoutPhoneSources(t *testing.T) {
	h := newFeedHarness(t)
	h.notifier.available = false
	h.service.phoneWanted = func(Config, bool) bool { return false }
	h.service.routeWait = time.Hour
	done := make(chan struct{})
	go func() {
		h.service.evaluateOnce(context.Background(), nil)
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("evaluation waited for the phone although no phone source is wanted")
	}
}

func TestProactiveFeedWithoutNotifierDoesNotWakeForNotifications(t *testing.T) {
	h := newFeedHarness(t)
	h.service.notifier = nil
	now := h.clock.now()
	h.saveState(feed.RunState{LastTickAt: now})
	if _, err := h.store.Publish(stagedFeedItem("Trip")); err != nil {
		t.Fatal(err)
	}
	h.service.reschedule()
	if got := h.system.lastSaved(); !got.Equal(now.Add(feed.TickInterval)) {
		t.Fatalf("wake-up = %s, want the next tick only", got)
	}
}

func TestDisablingTheFeedWaitsForANotificationBeingSent(t *testing.T) {
	cfg := DefaultConfig()
	cfg.ConfigDir = t.TempDir()
	r := &Runtime{config: cfg}
	defer r.Close()
	dir := t.TempDir()
	store, err := feed.Open(dir, time.Now)
	if err != nil {
		t.Fatal(err)
	}
	r.proactiveFeed = newProactiveFeedService(dir, store)
	// A dispatch holds the lock from its enabled check through Send.
	r.proactiveFeed.dispatchMu.Lock()
	next := cfg
	disabled := false
	next.ProactiveFeed.Enabled = &disabled
	done := make(chan error, 1)
	go func() { done <- r.applyConfig(context.Background(), next) }()
	select {
	case err := <-done:
		r.proactiveFeed.dispatchMu.Unlock()
		t.Fatalf("the feed was disabled during a send: %v", err)
	case <-time.After(100 * time.Millisecond):
	}
	if !r.ConfigSnapshot().ProactiveFeed.EnabledOrDefault() {
		r.proactiveFeed.dispatchMu.Unlock()
		t.Fatal("the disable was written during a send")
	}
	r.proactiveFeed.dispatchMu.Unlock()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("the disable never applied after the send")
	}
	if r.ConfigSnapshot().ProactiveFeed.EnabledOrDefault() {
		t.Fatal("the feed is still enabled")
	}
}

func TestProactiveFeedBlockedRouteStillWakesForLaterItems(t *testing.T) {
	h := newFeedHarness(t)
	now := h.clock.now()
	h.saveState(feed.RunState{LastTickAt: now, LastFullEvalAt: now})
	later := stagedFeedItem("Parcel")
	later.NotifyAt = now.Add(time.Hour)
	for _, item := range []feed.Item{stagedFeedItem("Trip"), later} {
		if _, err := h.store.Publish(item); err != nil {
			t.Fatal(err)
		}
	}
	h.notifier.sendErr = errors.New("send timed out")
	h.service.deliver(context.Background(), h.cfg)
	h.service.reschedule()
	if got := h.system.lastSaved(); !got.Equal(later.NotifyAt) {
		t.Fatalf("wake-up = %s, want the later item at %s", got, later.NotifyAt)
	}
	h.notifier.sendErr = nil
	h.service.deliver(context.Background(), h.cfg)
	if len(h.notifier.sent) != 1 || h.service.routeBlocked {
		t.Fatalf("sent = %d routeBlocked = %t, want the route open after a send", len(h.notifier.sent), h.service.routeBlocked)
	}
}

func TestProactiveFeedAppOpenedDuringDeliveryGetsNoSystemNotification(t *testing.T) {
	h := newFeedHarness(t)
	item := stagedFeedItem("Weather")
	item.RefreshBeforeNotify = true
	if _, err := h.store.Publish(item); err != nil {
		t.Fatal(err)
	}
	h.service.refresh = func(_ context.Context, item feed.Item, _ map[string]feedPhoneSnapshot, _ time.Time, _ *time.Location) (feed.Item, bool, error) {
		h.notifier.mu.Lock()
		h.notifier.status = PhoneBridgeStatus{Connected: true, AppState: "active"}
		h.notifier.mu.Unlock()
		return item, false, nil
	}
	h.service.deliver(context.Background(), h.cfg)
	items, _ := h.store.List(10, "")
	if len(h.notifier.sent) != 0 || items[0].Notification.Status != feed.NotifyInApp {
		t.Fatalf("sent = %d notification = %+v, want the item shown in the App", len(h.notifier.sent), items[0].Notification)
	}
}

func TestProactiveFeedRefreshDoesNotOverwriteANewerEvaluation(t *testing.T) {
	h := newFeedHarness(t)
	item := stagedFeedItem("Weather")
	item.RefreshBeforeNotify = true
	if _, err := h.store.Publish(item); err != nil {
		t.Fatal(err)
	}
	h.service.refresh = func(_ context.Context, old feed.Item, _ map[string]feedPhoneSnapshot, _ time.Time, _ *time.Location) (feed.Item, bool, error) {
		h.clock.add(time.Second)
		newer := item
		newer.Body = "newer plan"
		if _, err := h.store.Publish(newer); err != nil {
			t.Error(err)
		}
		old.Body = "revision of the old plan"
		return old, true, nil
	}
	h.service.deliver(context.Background(), h.cfg)
	if len(h.notifier.sent) != 1 || h.notifier.sent[0].Body != "newer plan" {
		t.Fatalf("sent = %+v, want the newer evaluation", h.notifier.sent)
	}
	if items, _ := h.store.List(10, ""); items[0].Body != "newer plan" {
		t.Fatalf("stored body = %q", items[0].Body)
	}
}

func TestProactiveFeedEvaluationPreservesConcurrentRefresh(t *testing.T) {
	h := newFeedHarness(t)
	trip := stagedFeedItem("Flight")
	trip.Body, trip.RefreshBeforeNotify = "Departure at 15:00", true
	saved, err := h.store.Publish(trip)
	if err != nil {
		t.Fatal(err)
	}
	h.service.refresh = func(_ context.Context, item feed.Item, _ map[string]feedPhoneSnapshot, _ time.Time, _ *time.Location) (feed.Item, bool, error) {
		item.Body = "Delayed until 16:00"
		return item, true, nil
	}
	h.evaluate = func(ctx context.Context, work *feedAgentRun) error {
		// Both writes use the same clock value. Only the revision differs.
		h.service.deliver(ctx, h.cfg)
		work.staged = []feed.Item{trip, stagedFeedItem("Meeting")}
		return nil
	}
	h.service.evaluateOnce(context.Background(), nil)
	if current, ok := h.store.Get(saved.ID); !ok || current.Body != "Delayed until 16:00" || !current.Delivered() {
		t.Fatalf("evaluation overwrote the refreshed reminder: %+v", current)
	}
	if items, _ := h.store.List(10, ""); len(items) != 2 {
		t.Fatalf("lost unrelated item: %+v", items)
	}
	if state := h.state(); !state.RecheckAt.Equal(h.clock.now().Add(feed.FollowUpDelay)) || state.Progress.Cursors["f"] != "" {
		t.Fatalf("stale material should be retried: %+v", state)
	}
}

func TestProactiveFeedKeepsAWakeUpWhileEvaluating(t *testing.T) {
	h := newFeedHarness(t)
	now := h.clock.now()
	h.service.evaluating = true
	h.service.reschedule()
	if got := h.system.lastSaved(); !got.Equal(now.Add(feed.FollowUpDelay)) || h.system.cancels != 0 {
		t.Fatalf("wake-up = %s cancels = %d, want one kept during the evaluation", got, h.system.cancels)
	}
	h.clock.add(time.Minute)
	h.service.reschedule()
	if len(h.system.saved) != 1 {
		t.Fatalf("wake-up saved %d times, want it left alone until it passes", len(h.system.saved))
	}
	h.clock.add(feed.FollowUpDelay)
	h.service.reschedule()
	if got := h.system.lastSaved(); !got.Equal(h.clock.now().Add(feed.FollowUpDelay)) {
		t.Fatalf("wake-up = %s, want a passed one moved ahead", got)
	}
}

func TestProactiveFeedCappedFullEvaluationStaysFull(t *testing.T) {
	h := newFeedHarness(t)
	var full []bool
	gather := h.service.gather
	h.service.gather = func(ctx context.Context, cfg Config, req feedCollectRequest) (*feedMaterial, error) {
		full = append(full, req.full)
		return gather(ctx, cfg, req)
	}
	h.evaluate = func(_ context.Context, work *feedAgentRun) error {
		work.capped = true
		return nil
	}
	h.service.evaluateOnce(context.Background(), nil)
	h.clock.add(feed.FollowUpDelay)
	h.service.evaluateOnce(context.Background(), nil)
	if len(full) != 2 || !full[1] {
		t.Fatalf("full evaluations = %v, want the follow-up to read the daily sources again", full)
	}
	if state := h.state(); !state.LastFullEvalAt.Equal(h.clock.now()) {
		t.Fatalf("state = %+v, want the full evaluation done after the follow-up", state)
	}
}

func TestProactiveFeedFrequencyLoweredDuringDeliveryDefersTheSend(t *testing.T) {
	h := newFeedHarness(t)
	now := h.clock.now()
	// Outside the medium gap, but today's only notification under low.
	h.saveState(feed.RunState{Delivery: feed.DeliveryLog{Recent: []time.Time{now.Add(-3 * time.Hour)}}})
	item := stagedFeedItem("Weather")
	item.RefreshBeforeNotify = true
	if _, err := h.store.Publish(item); err != nil {
		t.Fatal(err)
	}
	h.service.refresh = func(_ context.Context, item feed.Item, _ map[string]feedPhoneSnapshot, _ time.Time, _ *time.Location) (feed.Item, bool, error) {
		h.cfg.ProactiveFeed.NotificationFrequency = string(feed.FrequencyLow)
		return item, false, nil
	}
	h.service.deliver(context.Background(), h.cfg)
	items, _ := h.store.List(10, "")
	if want := time.Date(2026, 12, 22, feed.NextDayHour, 0, 0, 0, time.UTC); len(h.notifier.sent) != 0 || !items[0].NotifyAt.Equal(want) {
		t.Fatalf("sent = %d notify_at = %s, want it deferred to %s", len(h.notifier.sent), items[0].NotifyAt, want)
	}
}

func TestProactiveFeedClearLeavesTheWakeUpToTheLoop(t *testing.T) {
	h := newFeedHarness(t)
	h.service.reschedule()
	if err := h.service.Clear(); err != nil {
		t.Fatal(err)
	}
	// A cancel here could hit a wake-up the loop armed meanwhile.
	if h.system.cancels != 0 {
		t.Fatal("clear cancelled the wake-up outside the loop")
	}
	saved := len(h.system.saved)
	h.service.reschedule()
	if len(h.system.saved) != saved+1 {
		t.Fatal("the wake-up was not armed again after a clear")
	}
	if err := h.service.Clear(); err != nil {
		t.Fatal(err)
	}
	h.cfg.ProactiveFeed.Enabled = boolPtr(false)
	h.service.step()
	if h.system.cancels != 1 {
		t.Fatalf("cancels = %d, want a disabled feed to drop the wake-up", h.system.cancels)
	}
}

func TestClearAllMemoryClearsTheFeedAfterTheMemory(t *testing.T) {
	runtime, err := NewRuntime(Config{
		ConfigDir: ensureTestConfigDir(t, t.TempDir()), Model: ModelConfig{Provider: "fake"}, SkillsDirs: []string{},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer runtime.Close()
	memory := filepath.Join(runtime.memoryPlane.(*FilesystemMemoryPlane).memoryDir, "long_term")
	if err := os.MkdirAll(memory, 0o700); err != nil {
		t.Fatal(err)
	}
	store, err := feed.Open(t.TempDir(), time.Now)
	if err != nil {
		t.Fatal(err)
	}
	runtime.proactiveFeed = newProactiveFeedService(t.TempDir(), store)
	// An evaluation that read the memory before its removal is discarded only
	// when the feed is cleared afterwards.
	cleared := false
	store.OnChange(func() {
		cleared = true
		if _, err := os.Stat(memory); !errors.Is(err, os.ErrNotExist) {
			t.Error("the feed was cleared while the memory still existed")
		}
	})
	if err := runtime.ClearAllMemory(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !cleared {
		t.Fatal("the feed was not cleared")
	}
}

func TestProactiveFeedRegularDiscoverySources(t *testing.T) {
	for _, tc := range []struct {
		reasons []string
		open    bool
	}{
		{[]string{"conversation"}, true},
		{[]string{"calendar", "memory"}, true},
		{[]string{"calendar"}, false},
		{[]string{"location"}, false},
		{[]string{"health", "notification"}, false},
	} {
		t.Run(strings.Join(tc.reasons, "+"), func(t *testing.T) {
			h := newFeedHarness(t)
			h.saveState(feed.RunState{LastFullEvalAt: h.clock.now()})
			h.material = func() *feedMaterial {
				m := &feedMaterial{newReasons: tc.reasons}
				if slices.Contains(tc.reasons, "conversation") {
					m.Conversation = []feedConversationTurn{{Role: "user", Text: "I just got into jazz."}}
				}
				return m
			}
			h.evaluate = func(_ context.Context, work *feedAgentRun) error {
				if work.material.DiscoveryOpen != tc.open {
					t.Fatalf("discovery open = %t, want %t", work.material.DiscoveryOpen, tc.open)
				}
				prompt := feedInstructions(work.material)
				if strings.Contains(prompt, feedDiscoveryInstructions) || strings.Contains(prompt, feedRegularDiscoveryInstructions) != tc.open {
					t.Fatal("regular check used the wrong discovery instructions")
				}
				return nil
			}
			h.service.evaluateOnce(context.Background(), nil)
			if h.evals != 1 {
				t.Fatal("expected one regular check")
			}
		})
	}
}

func TestProactiveFeedDiscoveryQuotaAcrossFullReviews(t *testing.T) {
	h := newFeedHarness(t)
	var open []bool
	h.evaluate = func(_ context.Context, work *feedAgentRun) error {
		if work.trigger != feedTriggerDaily {
			t.Fatalf("expected a full review, got %s", work.trigger)
		}
		if strings.Contains(feedInstructions(work.material), feedDiscoveryInstructions) != work.material.DiscoveryOpen {
			t.Fatal("full review used the wrong discovery instructions")
		}
		open = append(open, work.material.DiscoveryOpen)
		if work.material.DiscoveryOpen {
			found := stagedFeedItem(work.now.String())
			found.Kind = feed.KindDiscovery
			work.staged = []feed.Item{found}
			work.capped = len(open) == 1
		}
		return nil
	}
	h.service.evaluateOnce(context.Background(), nil)
	items, _ := h.store.List(1, "")
	if _, err := h.service.Delete(items[0].ID); err != nil {
		t.Fatal(err)
	}
	h.clock.add(feed.FollowUpDelay)
	h.service.evaluateOnce(context.Background(), nil)
	// Force two more full reviews without waiting for the daily deadline.
	for range 2 {
		h.clock.add(time.Minute)
		state := h.state()
		state.LastFullEvalAt = time.Time{}
		h.saveState(state)
		h.service.evaluateOnce(context.Background(), nil)
	}
	h.clock.add(feed.FullInterval)
	h.service.evaluateOnce(context.Background(), nil)
	if want := []bool{true, true, true, false, true}; !slices.Equal(open, want) {
		t.Fatalf("discovery open = %v, want %v", open, want)
	}
}

func TestProactiveFeedDiscoveryQuotaRespondsToFeedback(t *testing.T) {
	h := newFeedHarness(t)
	var lastID string
	for _, topic := range []string{"live_music", "live_music", "exhibitions"} {
		item := stagedFeedItem(topic)
		item.DedupeKey, item.Kind, item.FeedbackTopic = "", feed.KindDiscovery, topic
		saved, err := h.store.Publish(item)
		if err != nil {
			t.Fatal(err)
		}
		lastID = saved.ID
		if _, err := h.service.SetFeedback(lastID, feed.Dislike); err != nil {
			t.Fatal(err)
		}
	}
	state := h.state()
	state.RecordDiscovery(h.clock.now(), time.UTC, true)
	h.saveState(state)
	var open []bool
	h.evaluate = func(_ context.Context, work *feedAgentRun) error {
		open = append(open, work.material.DiscoveryOpen)
		return nil
	}
	h.service.evaluateOnce(context.Background(), nil)
	if err := h.store.WithdrawFeedback(lastID); err != nil {
		t.Fatal(err)
	}
	state = h.state()
	state.LastFullEvalAt = time.Time{}
	h.saveState(state)
	h.service.evaluateOnce(context.Background(), nil)
	if !slices.Equal(open, []bool{false, true}) {
		t.Fatalf("discovery open before and after withdrawing dislike = %v", open)
	}
}

func TestProactiveFeedDiscoveryDoesNotUseUpTheFrequency(t *testing.T) {
	h := newFeedHarness(t)
	h.cfg.ProactiveFeed.NotificationFrequency = string(feed.FrequencyLow)
	discovery := stagedFeedItem("Exhibition")
	discovery.Kind = feed.KindDiscovery
	for _, item := range []feed.Item{discovery, stagedFeedItem("Meeting")} {
		if _, err := h.store.Publish(item); err != nil {
			t.Fatal(err)
		}
		h.service.deliver(context.Background(), h.cfg)
		h.clock.add(time.Minute)
	}
	if len(h.notifier.sent) != 2 || len(h.state().Delivery.Recent) != 1 {
		t.Fatalf("sent = %d counted = %d, want the reminder sent after the discovery and only it counted", len(h.notifier.sent), len(h.state().Delivery.Recent))
	}
	// The discovery itself still respects a limit that reminders used up.
	discovery.DedupeKey = "another"
	if _, err := h.store.Publish(discovery); err != nil {
		t.Fatal(err)
	}
	h.service.deliver(context.Background(), h.cfg)
	if len(h.notifier.sent) != 2 {
		t.Fatal("a discovery was sent over the daily limit")
	}
}

func TestProactiveFeedHoldsADiscoveryOutsideItsHours(t *testing.T) {
	h := newFeedHarness(t)
	discovery := stagedFeedItem("Exhibition")
	discovery.Kind = feed.KindDiscovery
	if _, err := h.store.Publish(discovery); err != nil {
		t.Fatal(err)
	}
	// It became due during the day, but the phone was away until 23:00.
	h.clock.add(13 * time.Hour)
	if _, err := h.store.Publish(stagedFeedItem("Meeting")); err != nil {
		t.Fatal(err)
	}
	h.service.deliver(context.Background(), h.cfg)
	if len(h.notifier.sent) != 1 || h.notifier.sent[0].Title != "Meeting" {
		t.Fatalf("sent = %+v, want only the reminder at night", h.notifier.sent)
	}
	next := h.store.NextNotifyAt(time.Time{})
	if want := time.Date(2026, 12, 22, 10, 0, 0, 0, time.UTC); !next.Equal(want) {
		t.Fatalf("discovery waits until %s, want %s", next, want)
	}
}

func TestProactiveFeedDiscoveryPassingItsHoursDuringDeliveryWaits(t *testing.T) {
	h := newFeedHarness(t)
	h.clock.add(10*time.Hour - time.Second) // 19:59:59
	discovery := stagedFeedItem("Exhibition")
	discovery.Kind, discovery.RefreshBeforeNotify = feed.KindDiscovery, true
	for _, item := range []feed.Item{discovery, stagedFeedItem("Meeting")} {
		if _, err := h.store.Publish(item); err != nil {
			t.Fatal(err)
		}
	}
	h.service.refresh = func(_ context.Context, item feed.Item, _ map[string]feedPhoneSnapshot, _ time.Time, _ *time.Location) (feed.Item, bool, error) {
		h.clock.add(2 * time.Second)
		return item, false, nil
	}
	h.service.deliver(context.Background(), h.cfg)
	if len(h.notifier.sent) != 1 || h.notifier.sent[0].Title != "Meeting" {
		t.Fatalf("sent = %+v, want only the reminder after 20:00", h.notifier.sent)
	}
}

func TestProactiveFeedDiscoveryDayAtCommit(t *testing.T) {
	slot := time.Date(2026, 12, 22, 10, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name    string
		expires time.Time
		notify  bool
	}{
		{"ends that evening", slot.Add(-13 * time.Hour), false},
		{"ends at the slot", slot, false},
		{"ends after the slot", slot.Add(time.Hour), true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newFeedHarness(t)
			h.clock.add(10*time.Hour - time.Minute) // 19:59
			prior := h.state()
			prior.RecordDiscovery(h.clock.now().Add(-time.Hour), time.UTC, true)
			h.saveState(prior)
			h.evaluate = func(_ context.Context, work *feedAgentRun) error {
				found := stagedFeedItem("Concert")
				found.Kind, found.ExpiresAt = feed.KindDiscovery, &tc.expires
				work.staged = []feed.Item{found}
				h.clock.add(2 * time.Minute)
				return nil
			}
			h.service.evaluateOnce(context.Background(), nil)
			state := h.state()
			items, _ := h.store.List(1, "")
			if len(items) != 1 || !state.RecheckAt.IsZero() {
				t.Fatalf("live discovery should publish without retry: items=%v recheck=%s", items, state.RecheckAt)
			}
			left, notify := state.DiscoveryQuota(h.clock.now(), time.UTC, false)
			next := h.store.NextNotifyAt(time.Time{})
			if left != 2 {
				t.Fatalf("remaining discoveries = %d, want 2", left)
			}
			if tc.notify {
				if !next.Equal(slot) || notify != 0 {
					t.Fatalf("expected a reservation at %s: next=%s remaining=%d", slot, next, notify)
				}
			} else if n := items[0].Notification; !next.IsZero() || notify != 1 || n.Status != feed.NotifySkipped || n.Reason == "" {
				t.Fatalf("expected a skipped notification with no reservation: %+v next=%s remaining=%d", n, next, notify)
			}
		})
	}
}

func TestProactiveFeedDiscoveryNotificationQuota(t *testing.T) {
	h := newFeedHarness(t)
	h.clock.add(13*time.Hour + 50*time.Minute) // 23:50
	action := feedAgentAction{
		Kind: feed.KindDiscovery, FeedbackTopic: "exhibitions", Title: "Exhibition", Body: "City gallery",
		DedupeKey: "gallery", ExpiresAt: "2026-12-25T18:00:00Z",
		Sources: []feedSourceArg{{Type: feed.SourceWeb, Ref: "https://example.com/gallery"}},
	}
	h.evaluate = func(_ context.Context, work *feedAgentRun) error {
		work.pages.add(action.Sources[0].Ref)
		if got := work.publish(action); !strings.HasPrefix(got, "Staged") {
			t.Fatal(got)
		}
		return nil
	}
	h.service.evaluateOnce(context.Background(), nil)
	h.clock.add(20 * time.Minute) // 00:10, still the same notification day.
	action.DedupeKey, action.Title = "fair", "Art fair"
	// The second item only appears in the feed, so it can end before 10:00.
	action.ExpiresAt = "2026-12-22T09:00:00Z"
	h.service.evaluateOnce(context.Background(), nil)
	h.clock.add(time.Minute)
	action.Body = "Revised venue"
	action.ExpiresAt = "2026-12-22T18:00:00Z"
	h.service.evaluateOnce(context.Background(), nil)
	items, _ := h.store.List(10, "")
	if len(items) != 2 || items[0].Body != action.Body || items[0].Notification.Status != feed.NotifySkipped || items[0].Notification.Reason == "" {
		t.Fatalf("second discovery should stay in the feed without a notification: %+v", items)
	}
	if remaining, notify := h.state().DiscoveryQuota(h.clock.now(), time.UTC, false); remaining != 1 || notify != 0 {
		t.Fatalf("a correction consumed quota: remaining = (%d, %d)", remaining, notify)
	}
	h.clock.add(9*time.Hour + 49*time.Minute)
	h.service.deliver(context.Background(), h.cfg)
	if len(h.notifier.sent) != 1 || h.notifier.sent[0].Title != "Exhibition" {
		t.Fatalf("expected only the first discovery at 10:00, sent = %+v", h.notifier.sent)
	}
}

func TestProactiveFeedValidatesDiscoveriesOutsideThePrompt(t *testing.T) {
	h := newFeedHarness(t)
	item := stagedFeedItem("Exhibition")
	item.Kind = feed.KindDiscovery
	item.FeedbackTopic = "exhibitions"
	item.Sources = []feed.Source{{Type: feed.SourceWeb, Ref: "https://example.com/show"}}
	end := h.clock.now().Add(24 * time.Hour)
	item.ExpiresAt = &end
	saved, err := h.store.Publish(item)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = h.service.SetFeedback(saved.ID, feed.Like); err != nil {
		t.Fatal(err)
	}
	for range feedListLimit {
		h.clock.add(time.Second)
		if _, err := h.store.Publish(stagedFeedItem(h.clock.now().String())); err != nil {
			t.Fatal(err)
		}
	}
	h.evaluate = func(_ context.Context, work *feedAgentRun) error {
		if slices.ContainsFunc(work.material.FeedItems, func(i feedItemSummary) bool { return i.DedupeKey == item.DedupeKey }) {
			t.Fatal("old discovery unexpectedly included in prompt")
		}
		if p := work.material.Preferences; p == nil || p.Discovery == nil || !slices.Equal(p.Discovery.Prefer, []string{"exhibitions"}) {
			t.Fatalf("dropped feedback outside prompt: %+v", p)
		}
		work.publish(feedAgentAction{FeedbackTopic: "exhibitions", Title: item.Title, Body: item.Body, DedupeKey: item.DedupeKey, Sources: []feedSourceArg{{Type: feed.SourceMemory}}})
		if len(work.staged) != 0 {
			t.Fatal("old discovery lost its required web citation and end time")
		}
		return nil
	}
	h.service.evaluateOnce(context.Background(), nil)
}

func TestProactiveFeedDiscoveryShownInAnOpenedAppAfterItsHours(t *testing.T) {
	h := newFeedHarness(t)
	h.clock.add(10*time.Hour - time.Second) // 19:59:59
	discovery := stagedFeedItem("Exhibition")
	discovery.Kind, discovery.RefreshBeforeNotify = feed.KindDiscovery, true
	if _, err := h.store.Publish(discovery); err != nil {
		t.Fatal(err)
	}
	h.service.refresh = func(_ context.Context, item feed.Item, _ map[string]feedPhoneSnapshot, _ time.Time, _ *time.Location) (feed.Item, bool, error) {
		h.clock.add(2 * time.Second)
		h.notifier.mu.Lock()
		h.notifier.status = PhoneBridgeStatus{Connected: true, AppState: "active"}
		h.notifier.mu.Unlock()
		return item, false, nil
	}
	h.service.deliver(context.Background(), h.cfg)
	if items, _ := h.store.List(1, ""); len(h.notifier.sent) != 0 || items[0].Notification.Status != feed.NotifyInApp {
		t.Fatalf("sent = %d notification = %+v, want it shown in the App", len(h.notifier.sent), items[0].Notification)
	}
}

func TestProactiveFeedDoesNotSendWithdrawnPhoneData(t *testing.T) {
	for _, during := range []bool{false, true} {
		h := newFeedHarness(t)
		withdrawn := !during
		h.service.sharing = func(_ Config, item feed.Item) feedSharing {
			if withdrawn && item.HasSource(feed.SourceHealth) {
				return feedWithdrawn
			}
			return feedShared
		}
		health := stagedFeedItem("Sleep")
		health.Sources, health.RefreshBeforeNotify = []feed.Source{{Type: feed.SourceHealth}}, true
		for _, item := range []feed.Item{health, stagedFeedItem("Meeting")} {
			if _, err := h.store.Publish(item); err != nil {
				t.Fatal(err)
			}
		}
		h.service.refresh = func(_ context.Context, item feed.Item, _ map[string]feedPhoneSnapshot, _ time.Time, _ *time.Location) (feed.Item, bool, error) {
			withdrawn = true
			return item, false, nil
		}
		h.service.deliver(context.Background(), h.cfg)
		if len(h.notifier.sent) != 1 || h.notifier.sent[0].Title != "Meeting" {
			t.Fatalf("withdrawn during delivery = %t: sent = %+v, want only the meeting", during, h.notifier.sent)
		}
		items, _ := h.store.List(10, "")
		for _, item := range items {
			if item.Title == "Sleep" && item.Notification.Status != feed.NotifySkipped {
				t.Fatalf("notification = %+v, want it skipped", item.Notification)
			}
		}
	}
}

func TestProactiveFeedHoldsPhoneDataUntilTheAppReports(t *testing.T) {
	h := newFeedHarness(t)
	now := h.clock.now()
	h.saveState(feed.RunState{LastTickAt: now, LastFullEvalAt: now})
	reported := false
	h.service.sharing = func(_ Config, item feed.Item) feedSharing {
		if !reported && item.HasSource(feed.SourceHealth) {
			return feedSharingUnknown
		}
		return feedShared
	}
	refreshes := 0
	h.service.refresh = func(_ context.Context, item feed.Item, _ map[string]feedPhoneSnapshot, _ time.Time, _ *time.Location) (feed.Item, bool, error) {
		refreshes++
		return item, false, nil
	}
	health := stagedFeedItem("Sleep")
	health.Sources, health.RefreshBeforeNotify = []feed.Source{{Type: feed.SourceHealth}}, true
	for _, item := range []feed.Item{health, stagedFeedItem("Meeting")} {
		if _, err := h.store.Publish(item); err != nil {
			t.Fatal(err)
		}
	}
	h.service.deliver(context.Background(), h.cfg)
	if len(h.notifier.sent) != 1 || h.notifier.sent[0].Title != "Meeting" || refreshes != 0 {
		t.Fatalf("sent = %+v refreshes = %d, want only the meeting", h.notifier.sent, refreshes)
	}
	// The overdue item waits for the App, not for a wake-up in a second.
	h.service.reschedule()
	if got := h.system.lastSaved(); !got.Equal(now.Add(feed.TickInterval)) {
		t.Fatalf("wake-up = %s, want the next tick", got)
	}
	reported = true
	h.clock.add(3 * time.Hour)
	h.service.deliver(context.Background(), h.cfg)
	if len(h.notifier.sent) != 2 {
		t.Fatalf("sent = %+v, want the held item after the report", h.notifier.sent)
	}
}

func TestProactiveFeedCancelledCollectionIsNotASkippedTick(t *testing.T) {
	h := newFeedHarness(t)
	now := h.clock.now()
	last := now.Add(-5 * time.Hour)
	h.saveState(feed.RunState{LastTickAt: last, LastFullEvalAt: now.Add(-time.Hour)})
	ctx, cancel := context.WithCancel(context.Background())
	// A phone read cut short leaves its source out without an error.
	h.material = func() *feedMaterial {
		cancel()
		return &feedMaterial{}
	}
	h.service.evaluateOnce(ctx, nil)
	if state := h.state(); !state.LastTickAt.Equal(last) {
		t.Fatalf("last tick = %s, want it left at %s", state.LastTickAt, last)
	}
}

// deliveryState is what decides whether a due item may notify.
type deliveryState struct {
	sharing    feedSharing
	foreground bool
	disabled   bool
	hour       int
}

// TestProactiveFeedDeliveryStates runs every combination of the state before
// and after the refresh, for a reminder and a discovery that are due together
// with another reminder.
func TestProactiveFeedDeliveryStates(t *testing.T) {
	var states []deliveryState
	for _, sharing := range []feedSharing{feedShared, feedWithdrawn, feedSharingUnknown} {
		for _, foreground := range []bool{false, true} {
			for _, disabled := range []bool{false, true} {
				for _, hour := range []int{15, 21} {
					states = append(states, deliveryState{sharing, foreground, disabled, hour})
				}
			}
		}
	}
	// decide is the status one check gives, or empty to go on.
	decide := func(s deliveryState, kind string) string {
		switch {
		case s.disabled:
			return feed.NotifyPending
		case s.foreground:
			return feed.NotifyInApp
		case s.sharing == feedWithdrawn:
			return feed.NotifySkipped
		case s.sharing == feedSharingUnknown, kind == feed.KindDiscovery && s.hour == 21:
			return feed.NotifyPending
		}
		return ""
	}
	for _, kind := range []string{"", feed.KindDiscovery} {
		for _, before := range states {
			// A disabled feed does not deliver at all; time only goes forward.
			if before.disabled {
				continue
			}
			for _, after := range states {
				if after.hour < before.hour {
					continue
				}
				h := newFeedHarness(t)
				h.saveState(feed.RunState{LastTickAt: h.clock.now(), LastFullEvalAt: h.clock.now()})
				current := before
				apply := func(s deliveryState) {
					current = s
					h.clock.mu.Lock()
					h.clock.at = time.Date(2026, 12, 21, s.hour, 0, 0, 0, time.UTC)
					h.clock.mu.Unlock()
					h.cfg.ProactiveFeed.Enabled = boolPtr(!s.disabled)
					h.notifier.mu.Lock()
					h.notifier.status = PhoneBridgeStatus{}
					if s.foreground {
						h.notifier.status = PhoneBridgeStatus{Connected: true, AppState: "active"}
					}
					h.notifier.mu.Unlock()
				}
				subject, other := stagedFeedItem("Subject"), stagedFeedItem("Other")
				subject.Kind, subject.Sources = kind, []feed.Source{{Type: feed.SourceCalendar}}
				other.RefreshBeforeNotify = true
				for _, item := range []feed.Item{subject, other} {
					if _, err := h.store.Publish(item); err != nil {
						t.Fatal(err)
					}
				}
				h.service.sharing = func(_ Config, item feed.Item) feedSharing {
					if item.HasSource(feed.SourceCalendar) {
						return current.sharing
					}
					return feedShared
				}
				h.service.refresh = func(_ context.Context, item feed.Item, _ map[string]feedPhoneSnapshot, _ time.Time, _ *time.Location) (feed.Item, bool, error) {
					apply(after)
					return item, false, nil
				}
				apply(before)
				h.service.deliver(context.Background(), h.cfg)

				want := decide(before, kind)
				if want == "" {
					want = decide(after, kind)
				}
				if want == "" {
					want = feed.NotifySent
				}
				items, _ := h.store.List(10, "")
				got := ""
				for _, item := range items {
					if item.Title == "Subject" {
						got = item.Notification.Status
					}
				}
				if got != want {
					t.Errorf("kind %q, %+v then %+v: %s, want %s", kind, before, after, got, want)
				}
				if current.disabled {
					continue
				}
				// An item left pending must not wake the board at once.
				h.service.reschedule()
				if at := h.system.lastSaved(); got == feed.NotifyPending && at.Before(h.clock.now().Add(time.Minute)) && !at.Equal(h.state().NextEvalAt(h.clock.now())) {
					t.Errorf("kind %q, %+v then %+v: wakes at %s", kind, before, after, at)
				}
			}
		}
	}
}

func TestProactiveFeedWithdrawalDuringTheChecksIsNotSent(t *testing.T) {
	h := newFeedHarness(t)
	answers := []feedSharing{feedShared, feedShared, feedSharingUnknown, feedWithdrawn}
	h.service.sharing = func(Config, feed.Item) feedSharing {
		answer := answers[0]
		if len(answers) > 1 {
			answers = answers[1:]
		}
		return answer
	}
	if _, err := h.store.Publish(stagedFeedItem("Sleep")); err != nil {
		t.Fatal(err)
	}
	h.service.deliver(context.Background(), h.cfg)
	if len(h.notifier.sent) != 0 {
		t.Fatalf("sent = %+v although the App reported the withdrawal", h.notifier.sent)
	}
}

func TestProactiveFeedHeldItemDoesNotKeepWakingTheBoard(t *testing.T) {
	h := newFeedHarness(t)
	now := h.clock.now()
	h.saveState(feed.RunState{LastTickAt: now, LastFullEvalAt: now, Delivery: feed.DeliveryLog{Recent: []time.Time{now.Add(-3 * time.Hour)}}})
	sharing := feedShared
	h.service.sharing = func(_ Config, item feed.Item) feedSharing {
		if item.HasSource(feed.SourceHealth) {
			return sharing
		}
		return feedShared
	}
	health, meeting := stagedFeedItem("Sleep"), stagedFeedItem("Meeting")
	health.Sources, meeting.RefreshBeforeNotify = []feed.Source{{Type: feed.SourceHealth}}, true
	for _, item := range []feed.Item{health, meeting} {
		if _, err := h.store.Publish(item); err != nil {
			t.Fatal(err)
		}
	}
	// The phone reconnects and the frequency is lowered during the refresh.
	h.service.refresh = func(_ context.Context, item feed.Item, _ map[string]feedPhoneSnapshot, _ time.Time, _ *time.Location) (feed.Item, bool, error) {
		sharing = feedSharingUnknown
		h.cfg.ProactiveFeed.NotificationFrequency = string(feed.FrequencyLow)
		return item, false, nil
	}
	h.service.deliver(context.Background(), h.cfg)
	h.service.reschedule()
	if got := h.system.lastSaved(); len(h.notifier.sent) != 0 || !got.Equal(now.Add(feed.TickInterval)) {
		t.Fatalf("sent = %d wake-up = %s, want none before the next tick", len(h.notifier.sent), got)
	}
}

func TestProactiveFeedSkipsStalePendingNotificationOnReconnect(t *testing.T) {
	for _, foreground := range []bool{false, true} {
		h := newFeedHarness(t)
		if foreground {
			h.notifier.status = PhoneBridgeStatus{Connected: true, AppState: "active"}
		}
		h.notifier.available = false
		saved, err := h.store.Publish(stagedFeedItem("Old meeting"))
		if err != nil {
			t.Fatal(err)
		}
		// Phone stayed unreachable past PendingNotificationTTL (e.g. 3 days).
		h.clock.add(72 * time.Hour)
		h.notifier.available = true
		h.service.deliver(context.Background(), h.cfg)
		if len(h.notifier.sent) != 0 {
			t.Fatalf("foreground=%t: sent stale notification %+v", foreground, h.notifier.sent)
		}
		if len(h.state().Delivery.Recent) != 0 {
			t.Fatalf("foreground=%t: stale item consumed delivery quota", foreground)
		}
		got, ok := h.store.Get(saved.ID)
		if !ok || got.Notification.Status != feed.NotifySkipped {
			t.Fatalf("foreground=%t: item = %+v (%t), want skipped", foreground, got.Notification, ok)
		}
	}
}

func TestProactiveFeedCommitsStagedRemovalAndRespectsConcurrentRefresh(t *testing.T) {
	h := newFeedHarness(t)
	now := h.clock.now()
	h.saveState(feed.RunState{LastTickAt: now.Add(-5 * time.Hour), LastFullEvalAt: now.Add(-time.Hour)})
	oldItem, err := h.store.Publish(stagedFeedItem("Outdated meeting"))
	if err != nil {
		t.Fatal(err)
	}
	h.evaluate = func(_ context.Context, work *feedAgentRun) error {
		if got := work.remove(feedAgentAction{ID: oldItem.ID}); got != "Staged for removal." {
			t.Fatalf("remove = %s", got)
		}
		return nil
	}
	h.service.evaluateOnce(context.Background(), nil)
	if items, _ := h.store.List(10, ""); len(items) != 0 {
		t.Fatalf("items after removal = %+v", items)
	}
	if dismissed := h.store.Dismissed(); len(dismissed) != 0 {
		t.Fatalf("evaluator removal recorded dismissal %+v", dismissed)
	}

	// If a concurrent refresh revises an item before commitEvaluation runs,
	// removal fails with ErrChanged, keeps the refreshed item, and retries.
	trip := stagedFeedItem("Flight")
	trip.RefreshBeforeNotify = true
	saved, err := h.store.Publish(trip)
	if err != nil {
		t.Fatal(err)
	}
	h.service.refresh = func(_ context.Context, item feed.Item, _ map[string]feedPhoneSnapshot, _ time.Time, _ *time.Location) (feed.Item, bool, error) {
		item.Body = "Delayed until 16:00"
		return item, true, nil
	}
	h.clock.add(feed.TickInterval)
	h.evaluate = func(ctx context.Context, work *feedAgentRun) error {
		h.service.deliver(ctx, h.cfg)
		work.removed = []string{saved.ID}
		return nil
	}
	h.service.evaluateOnce(context.Background(), nil)
	if current, ok := h.store.Get(saved.ID); !ok || current.Body != "Delayed until 16:00" {
		t.Fatalf("concurrently refreshed item was removed or overwritten: %+v (%t)", current, ok)
	}
	if state := h.state(); !state.RecheckAt.Equal(h.clock.now().Add(feed.FollowUpDelay)) {
		t.Fatalf("state = %+v, want retry after concurrent refresh", state)
	}
}

func TestProactiveFeedAppliesRemovalsBeforePublishingAtCapacity(t *testing.T) {
	h := newFeedHarness(t)
	var oldestID, removeID string
	for i := range feed.MaxItems {
		h.clock.add(time.Second)
		saved, err := h.store.Publish(stagedFeedItem(h.clock.now().String()))
		if err != nil {
			t.Fatal(err)
		}
		if i == 0 {
			oldestID = saved.ID
		}
		if i == 1 {
			removeID = saved.ID
		}
	}
	h.clock.add(feed.TickInterval)
	h.evaluate = func(_ context.Context, work *feedAgentRun) error {
		if got := work.remove(feedAgentAction{ID: removeID}); got != "Staged for removal." {
			t.Fatalf("remove = %s", got)
		}
		work.staged = []feed.Item{stagedFeedItem("Replacement")}
		return nil
	}
	h.service.evaluateOnce(context.Background(), nil)
	items, _ := h.store.List(feed.MaxItems+10, "")
	if len(items) != feed.MaxItems {
		t.Fatalf("items = %d, want %d", len(items), feed.MaxItems)
	}
	if _, ok := h.store.Get(oldestID); !ok {
		t.Fatal("oldest unrelated item was evicted before staged removal freed a slot")
	}
	if _, ok := h.store.Get(removeID); ok {
		t.Fatal("removed item still present")
	}
}

func TestProactiveFeedFeedbackDuringDiscoveryDelivery(t *testing.T) {
	for _, first := range []string{"feedback", "dispatch"} {
		t.Run(first, func(t *testing.T) {
			h := newFeedHarness(t)
			it := stagedFeedItem("Festival")
			it.Kind, it.FeedbackTopic = feed.KindDiscovery, "live_music"
			it.RefreshBeforeNotify = first == "feedback"
			saved, err := h.store.Publish(it)
			if err != nil {
				t.Fatal(err)
			}
			done := make(chan error, 1)
			dislike := func() { _, err := h.service.SetFeedback(saved.ID, feed.Dislike); done <- err }
			h.service.refresh = func(_ context.Context, it feed.Item, _ map[string]feedPhoneSnapshot, _ time.Time, _ *time.Location) (feed.Item, bool, error) {
				dislike()
				return it, false, nil
			}
			if first == "dispatch" {
				h.notifier.onSend = func() { go dislike() }
			}
			h.service.deliver(context.Background(), h.cfg)
			select {
			case err := <-done:
				if err != nil {
					t.Fatal(err)
				}
			case <-time.After(2 * time.Second):
				t.Fatal("feedback did not complete")
			}
			got, _ := h.store.Get(saved.ID)
			if first == "feedback" && (len(h.notifier.sent) != 0 || got.Notification.Status != feed.NotifySkipped) {
				t.Fatalf("sent disliked discovery: %+v", got)
			}
			if first == "dispatch" && (len(h.notifier.sent) != 1 || got.Notification.Status != feed.NotifySent) {
				t.Fatalf("lost completed delivery: %+v", got)
			}
		})
	}
}

func TestProactiveFeedFeedbackVisibility(t *testing.T) {
	h := newFeedHarness(t)
	it := stagedFeedItem("Calendar")
	it.FeedbackTopic = "schedule_assist"
	it.Sources = []feed.Source{{Type: feed.SourceCalendar}}
	saved, err := h.store.Publish(it)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = h.service.SetFeedback(saved.ID, feed.Like); err != nil {
		t.Fatal(err)
	}
	facts := CompanionFacts{Known: true, Current: true, ConnectedApps: []string{"calendar"}}
	h.service.phoneFacts = func() CompanionFacts { return facts }
	h.saveState(feed.RunState{LastTickAt: h.clock.now().Add(-5 * time.Hour), LastFullEvalAt: h.clock.now().Add(-time.Hour)})
	h.material = func() *feedMaterial { return &feedMaterial{} }
	h.service.evaluateOnce(context.Background(), nil)
	if h.evals != 0 {
		t.Fatal("feedback alone caused an evaluation")
	}
	h.material = func() *feedMaterial { return &feedMaterial{newReasons: []string{"conversation"}} }
	for _, tc := range []struct{ current, enabled, connected, visible bool }{
		{true, true, true, true}, {false, true, true, false}, {true, false, true, false}, {true, true, false, false}, {true, true, true, true},
	} {
		facts.Current = tc.current
		facts.ConnectedApps = nil
		if tc.connected {
			facts.ConnectedApps = []string{"calendar"}
		}
		h.cfg.ProactiveFeed.Sources.Calendar = boolPtr(tc.enabled)
		h.clock.add(feed.TickInterval)
		h.evaluate = func(_ context.Context, work *feedAgentRun) error {
			m := work.material
			if len(m.FeedItems) != 1 || (m.FeedItems[0].Feedback == feed.Like) != tc.visible || (m.Preferences != nil) != tc.visible {
				t.Fatalf("permissions %+v: items=%+v preferences=%+v", tc, m.FeedItems, m.Preferences)
			}
			return nil
		}
		h.service.evaluateOnce(context.Background(), nil)
	}
	if h.evals != 5 {
		t.Fatalf("evaluations = %d", h.evals)
	}
}
