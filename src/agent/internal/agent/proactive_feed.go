package agent

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"time"

	"aico-agent/internal/agent/agentpath"
	"aico-agent/internal/feed"
	"aico-agent/internal/routines"

	"github.com/google/uuid"
)

const (
	// proactiveFeedOwner owns the hidden routine that wakes the board for
	// the next evaluation or notification.
	proactiveFeedOwner = "feed"
	// feedTimerCap bounds the in-process timer so a wall-clock jump, such as
	// after a suspend, is noticed without waiting for a stale deadline.
	feedTimerCap = 5 * time.Minute
	// feedMaxFailures is how many definitive failures on the same material
	// are tolerated before the material is dropped.
	feedMaxFailures = 3
	// feedRouteWait is how long a notification after a wake-up, or an
	// evaluation that reads phone data, waits for the phone while Wi-Fi and
	// the App reconnect.
	feedRouteWait     = 60 * time.Second
	feedRoutePoll     = 5 * time.Second
	feedRefreshBudget = 2 * time.Minute
	// feedRefreshNetworkWait is how long a refresh retries an outage before
	// the original content is sent.
	feedRefreshNetworkWait  = 60 * time.Second
	feedRefreshRetryBackoff = 10 * time.Second
)

// Evaluation triggers recorded on items.
const (
	feedTriggerScheduled = "scheduled"
	feedTriggerRecheck   = "recheck"
	feedTriggerDaily     = "daily"
)

// feedSystemScheduler arms the hidden routine that wakes the board.
type feedSystemScheduler interface {
	HandleSystem(owner string, fn func(routines.Routine))
	SaveSystem(ctx context.Context, owner string, runAt time.Time) (routines.Routine, error)
	CancelSystem(ctx context.Context, owner string) error
}

// proactiveFeedService evaluates material on a schedule, publishes feed items
// and sends their notifications.
type proactiveFeedService struct {
	dir    string
	store  *feed.Store
	config func() Config
	now    func() time.Time
	logger *Logger
	gate   *foregroundGate
	// gather collects one evaluation's material; phoneFor re-reads the
	// phone data an item cites before its notification.
	gather   func(context.Context, Config, feedCollectRequest) (*feedMaterial, error)
	phoneFor func(context.Context, Config, feed.Item, time.Time, *time.Location) map[string]feedPhoneSnapshot
	// phoneWanted reports whether an evaluation would read phone data, so
	// it waits for the phone first.
	phoneWanted func(cfg Config, full bool) bool
	evaluate    func(context.Context, *feedAgentRun) error
	refresh     func(context.Context, feed.Item, map[string]feedPhoneSnapshot, time.Time, *time.Location) (feed.Item, bool, error)
	notifier    feedNotifier
	system      feedSystemScheduler
	routeWait   time.Duration
	routePoll   time.Duration

	// stateMu serializes run state updates. generation changes on a clear,
	// so an evaluation that started before it cannot commit after it.
	stateMu    sync.Mutex
	generation uint64

	// dispatchMu orders a notification dispatch with deletions, so an item
	// the user deleted or cleared is never sent afterwards.
	dispatchMu sync.Mutex

	mu           sync.Mutex
	timer        *time.Timer
	evaluating   bool
	evalCancel   context.CancelFunc
	routeBlocked bool
	mcuWake      bool
	systemAt     time.Time
	systemArmed  bool

	wake   chan struct{}
	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup
}

func newProactiveFeedService(dir string, store *feed.Store) *proactiveFeedService {
	ctx, cancel := context.WithCancel(context.Background())
	return &proactiveFeedService{
		dir: dir, store: store, now: time.Now,
		routeWait: feedRouteWait, routePoll: feedRoutePoll,
		wake: make(chan struct{}, 1), ctx: ctx, cancel: cancel,
		// A wake-up armed before a restart is unknown, so the first
		// reschedule or disarm reconciles it.
		systemArmed: true,
	}
}

