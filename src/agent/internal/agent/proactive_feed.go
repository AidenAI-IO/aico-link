package agent

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"time"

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
	// A failed cancellation leaves the previous wake-up on disk.
	feedCancelRetry = 30 * time.Second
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
	// gather collects one evaluation's material; phoneFor re-reads the
	// phone data an item cites before its notification.
	gather   func(context.Context, Config, feedCollectRequest) (*feedMaterial, error)
	phoneFor func(context.Context, Config, feed.Item, time.Time, *time.Location) map[string]feedPhoneSnapshot
	// phoneWanted reports whether an evaluation would read phone data, so
	// it waits for the phone first.
	phoneWanted func(cfg Config, full bool) bool
	// phoneFacts supplies one sharing snapshot for an entire evaluation.
	phoneFacts func() CompanionFacts
	// sharing reports whether the user still shares the phone data an item
	// cites.
	sharing   func(Config, feed.Item) feedSharing
	evaluate  func(context.Context, *feedAgentRun) error
	refresh   func(context.Context, feed.Item, map[string]feedPhoneSnapshot, time.Time, *time.Location) (feed.Item, bool, error)
	notifier  feedNotifier
	system    feedSystemScheduler
	routeWait time.Duration
	routePoll time.Duration

	// stateMu serializes run state updates. A clear or a change to phone
	// access invalidates the generation of any evaluation in progress.
	stateMu    sync.Mutex
	generation uint64
	unsaved    *feed.RunState

	// dispatchMu orders a notification dispatch with deletions, so an item
	// the user deleted or cleared is never sent afterwards.
	dispatchMu sync.Mutex

	mu         sync.Mutex
	timer      *time.Timer
	evaluating bool
	evalCancel context.CancelFunc
	// manual is an evaluation requested from the debug page, started by the
	// next step.
	manual *feedManualRun
	// evalWakeAt is the wake-up kept while an evaluation runs or waits, in
	// case the board is suspended before it finishes.
	evalWakeAt time.Time
	// routeBlocked: the last notification found no working route. The due
	// items wait for the phone; only later ones still get a wake-up.
	routeBlocked bool
	mcuWake      bool
	systemAt     time.Time
	systemArmed  bool

	// debug keeps the latest runs for the debug page.
	debug *feedDebugLog

	wake   chan struct{}
	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup
}

func newProactiveFeedService(dir string, store *feed.Store) *proactiveFeedService {
	ctx, cancel := context.WithCancel(context.Background())
	s := &proactiveFeedService{
		dir: dir, store: store, now: time.Now,
		routeWait: feedRouteWait, routePoll: feedRoutePoll,
		wake: make(chan struct{}, 1), ctx: ctx, cancel: cancel,
		// A wake-up armed before a restart is unknown, so the first
		// reschedule or disarm reconciles it.
		systemArmed: true,
	}
	s.debug = &feedDebugLog{now: func() time.Time { return s.now() }}
	return s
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
			s.setRouteBlocked(false)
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
	s.manual = nil
	armed := s.systemArmed
	s.systemAt = time.Time{}
	s.mu.Unlock()
	if !armed || s.system == nil {
		return
	}
	err := s.system.CancelSystem(s.ctx, proactiveFeedOwner)
	s.mu.Lock()
	defer s.mu.Unlock()
	if err == nil {
		s.systemArmed = false
	} else if s.ctx.Err() == nil {
		s.warn("cancel wake-up: %v", err)
		s.timer = time.AfterFunc(feedCancelRetry, s.kick)
	}
}

func (s *proactiveFeedService) reschedule() {
	now := s.now()
	state := s.state()
	s.mu.Lock()
	next := state.NextEvalAt(now)
	if s.evaluating {
		if !s.evalWakeAt.After(now) {
			s.evalWakeAt = now.Add(feed.FollowUpDelay)
		}
		next = s.evalWakeAt
	}
	if s.notifier != nil {
		var after time.Time
		if s.routeBlocked {
			after = now
		}
		if at := s.store.NextNotifyAt(after); !at.IsZero() && at.Before(next) {
			next = at
		}
	}
	delay := min(max(next.Sub(now), time.Second), feedTimerCap)
	if s.timer != nil {
		s.timer.Stop()
	}
	s.timer = time.AfterFunc(delay, s.kick)
	arm := !s.systemArmed || !next.Equal(s.systemAt)
	s.systemAt, s.systemArmed = next, true
	s.mu.Unlock()
	if s.system == nil || !arm {
		return
	}
	if _, err := s.system.SaveSystem(s.ctx, proactiveFeedOwner, next); err != nil {
		s.warn("arm wake-up at %s: %v", next.Format(time.RFC3339), err)
		s.mu.Lock()
		// A previous deadline may still be armed. Reconcile on the next step.
		s.systemAt = time.Time{}
		s.mu.Unlock()
	}
}