func (s *proactiveFeedService) start() {
	if s.system != nil {
		s.system.HandleSystem(proactiveFeedOwner, func(routines.Routine) {
			s.mu.Lock()
			s.mcuWake, s.systemAt, s.systemArmed = true, time.Time{}, false
			s.mu.Unlock()
			s.kick()
		})
	}
	if s.notifier != nil {
		s.notifier.OnAvailabilityChange(func() {
			s.mu.Lock()
			s.routeBlocked = false
			s.mu.Unlock()
			s.kick()
		})
	}
	s.wg.Add(1)
	go s.loop()
	s.kick()
}

func (s *proactiveFeedService) stop() {
	s.cancel()
	s.mu.Lock()
	if s.timer != nil {
		s.timer.Stop()
	}
	s.mu.Unlock()
	s.wg.Wait()
}

func (s *proactiveFeedService) kick() {
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

func (s *proactiveFeedService) loop() {
	defer s.wg.Done()
	for {
		select {
		case <-s.ctx.Done():
			return
		case <-s.wake:
		}
		s.step()
	}
}

// step does whatever is due by the wall clock, then arms the next wake-up.
func (s *proactiveFeedService) step() {
	cfg := s.config()
	if !cfg.ProactiveFeed.EnabledOrDefault() {
		s.disarm()
		return
	}
	if _, err := s.store.Prune(); err != nil {
		s.warn("prune: %v", err)
	}
	s.deliver(s.ctx, cfg)
	s.maybeEvaluate()
	s.reschedule()
}

// disarm stops evaluations and wake-ups while the feed is disabled. Items
// and their notification state are kept.
func (s *proactiveFeedService) disarm() {
	s.mu.Lock()
	if s.timer != nil {
		s.timer.Stop()
		s.timer = nil
	}
	if s.evalCancel != nil {
		s.evalCancel()
	}
	armed := s.systemArmed
	s.systemArmed, s.systemAt = false, time.Time{}
	s.mu.Unlock()
	if armed && s.system != nil {
		if err := s.system.CancelSystem(s.ctx, proactiveFeedOwner); err != nil {
			s.warn("cancel wake-up: %v", err)
		}
	}
}

func (s *proactiveFeedService) reschedule() {
	now := s.now()
	state := s.state()
	s.mu.Lock()
	var next time.Time
	if !s.evaluating {
		next = state.NextEvalAt(now)
	}
	// Without a phone route there is nothing to wake up for; items wait in
	// the feed.
	if s.notifier != nil && !s.routeBlocked {
		if at := s.store.NextNotifyAt(); !at.IsZero() && (next.IsZero() || at.Before(next)) {
			next = at
		}
	}
	delay := feedTimerCap
	if !next.IsZero() {
		delay = min(max(next.Sub(now), time.Second), feedTimerCap)
	}
	if s.timer != nil {
		s.timer.Stop()
	}
	s.timer = time.AfterFunc(delay, s.kick)
	arm := !next.IsZero() && (!s.systemArmed || !next.Equal(s.systemAt))
	disarm := next.IsZero() && s.systemArmed
	if arm {
		s.systemAt, s.systemArmed = next, true
	}
	if disarm {
		s.systemAt, s.systemArmed = time.Time{}, false
	}
	s.mu.Unlock()
	if s.system == nil {
		return
	}
	if arm {
		if _, err := s.system.SaveSystem(s.ctx, proactiveFeedOwner, next); err != nil {
			s.warn("arm wake-up at %s: %v", next.Format(time.RFC3339), err)
			s.mu.Lock()
			s.systemArmed = false
			s.mu.Unlock()
		}
	}
	if disarm {
		if err := s.system.CancelSystem(s.ctx, proactiveFeedOwner); err != nil {
			s.warn("cancel wake-up: %v", err)
		}
	}
}

func (s *proactiveFeedService) maybeEvaluate() {
	now := s.now()
	state := s.state()
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.evaluating || now.Before(state.NextEvalAt(now)) {
		return
	}
	ctx, cancel := context.WithCancel(s.ctx)
	s.evaluating, s.evalCancel = true, cancel
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		defer cancel()
		s.runEvaluation(ctx)
		s.mu.Lock()
		s.evaluating, s.evalCancel = false, nil
		s.mu.Unlock()
		s.kick()
	}()
}

// runEvaluation waits until no foreground work is active. Foreground work
// that begins during the evaluation cancels it; it then waits and starts
// again, without counting a failure.
func (s *proactiveFeedService) runEvaluation(ctx context.Context) {
	for {
		runCtx, release := ctx, func() {}
		if s.gate != nil {
			var err error
			runCtx, release, err = s.gate.background(ctx)
			if err != nil {
				return
			}
		}
		preempted := s.evaluateOnce(runCtx)
		release()
		if !preempted || ctx.Err() != nil {
			return
		}
		s.info("evaluation preempted by foreground work; waiting")
	}
}

// evaluateOnce reports whether foreground work preempted the evaluation.
func (s *proactiveFeedService) evaluateOnce(ctx context.Context) bool {
	generation, state := s.snapshot()
	now := s.now()
	cfg := s.config()
	full, recheck := state.FullEvalDue(now), state.RecheckDue(now)
	trigger := feedTriggerScheduled
	if recheck {
		trigger = feedTriggerRecheck
	}
	if full {
		trigger = feedTriggerDaily
	}
	if s.notifier != nil && s.phoneWanted != nil && s.phoneWanted(cfg, full) && !s.waitForRoute(ctx, true) {
		if foregroundPreempted(ctx) {
			return true
		}
		s.info("phone not reachable; evaluating without phone data")
	}
	material, err := s.gather(ctx, cfg, feedCollectRequest{
		now: now, full: full, trigger: trigger,
		cursors: state.Cursors, records: state.Records, signatures: state.Signatures,
	})
	if err != nil {
		if foregroundPreempted(ctx) {
			return true
		}
		if ctx.Err() == nil {
			s.warn("collect material: %v", err)
			s.update(generation, func(st *feed.RunState) {
				st.LastTickAt, st.RecheckAt = now, now.Add(feed.MinRecheck)
			})
		}
		return false
	}
	if !material.hasNew() && !recheck && !full {
		s.info("tick skipped: no new material")
		s.update(generation, func(st *feed.RunState) {
			commitFeedProgress(st, material)
			st.LastTickAt = now
		})
		return false
	}
	key := material.key()
	if state.FailedMaterial == key && state.Failures >= feedMaxFailures {
		s.warn("dropping material after %d failed evaluations", state.Failures)
		s.update(generation, func(st *feed.RunState) {
			commitFeedProgress(st, material)
			st.LastTickAt, st.Failures, st.FailedMaterial = now, 0, ""
			st.RecheckAt = time.Time{}
		})
		return false
	}
	existing, _ := s.store.List(feedListLimit, "")
	material.FeedItems = summarizeFeedItems(existing)
	material.Dismissed = summarizeDismissals(s.store.Dismissed())
	work := &feedAgentRun{now: now, runID: uuid.NewString(), trigger: trigger, material: material, existing: existing}
	s.info("evaluation started: trigger=%s new=%v", trigger, material.newReasons)
	if err := s.evaluate(ctx, work); err != nil {
		if foregroundPreempted(ctx) {
			return true
		}
		if ctx.Err() != nil {
			return false
		}
		definitive := memoryTaskFailedDefinitively(err)
		s.warn("evaluation failed (definitive=%t): %v", definitive, err)
		s.update(generation, func(st *feed.RunState) {
			st.LastTickAt = now
			if !definitive {
				st.RecheckAt = now.Add(feed.MinRecheck)
				return
			}
			// A due recheck is consumed, or it would retry at once; the next
			// regular tick tries the material again.
			st.RecheckAt = time.Time{}
			if st.FailedMaterial != key {
				st.FailedMaterial, st.Failures = key, 0
			}
			st.Failures++
		})
		return false
	}
	s.commitEvaluation(generation, now, full, material, work)
	return false
}