func (s *proactiveFeedService) maybeEvaluate() {
	now := s.now()
	state := s.state()
	s.mu.Lock()
	defer s.mu.Unlock()
	manual := s.manual
	if s.evaluating || manual == nil && now.Before(state.NextEvalAt(now)) {
		return
	}
	s.manual = nil
	ctx, cancel := context.WithCancel(s.ctx)
	s.evaluating, s.evalCancel = true, cancel
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		defer cancel()
		s.runEvaluation(ctx, manual)
		s.mu.Lock()
		s.evaluating, s.evalCancel, s.evalWakeAt = false, nil, time.Time{}
		s.mu.Unlock()
		s.kick()
	}()
}

// evaluateOnce runs one scheduled evaluation independently of foreground work
// and live voice.
func (s *proactiveFeedService) evaluateOnce(ctx context.Context) {
	s.runEvaluation(ctx, nil)
}

// runEvaluation runs one evaluation, scheduled or requested from the debug
// page. A manual run calls the model even without new material. The outcome is
// recorded for the debug page.
func (s *proactiveFeedService) runEvaluation(ctx context.Context, manual *feedManualRun) (outcome, detail string) {
	generation, state := s.snapshot()
	now := s.now()
	cfg := s.config()
	full, recheck := state.FullEvalDue(now), state.RecheckDue(now)
	if manual.fullReview() && !full {
		// A retry or follow-up of this run must finish the full review.
		full = true
		s.update(generation, func(st *feed.RunState) { st.FullRequested = true })
	}
	trigger := feedTriggerScheduled
	if recheck {
		trigger = feedTriggerRecheck
	}
	if full {
		trigger = feedTriggerDaily
	}
	runID := uuid.NewString()
	trace := s.debug.start(feedDebugEvaluation, runID, func(run *feedDebugRun) {
		run.Trigger, run.Manual, run.Full = trigger, manual != nil, full
	})
	defer func() { trace.finish(outcome, detail) }()
	ctx = withFeedTrace(ctx, trace)
	if s.notifier != nil && s.phoneWanted != nil && s.phoneWanted(cfg, full) && !s.waitForPhoneData(ctx) {
		if ctx.Err() != nil {
			return feedOutcomeCancelled, ""
		}
		s.info("phone not reachable; evaluating without phone data")
	}
	// The user may have changed the source switches while the phone was away.
	cfg = s.config()
	if !cfg.ProactiveFeed.EnabledOrDefault() {
		return feedOutcomeDisabled, ""
	}
	if ctx.Err() != nil {
		return feedOutcomeCancelled, ""
	}
	material, err := s.gather(ctx, cfg, feedCollectRequest{
		now: now, full: full, trigger: trigger, previous: state.Progress,
	})
	// A phone read cut short leaves its source out without an error, so
	// material collected under a cancelled context is not used.
	if ctx.Err() != nil {
		return feedOutcomeCancelled, ""
	}
	if err != nil {
		s.warn("collect material: %v", err)
		s.update(generation, func(st *feed.RunState) {
			st.LastTickAt, st.RecheckAt = now, now.Add(feed.FollowUpDelay)
		})
		return feedOutcomeCollectFailed, err.Error()
	}
	trace.update(func(run *feedDebugRun) { run.NewReasons = slices.Clone(material.newReasons) })
	if !material.hasNew() && !recheck && !full && manual == nil {
		s.info("tick skipped: no new material")
		s.update(generation, func(st *feed.RunState) {
			st.Progress = material.progress
			st.LastTickAt = now
		})
		return feedOutcomeNoNewMaterial, ""
	}
	key := material.key()
	// A manual run is an explicit request to call the model, so only
	// scheduled runs give up on material that keeps failing.
	if manual == nil && state.FailedMaterial == key && state.Failures >= feedMaxFailures {
		s.warn("dropping material after %d failed evaluations", state.Failures)
		s.update(generation, func(st *feed.RunState) {
			st.Progress = material.progress
			st.LastTickAt, st.Failures, st.FailedMaterial = now, 0, ""
			st.RecheckAt = time.Time{}
		})
		return feedOutcomeMaterialDropped, fmt.Sprintf("dropped after %d failed evaluations", state.Failures)
	}
	// Updates must respect the kind and delivery history of every live key,
	// even when only the newest items fit in the model's input.
	snapshot := s.store.Snapshot()
	existing := snapshot.Items
	material.addFeedSnapshot(snapshot, s.feedbackSources(cfg))
	material.Dismissed = summarizeDismissals(s.store.Dismissed())
	location := s.location(cfg)
	remaining, notify := state.DiscoveryQuota(now, location, material.Preferences.FewerDiscoveries())
	material.DiscoveryOpen = remaining > 0 && (full || len(material.discoverySources()) > 0)
	material.skipDiscoveryNotification = notify == 0
	work := &feedAgentRun{now: now, location: location, runID: runID, trigger: trigger, material: material, existing: existing, trace: trace}
	trace.update(func(run *feedDebugRun) { run.DiscoveryOpen = material.DiscoveryOpen })
	trace.setMaterial(material)
	s.info("evaluation started: trigger=%s manual=%t new=%v", trigger, manual != nil, material.newReasons)
	if err := s.evaluate(ctx, work); err != nil {
		if ctx.Err() != nil {
			return feedOutcomeCancelled, ""
		}
		definitive := silentTaskFailedDefinitively(err)
		s.warn("evaluation failed (definitive=%t): %v", definitive, err)
		s.update(generation, func(st *feed.RunState) {
			st.LastTickAt = now
			if !definitive {
				st.RecheckAt = now.Add(feed.FollowUpDelay)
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
		return feedOutcomeFailed, fmt.Sprintf("definitive=%t: %v", definitive, err)
	}
	if ctx.Err() != nil {
		return feedOutcomeCancelled, ""
	}
	return s.commitEvaluation(generation, now, full, material, work)
}

// commitEvaluation publishes the staged items and advances the progress, unless
// the feed was cleared meanwhile. It returns the outcome for the debug page.
func (s *proactiveFeedService) commitEvaluation(generation uint64, now time.Time, full bool, material *feedMaterial, work *feedAgentRun) (outcome, detail string) {
	// Publishing waits for a dispatch in progress, so its completion cannot
	// mark a newer version of an item as sent.
	s.dispatchMu.Lock()
	defer s.dispatchMu.Unlock()
	s.stateMu.Lock()
	defer s.stateMu.Unlock()
	if generation != s.generation {
		return feedOutcomeDiscarded, "the feed was cleared or its phone sources changed during the evaluation"
	}
	published, removed, failed := 0, 0, 0
	state := s.loadStateLocked()
	var stored []string
	defer func() {
		work.trace.update(func(run *feedDebugRun) {
			run.Published, run.Removed, run.Failed, run.Capped = published, removed, failed, work.capped
			run.ItemIDs = stored
		})
	}()
	// Apply removals before publishing so freed slots are available before
	// PublishFrom enforces MaxItems capacity pruning.
	for _, id := range work.removed {
		base := work.existingByID(id)
		if base == nil {
			continue
		}
		ok, err := s.store.RemoveFrom(*base)
		if err != nil {
			s.warn("remove %s: %v", id, err)
			failed++
			continue
		}
		if ok {
			removed++
		}
	}
	// A review can cross the 20:00 cutoff. Charge the notification day at
	// publication while keeping the review start time for scheduling checks.
	publishedAt := s.now()
	for _, item := range work.staged {
		item.Trigger, item.RunID = work.trigger, work.runID
		// A refresh can finish after the evaluation took its snapshot. Keep
		// the newer content and retry the material against a fresh snapshot.
		base := work.existingItem(item.DedupeKey)
		newDiscovery := item.Kind == feed.KindDiscovery && base == nil
		if newDiscovery {
			remaining, notify := state.DiscoveryQuota(publishedAt, work.zone(), material.Preferences.FewerDiscoveries())
			if remaining == 0 {
				continue
			}
			if notify == 0 {
				item.Notification = feed.Notification{Status: feed.NotifySkipped, Reason: feed.SkipDiscoveryLimit}
			} else {
				item.NotifyAt = feed.DiscoveryTime(publishedAt, work.zone())
			}
		}
		saved, err := s.store.PublishFrom(item, base)
		if err != nil {
			s.warn("publish %q: %v", item.Title, err)
			// The user deleted this matter; it stays dropped.
			if !errors.Is(err, feed.ErrDismissed) {
				failed++
			}
			continue
		}
		published++
		stored = append(stored, saved.ID)
		if newDiscovery {
			state.RecordDiscovery(publishedAt, work.zone(), saved.Notification.Status == feed.NotifyPending)
		}
	}
	if failed > 0 {
		// The material is evaluated again soon instead of being marked as
		// done. Items already stored update in place by their dedupe key.
		state.LastTickAt = now
		state.RecheckAt = now.Add(feed.FollowUpDelay)
		s.saveStateLocked(state)
		s.warn("evaluation kept for retry: published=%d removed=%d failed=%d", published, removed, failed)
		return feedOutcomeRetry, fmt.Sprintf("%d item(s) failed to save", failed)
	}
	key := material.key()
	if work.capped && state.CappedMaterial != key {
		// The cap rejected part of the work; the follow-up sees the same
		// material again, with the items stored so far in the feed. A full
		// evaluation stays due, so the follow-up reads the daily sources too.
		state.CappedMaterial = key
	} else {
		state.Progress = material.progress
		state.CappedMaterial = ""
		if full {
			state.LastFullEvalAt, state.FullRequested = now, false
		}
	}
	state.LastTickAt, state.LastEvalAt = now, now
	state.RecheckAt = time.Time{}
	if state.CappedMaterial != "" || material.truncated {
		state.RecheckAt = now.Add(feed.FollowUpDelay)
	}
	state.Failures, state.FailedMaterial = 0, ""
	s.saveStateLocked(state)
	if removed > 0 {
		s.info("evaluation finished: published=%d removed=%d recheck=%s", published, removed, formatOptionalTime(state.RecheckAt))
	} else {
		s.info("evaluation finished: published=%d recheck=%s", published, formatOptionalTime(state.RecheckAt))
	}
	return feedOutcomeCommitted, ""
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
	return s.generation, s.loadStateLocked()
}

func (s *proactiveFeedService) loadStateLocked() feed.RunState {
	if s.unsaved != nil {
		return *s.unsaved
	}
	state, err := feed.LoadState(s.dir)
	if err != nil {
		s.warn("load run state: %v", err)
	}
	return state
}

// Keep the next deadline and progress in memory if the disk is full. Otherwise
// the wake-up at the end of the run would immediately repeat the same work.
func (s *proactiveFeedService) saveStateLocked(state feed.RunState) error {
	if err := feed.SaveState(s.dir, state); err != nil {
		s.unsaved = &state
		s.warn("save run state: %v", err)
		return err
	}
	s.unsaved = nil
	return nil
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
	state := s.loadStateLocked()
	fn(&state)
	s.saveStateLocked(state)
}

// Clear removes every item and the evaluation progress and cancels a running
// evaluation. The next regular check is a tick interval away, even for a
// manual run requested before. The debug history goes too: its material, tool
// calls and items came from the data being reset.
func (s *proactiveFeedService) Clear() error {
	err := s.replaceFeed(func() error {
		return errors.Join(s.store.Clear(), s.saveStateLocked(feed.RunState{LastTickAt: s.now()}))
	})
	s.debug.reset()
	s.mu.Lock()
	s.manual = nil
	// Only the loop changes the wake-up: a cancel here could hit one it just
	// armed. Forgetting the time makes its next step replace the wake-up, or
	// cancel it when the feed is disabled.
	s.systemAt = time.Time{}
	s.mu.Unlock()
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
	err := s.replaceFeed(s.store.DismissAll)
	s.kick()
	if err != nil {
		return fmt.Errorf("clear proactive feed: %w", err)
	}
	return nil
}

// replaceFeed applies a change to the whole feed while no notification is
// being sent, and discards an evaluation in flight.
func (s *proactiveFeedService) replaceFeed(change func() error) error {
	s.dispatchMu.Lock()
	s.stateMu.Lock()
	s.generation++
	err := change()
	s.stateMu.Unlock()
	s.dispatchMu.Unlock()
	s.mu.Lock()
	if s.evalCancel != nil {
		s.evalCancel()
	}
	s.routeBlocked = false
	s.mu.Unlock()
	return err
}

// SetFeedback serializes a discovery skip with the last pending check and
// dispatch. An already completed delivery keeps its actual outcome.
func (s *proactiveFeedService) SetFeedback(id, value string) (feed.Item, error) {
	s.dispatchMu.Lock()
	item, err := s.store.SetFeedback(id, value)
	s.dispatchMu.Unlock()
	if err == nil && item.Kind == feed.KindDiscovery && value == feed.Dislike {
		s.kick()
	}
	return item, err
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
func (s *proactiveFeedService) holdDispatch(discardEvaluation bool) (release func()) {
	s.dispatchMu.Lock()
	return func() {
		if discardEvaluation {
			// Leave the tick due so it can restart with the new sources.
			s.stateMu.Lock()
			s.generation++
			s.stateMu.Unlock()
			s.mu.Lock()
			if s.evalCancel != nil {
				s.evalCancel()
			}
			s.mu.Unlock()
		}
		s.dispatchMu.Unlock()
	}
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