// commitEvaluation publishes the staged items and advances the progress, unless
// the feed was cleared meanwhile.
func (s *proactiveFeedService) commitEvaluation(generation uint64, now time.Time, full bool, material *feedMaterial, work *feedAgentRun) {
	// Publishing waits for a dispatch in progress, so its completion cannot
	// mark a newer version of an item as sent.
	s.dispatchMu.Lock()
	defer s.dispatchMu.Unlock()
	s.stateMu.Lock()
	defer s.stateMu.Unlock()
	if generation != s.generation {
		return
	}
	published, failed := 0, 0
	for _, item := range work.staged {
		item.Trigger, item.RunID = work.trigger, work.runID
		if _, err := s.store.Publish(item); err != nil {
			s.warn("publish %q: %v", item.Title, err)
			// The user deleted this matter; it stays dropped.
			if !errors.Is(err, feed.ErrDismissed) {
				failed++
			}
			continue
		}
		published++
	}
	state, err := feed.LoadState(s.dir)
	if err != nil {
		s.warn("load run state: %v", err)
	}
	if failed > 0 {
		// The material is evaluated again soon instead of being marked as
		// done. Items already stored update in place by their dedupe key.
		state.LastTickAt = now
		state.RecheckAt = now.Add(feed.MinRecheck)
		if err := feed.SaveState(s.dir, state); err != nil {
			s.warn("save run state: %v", err)
		}
		s.warn("evaluation kept for retry: published=%d failed=%d", published, failed)
		return
	}
	key := material.key()
	if !work.followUp.IsZero() && state.CappedMaterial != key {
		// The cap rejected part of the work; the follow-up sees the same
		// material again, with the items stored so far in the feed.
		state.CappedMaterial = key
	} else {
		commitFeedProgress(&state, material)
		state.CappedMaterial = ""
	}
	state.LastTickAt, state.LastEvalAt = now, now
	if full {
		state.LastFullEvalAt = now
	}
	state.RecheckAt = work.nextRecheck()
	if material.truncated {
		// New records over the limit were left for a follow-up review.
		if followUp := now.Add(feed.MinRecheck); state.RecheckAt.IsZero() || followUp.Before(state.RecheckAt) {
			state.RecheckAt = followUp
		}
	}
	state.Failures, state.FailedMaterial = 0, ""
	if err := feed.SaveState(s.dir, state); err != nil {
		s.warn("save run state: %v", err)
	}
	s.info("evaluation finished: published=%d recheck=%s", published, formatOptionalTime(state.RecheckAt))
}

func commitFeedProgress(state *feed.RunState, material *feedMaterial) {
	state.Cursors, state.Records, state.Signatures = material.cursors, material.records, material.signatures
}

func formatOptionalTime(at time.Time) string {
	if at.IsZero() {
		return "none"
	}
	return at.Format(time.RFC3339)
}

func (s *proactiveFeedService) state() feed.RunState {
	_, state := s.snapshot()
	return state
}

func (s *proactiveFeedService) snapshot() (uint64, feed.RunState) {
	s.stateMu.Lock()
	defer s.stateMu.Unlock()
	state, err := feed.LoadState(s.dir)
	if err != nil {
		s.warn("load run state: %v", err)
	}
	return s.generation, state
}

// update applies fn to the saved run state unless the feed was cleared since
// generation was read.
func (s *proactiveFeedService) update(generation uint64, fn func(*feed.RunState)) {
	s.stateMu.Lock()
	defer s.stateMu.Unlock()
	if generation != s.generation {
		return
	}
	s.updateLocked(fn)
}

func (s *proactiveFeedService) updateLocked(fn func(*feed.RunState)) {
	state, err := feed.LoadState(s.dir)
	if err != nil {
		s.warn("load run state: %v", err)
	}
	fn(&state)
	if err := feed.SaveState(s.dir, state); err != nil {
		s.warn("save run state: %v", err)
	}
}

// Clear removes every item and the evaluation progress, cancels a running
// evaluation and the wake-up. The next regular check is a tick interval away.
func (s *proactiveFeedService) Clear(ctx context.Context) error {
	s.dispatchMu.Lock()
	s.stateMu.Lock()
	s.generation++
	err := s.store.Clear()
	if stateErr := feed.SaveState(s.dir, feed.RunState{LastTickAt: s.now()}); stateErr != nil && err == nil {
		err = stateErr
	}
	s.stateMu.Unlock()
	s.dispatchMu.Unlock()
	s.mu.Lock()
	if s.evalCancel != nil {
		s.evalCancel()
	}
	armed := s.systemArmed
	s.routeBlocked, s.systemArmed, s.systemAt = false, false, time.Time{}
	s.mu.Unlock()
	if armed && s.system != nil {
		if cancelErr := s.system.CancelSystem(ctx, proactiveFeedOwner); cancelErr != nil && err == nil {
			err = cancelErr
		}
	}
	s.kick()
	if err != nil {
		return fmt.Errorf("clear proactive feed: %w", err)
	}
	return nil
}

// ClearItems removes every item at the user's request. The evaluation
// progress is kept, so material already evaluated does not bring the cleared
// items back; an evaluation in flight is discarded.
func (s *proactiveFeedService) ClearItems() error {
	s.dispatchMu.Lock()
	s.stateMu.Lock()
	s.generation++
	err := s.store.DismissAll()
	s.stateMu.Unlock()
	s.dispatchMu.Unlock()
	s.mu.Lock()
	if s.evalCancel != nil {
		s.evalCancel()
	}
	s.routeBlocked = false
	s.mu.Unlock()
	s.kick()
	if err != nil {
		return fmt.Errorf("clear proactive feed: %w", err)
	}
	return nil
}

// Delete removes one item; a pending notification for it is dropped with it.
func (s *proactiveFeedService) Delete(id string) (bool, error) {
	s.dispatchMu.Lock()
	deleted, err := s.store.Delete(id)
	s.dispatchMu.Unlock()
	if deleted {
		s.kick()
	}
	return deleted, err
}

// Reconfigure applies a configuration change.
func (s *proactiveFeedService) Reconfigure() {
	s.kick()
}

// holdDispatch blocks notification dispatch until the returned release is
// called. A configuration write holds it, so a dispatch never checks the
// configuration and then sends after a disable was written.
func (s *proactiveFeedService) holdDispatch() (release func()) {
	s.dispatchMu.Lock()
	return s.dispatchMu.Unlock
}

func (s *proactiveFeedService) location(cfg Config) *time.Location {
	if loaded, _, err := loadConfiguredTimezone(cfg.TimezoneOrDefault()); err == nil && loaded != nil {
		return loaded
	}
	return time.Local
}

func (s *proactiveFeedService) info(format string, args ...any) {
	if s.logger != nil {
		s.logger.Info("[proactive-feed] "+format, args...)
	}
}

func (s *proactiveFeedService) warn(format string, args ...any) {
	if s.logger != nil {
		s.logger.Warn("[proactive-feed] "+format, args...)
	}
}

// deliver sends the notifications that are due, as one notification when
// several are due together, within the frequency the user chose.
func (s *proactiveFeedService) deliver(ctx context.Context, cfg Config) {
	if s.notifier == nil {
		return
	}
	s.mu.Lock()
	woke := s.mcuWake
	s.mcuWake = false
	s.mu.Unlock()
	due := s.store.DueNotifications()
	if len(due) == 0 {
		return
	}
	now := s.now()
	location := s.location(cfg)
	// The App shows the feed itself while the user is in it.
	if proactiveAppInForeground(s.notifier.Status()) {
		s.dispatchMu.Lock()
		defer s.dispatchMu.Unlock()
		if due = s.stillPending(due); len(due) > 0 {
			s.finishDelivery(feedItemIDs(due), feed.NotifyInApp, "", location)
		}
		return
	}
	slot := feed.NextNotificationSlot(cfg.ProactiveFeed.FrequencyOrDefault(), s.state().Delivery, now, location)
	if slot.After(now) {
		s.dispatchMu.Lock()
		defer s.dispatchMu.Unlock()
		s.deferNotifications(s.stillPending(due), slot)
		return
	}
	if !s.waitForRoute(ctx, woke) {
		s.mu.Lock()
		s.routeBlocked = true
		s.mu.Unlock()
		s.info("no notification route; %d item(s) stay pending", len(due))
		return
	}
	due = s.refreshBeforeNotify(ctx, cfg, due, location)
	// Deletions wait for a dispatch in progress, and a dispatch sends only
	// the items still pending once the route wait and refresh are over.
	s.dispatchMu.Lock()
	defer s.dispatchMu.Unlock()
	// A disable applied during the route wait or refresh stops the send.
	if !s.config().ProactiveFeed.EnabledOrDefault() {
		s.info("feed disabled before its notification; %d item(s) stay pending", len(due))
		return
	}
	due = s.stillPending(due)
	if len(due) == 0 {
		s.info("due items were deleted before their notification")
		return
	}
	ids := feedItemIDs(due)
	notification := composeFeedNotification(due, cfg.LocaleOrDefault())
	if err := s.notifier.Send(ctx, notification); err != nil {
		var appErr *bridgeAppError
		if errors.As(err, &appErr) {
			s.warn("notification rejected by the App: %v", err)
			if setErr := s.store.SetNotification(ids, feed.Notification{Status: feed.NotifyFailed, Reason: err.Error()}); setErr != nil {
				s.warn("record notification failure: %v", setErr)
			}
			return
		}
		s.warn("send notification: %v", err)
		s.mu.Lock()
		s.routeBlocked = true
		s.mu.Unlock()
		return
	}
	s.finishDelivery(ids, feed.NotifySent, "", location)
}

// stillPending keeps the current version of each item that is still in the
// feed, waiting for its notification, and due. An item postponed meanwhile
// waits for its new time.
func (s *proactiveFeedService) stillPending(items []feed.Item) []feed.Item {
	now := s.now()
	current := make([]feed.Item, 0, len(items))
	for _, item := range items {
		if stored, ok := s.store.Get(item.ID); ok && stored.Notification.Status == feed.NotifyPending && !stored.NotifyAt.After(now) {
			current = append(current, stored)
		}
	}
	return current
}

func (s *proactiveFeedService) finishDelivery(ids []string, status, reason string, location *time.Location) {
	at := s.now().UTC()
	if err := s.store.SetNotification(ids, feed.Notification{Status: status, At: &at, Reason: reason}); err != nil {
		s.warn("record notification: %v", err)
	}
	s.stateMu.Lock()
	s.updateLocked(func(st *feed.RunState) { st.Delivery = st.Delivery.Record(at, location) })
	s.stateMu.Unlock()
	s.info("delivered %d item(s) as %s", len(ids), status)
}

// deferNotifications moves due items to the next slot the frequency allows.
// An item that expires before that slot is not notified at all.
func (s *proactiveFeedService) deferNotifications(due []feed.Item, slot time.Time) {
	var later, skipped []string
	for _, item := range due {
		if item.ExpiresAt != nil && !slot.Before(*item.ExpiresAt) {
			skipped = append(skipped, item.ID)
			continue
		}
		later = append(later, item.ID)
	}
	if err := s.store.Defer(later, slot); err != nil {
		s.warn("defer notifications: %v", err)
	}
	if err := s.store.SetNotification(skipped, feed.Notification{Status: feed.NotifySkipped, Reason: "expires before the notification frequency allows another notification"}); err != nil {
		s.warn("skip notifications: %v", err)
	}
	if len(later) > 0 {
		s.info("deferred %d notification(s) to %s", len(later), slot.Format(time.RFC3339))
	}
}

// waitForRoute reports whether the phone is reachable. With wait it gives
// Wi-Fi and the App time to reconnect, as after a wake-up or a restart.
func (s *proactiveFeedService) waitForRoute(ctx context.Context, wait bool) bool {
	if s.notifier.RouteAvailable(ctx) {
		return true
	}
	if !wait {
		return false
	}
	deadline := time.NewTimer(s.routeWait)
	defer deadline.Stop()
	ticker := time.NewTicker(s.routePoll)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return false
		case <-deadline.C:
			return false
		case <-ticker.C:
			if s.notifier.RouteAvailable(ctx) {
				return true
			}
		}
	}
}

// refreshBeforeNotify re-checks the items that asked for it with current phone
// data. A refresh that cannot finish in time leaves the original content.
func (s *proactiveFeedService) refreshBeforeNotify(ctx context.Context, cfg Config, due []feed.Item, location *time.Location) []feed.Item {
	if s.refresh == nil || !slices.ContainsFunc(due, func(item feed.Item) bool { return item.RefreshBeforeNotify }) {
		return due
	}
	ctx, cancel := context.WithTimeout(ctx, feedRefreshBudget)
	defer cancel()
	refreshed := slices.Clone(due)
	for i, item := range refreshed {
		if !item.RefreshBeforeNotify {
			continue
		}
		now := s.now()
		var phone map[string]feedPhoneSnapshot
		if s.phoneFor != nil {
			phone = s.phoneFor(ctx, cfg, item, now, location)
		}
		started := now
		for {
			revised, changed, err := s.refresh(ctx, item, phone, now, location)
			if err == nil {
				if changed {
					if stored, reviseErr := s.store.Revise(item.ID, revised.Title, revised.Body); reviseErr != nil {
						s.warn("revise %s: %v", item.ID, reviseErr)
					} else {
						refreshed[i] = stored
					}
				}
				break
			}
			if ctx.Err() != nil || memoryTaskFailedDefinitively(err) || s.now().Sub(started) >= feedRefreshNetworkWait {
				s.warn("refresh %s failed; sending the original: %v", item.ID, err)
				break
			}
			select {
			case <-ctx.Done():
			case <-time.After(feedRefreshRetryBackoff):
			}
		}
	}
	return refreshed
}

// refreshPhone re-reads the calendar and location an item cites. Health is
// not re-read for a refresh.
func (c feedCollector) refreshPhone(ctx context.Context, item feed.Item, now time.Time, location *time.Location) map[string]feedPhoneSnapshot {
	if c.phone == nil {
		return nil
	}
	connected := c.phone.CompanionAppFacts().ConnectedApps
	ctx, cancel := context.WithTimeout(ctx, feedPhoneBudget)
	defer cancel()
	snapshots := map[string]feedPhoneSnapshot{}
	if item.HasSource(feed.SourceCalendar) && c.sources.CalendarOrDefault() && slices.Contains(connected, feedPhoneCalendar) {
		snapshots[feedPhoneCalendar], _, _ = readFeedCalendar(ctx, c.phone, now, location)
	}
	if item.HasSource(feed.SourceLocation) && c.sources.LocationOrDefault() && slices.Contains(connected, feedPhoneLocation) {
		snapshots[feedPhoneLocation], _, _ = readFeedLocation(ctx, c.phone)
	}
	if len(snapshots) == 0 {
		return nil
	}
	return snapshots
}

func feedItemIDs(items []feed.Item) []string {
	ids := make([]string, 0, len(items))
	for _, item := range items {
		ids = append(ids, item.ID)
	}
	return ids
}

// StartProactiveFeed starts the proactive feed. Call it after the routines
// manager is prepared so the feed can wake the board from sleep.
func (r *Runtime) StartProactiveFeed() error {
	if r == nil {
		return nil
	}
	r.proactiveFeedMu.Lock()
	defer r.proactiveFeedMu.Unlock()
	if r.proactiveFeed != nil {
		return nil
	}
	cfg := r.ConfigSnapshot()
	if cfg.ConfigDir == "" {
		return errors.New("proactive feed requires a configured runtime directory")
	}
	plane, ok := r.memoryPlane.(*FilesystemMemoryPlane)
	if !ok || plane.longTerm == nil {
		return errors.New("proactive feed requires the filesystem memory plane")
	}
	dir := filepath.Join(cfg.ConfigDir, "feed")
	store, err := feed.Open(dir, time.Now)
	if err != nil {
		return err
	}
	service := newProactiveFeedService(dir, store)
	service.config = r.ConfigSnapshot
	service.logger = r.logger
	service.gate = plane.Foreground()
	temporary := NewLongTermMemoryStore(filepath.Join(plane.memoryDir, "temporary"), WithLifecycleDir(filepath.Join(plane.memoryDir, "lifecycle")))
	collector := func(cfg Config) feedCollector {
		// Material comes from the conversation the user speaks in, as for
		// memory documents.
		folder := agentpath.ContextManagerSessionFolder(cfg.ConfigDir)
		if r.userController != nil || cfg.InputModeOrDefault() == "realtime" {
			folder = agentpath.UserContextManagerSessionFolder(cfg.ConfigDir)
		}
		collector := feedCollector{
			folders: []string{folder}, docs: r.memoryDocStore(),
			longTerm: plane.longTerm, temporary: temporary,
			sources: cfg.ProactiveFeed.Sources, location: service.location(cfg),
		}
		if r.phoneBridge != nil {
			collector.phone = bridgeFeedReader{bridge: r.phoneBridge}
		}
		return collector
	}
	service.gather = func(ctx context.Context, cfg Config, req feedCollectRequest) (*feedMaterial, error) {
		return collector(cfg).collect(ctx, req)
	}
	service.phoneFor = func(ctx context.Context, cfg Config, item feed.Item, now time.Time, location *time.Location) map[string]feedPhoneSnapshot {
		return collector(cfg).refreshPhone(ctx, item, now, location)
	}
	service.phoneWanted = func(cfg Config, full bool) bool {
		return collector(cfg).wantsPhone(full)
	}
	service.evaluate = r.runFeedEvaluation
	service.refresh = r.runFeedRefresh
	if r.phoneBridge != nil {
		service.notifier = bridgeFeedNotifier{bridge: r.phoneBridge}
	}
	if r.routines != nil {
		service.system = r.routines
	}
	store.OnChange(r.proactiveFeedChanged)
	r.proactiveFeed = service
	service.start()
	return nil
}

// ProactiveFeed returns the running feed, or nil before it starts.
func (r *Runtime) ProactiveFeed() *proactiveFeedService {
	if r == nil {
		return nil
	}
	r.proactiveFeedMu.Lock()
	defer r.proactiveFeedMu.Unlock()
	return r.proactiveFeed
}

// OnProactiveFeedChange registers a listener for any change of the feed.
func (r *Runtime) OnProactiveFeedChange(fn func()) {
	if r == nil || fn == nil {
		return
	}
	r.proactiveFeedMu.Lock()
	r.proactiveFeedListeners = append(r.proactiveFeedListeners, fn)
	r.proactiveFeedMu.Unlock()
}

func (r *Runtime) proactiveFeedChanged() {
	r.proactiveFeedMu.Lock()
	listeners := slices.Clone(r.proactiveFeedListeners)
	r.proactiveFeedMu.Unlock()
	for _, fn := range listeners {
		fn()
	}
}

func (r *Runtime) stopProactiveFeed() {
	if service := r.ProactiveFeed(); service != nil {
		service.stop()
	}
}

// clearProactiveFeed clears the feed with the history. Without a running feed
// it removes the files directly.
func (r *Runtime) clearProactiveFeed(ctx context.Context) error {
	if service := r.ProactiveFeed(); service != nil {
		return service.Clear(ctx)
	}
	cfg := r.ConfigSnapshot()
	if cfg.ConfigDir == "" {
		return nil
	}
	if err := os.RemoveAll(filepath.Join(cfg.ConfigDir, "feed")); err != nil {
		return fmt.Errorf("clear proactive feed: %w", err)
	}
	return nil
}
