package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"aico-agent/internal/feed"

	"github.com/google/uuid"
)

// feedNotification is one phone notification for one or more feed items.
type feedNotification struct {
	Title string
	Body  string
	IDs   []string
}

// feedNotifier reaches the phone for feed notifications.
type feedNotifier interface {
	Status() PhoneBridgeStatus
	RouteAvailable(ctx context.Context) bool
	// Send returns *bridgeAppError when the App refused the notification.
	Send(ctx context.Context, n feedNotification) error
	OnAvailabilityChange(fn func())
}

type bridgeFeedNotifier struct{ bridge *PhoneBridge }

func (n bridgeFeedNotifier) Status() PhoneBridgeStatus { return n.bridge.getStatus() }

func (n bridgeFeedNotifier) RouteAvailable(ctx context.Context) bool {
	return proactiveNotificationRouteAvailable(ctx, n.bridge, n.bridge.getStatus())
}

func (n bridgeFeedNotifier) Send(ctx context.Context, notification feedNotification) error {
	return sendBridgeNotification(ctx, n.bridge, map[string]any{
		"title":    notification.Title,
		"body":     notification.Body,
		"sound":    true,
		"feed_ids": notification.IDs,
	})
}

func (n bridgeFeedNotifier) OnAvailabilityChange(fn func()) { n.bridge.OnAvailabilityChange(fn) }

// composeFeedNotification shows one item as its title and the start of its
// body, and several items as one digest of their titles. A health item shows
// its title only, so health details never appear on a lock screen.
func composeFeedNotification(items []feed.Item, locale string) feedNotification {
	n := feedNotification{IDs: feedItemIDs(items)}
	if len(items) == 1 {
		item := items[0]
		if item.HasSource(feed.SourceHealth) {
			n.Title, n.Body = proactiveNotificationTitle, item.Title
			return n
		}
		n.Title, n.Body = item.Title, truncateRunes(item.Body, proactiveNotificationBodyRunes)
		return n
	}
	titles := make([]string, 0, len(items))
	for _, item := range items {
		titles = append(titles, item.Title)
	}
	n.Title = proactiveNotificationTitle
	if strings.HasPrefix(strings.ToLower(strings.TrimSpace(locale)), "zh") {
		n.Body = fmt.Sprintf("%d 条新动态：%s", len(items), strings.Join(titles, "；"))
	} else {
		n.Body = fmt.Sprintf("%d new updates: %s", len(items), strings.Join(titles, "; "))
	}
	n.Body = truncateRunes(n.Body, proactiveNotificationBodyRunes)
	return n
}

func feedItemIDs(items []feed.Item) []string {
	ids := make([]string, 0, len(items))
	for _, item := range items {
		ids = append(ids, item.ID)
	}
	return ids
}

// deliver sends the notifications that are due, as one notification when
// several are due together, within the frequency the user chose. A delivery
// with due items is recorded for the debug page.
func (s *proactiveFeedService) deliver(ctx context.Context, cfg Config) {
	if s.notifier == nil {
		return
	}
	s.mu.Lock()
	woke := s.mcuWake
	s.mcuWake = false
	s.mu.Unlock()
	if err := s.store.SkipStaleNotifications(); err != nil {
		s.warn("skip stale notifications: %v", err)
	}
	due := s.store.DueNotifications()
	if len(due) == 0 {
		return
	}
	trace := s.debug.start(feedDebugDelivery, uuid.NewString(), func(run *feedDebugRun) {
		run.ItemIDs = feedItemIDs(due)
	})
	outcome, detail := feedOutcomeNothingSendable, ""
	defer func() { trace.finish(outcome, detail) }()
	// The refresh and its phone reads belong to this delivery.
	ctx = withFeedTrace(ctx, trace)
	location := s.location(cfg)
	// The App shows the feed itself while the user is in it.
	if proactiveAppInForeground(s.notifier.Status()) {
		s.dispatchMu.Lock()
		defer s.dispatchMu.Unlock()
		if due = s.stillPending(due); len(due) > 0 {
			s.finishDelivery(due, feed.NotifyInApp)
			outcome = feedOutcomeInApp
		}
		return
	}
	held := false
	// checkLocked keeps the items that may be sent in the current state. It
	// runs again after every step that takes time. Callers hold dispatchMu.
	checkLocked := func() {
		var waiting int
		due, waiting = s.sendableLocked(s.stillPending(due), cfg, location)
		if waiting > 0 {
			// The App's report starts a new delivery, so these items need no
			// wake-up.
			held = true
			s.setRouteBlocked(true)
			s.info("%d item(s) wait for the App to report what the user shares", waiting)
			detail = fmt.Sprintf("%d item(s) wait for the App to report what the user shares", waiting)
		}
	}
	check := func() {
		s.dispatchMu.Lock()
		defer s.dispatchMu.Unlock()
		cfg = s.config()
		if !cfg.ProactiveFeed.EnabledOrDefault() {
			due, outcome = nil, feedOutcomeDisabled
			return
		}
		location = s.location(cfg)
		checkLocked()
	}
	if check(); len(due) == 0 {
		return
	}
	if slot, open := s.notificationSlot(cfg, location); !open {
		s.dispatchMu.Lock()
		defer s.dispatchMu.Unlock()
		s.deferNotifications(s.stillPending(due), slot)
		outcome, detail = feedOutcomeDeferred, "frequency allows the next notification at "+slot.Format(time.RFC3339)
		return
	}
	if !s.waitForRoute(ctx, woke) {
		s.setRouteBlocked(true)
		s.info("no notification route; %d item(s) stay pending", len(due))
		outcome = feedOutcomeNoRoute
		return
	}
	// The phone may have reconnected during the wait, and a refresh of an item
	// that cannot be sent is wasted.
	if check(); len(due) == 0 {
		return
	}
	s.refreshBeforeNotify(ctx, due)
	// Deletions wait for a dispatch in progress, and a dispatch sends only
	// the items still pending once the route wait and refresh are over.
	s.dispatchMu.Lock()
	defer s.dispatchMu.Unlock()
	// The configuration may have changed during the route wait or refresh. A
	// disable stops the send, and a lower frequency defers it.
	cfg = s.config()
	location = s.location(cfg)
	if !cfg.ProactiveFeed.EnabledOrDefault() {
		s.info("feed disabled before its notification; %d item(s) stay pending", len(due))
		outcome = feedOutcomeDisabled
		return
	}
	if err := s.store.SkipStaleNotifications(); err != nil {
		s.warn("skip stale notifications: %v", err)
	}
	due = s.stillPending(due)
	// The user may have opened the App during the route wait or refresh.
	if len(due) > 0 && proactiveAppInForeground(s.notifier.Status()) {
		s.finishDelivery(due, feed.NotifyInApp)
		outcome = feedOutcomeInApp
		return
	}
	if checkLocked(); len(due) == 0 {
		s.info("no due item can be sent any more")
		return
	}
	ids := feedItemIDs(due)
	if slot, open := s.notificationSlot(cfg, location); !open {
		s.deferNotifications(due, slot)
		outcome, detail = feedOutcomeDeferred, "frequency allows the next notification at "+slot.Format(time.RFC3339)
		return
	}
	notification := composeFeedNotification(due, cfg.LocaleOrDefault())
	trace.update(func(run *feedDebugRun) { run.ItemIDs = ids })
	started := time.Now()
	err := s.notifier.Send(ctx, notification)
	if trace != nil {
		input, _ := json.Marshal(map[string]any{"title": notification.Title, "body": notification.Body, "feed_ids": notification.IDs})
		trace.call(feedCallerBoard, "notification_send", string(input), "", err, started)
	}
	var appErr *bridgeAppError
	refused := errors.As(err, &appErr)
	// An answer from the App, even a refusal, came over a working route.
	s.setRouteBlocked(err != nil && !refused || held)
	switch {
	case err == nil:
		s.finishDelivery(due, feed.NotifySent)
		outcome = feedOutcomeSent
	case refused:
		s.warn("notification rejected by the App: %v", err)
		if setErr := s.store.SetNotification(ids, feed.Notification{Status: feed.NotifyFailed, Reason: err.Error()}); setErr != nil {
			s.warn("record notification failure: %v", setErr)
		}
		outcome, detail = feedOutcomeRefused, err.Error()
	default:
		s.warn("send notification: %v", err)
		outcome, detail = feedOutcomeSendFailed, err.Error()
	}
}

// sendableLocked returns the items that may be sent now, and how many others
// wait for the App to report whether the user still shares the phone data they
// cite. It looks at each item once, so a report that arrives meanwhile cannot
// slip between two checks. Items that cite withdrawn data are skipped, and a
// discovery outside its hours is postponed. Callers hold dispatchMu.
func (s *proactiveFeedService) sendableLocked(due []feed.Item, cfg Config, location *time.Location) (sendable []feed.Item, waiting int) {
	discoveryAt := feed.DiscoveryTime(s.now(), location)
	var withdrawn, early []feed.Item
	for _, item := range due {
		sharing := feedShared
		if s.sharing != nil {
			sharing = s.sharing(cfg, item)
		}
		switch {
		case sharing == feedWithdrawn:
			withdrawn = append(withdrawn, item)
		case item.Kind == feed.KindDiscovery && !discoveryAt.IsZero():
			early = append(early, item)
		case sharing == feedSharingUnknown:
			waiting++
		default:
			sendable = append(sendable, item)
		}
	}
	if err := s.store.SetNotification(feedItemIDs(withdrawn), feed.Notification{Status: feed.NotifySkipped, Reason: "the user no longer shares the phone data it relies on"}); err != nil {
		s.warn("skip notifications: %v", err)
	}
	if len(early) > 0 {
		s.deferNotifications(early, discoveryAt)
	}
	return sendable, waiting
}

// notificationSlot is the earliest time the frequency allows a notification;
// open reports that it is now.
func (s *proactiveFeedService) notificationSlot(cfg Config, location *time.Location) (slot time.Time, open bool) {
	now := s.now()
	slot = feed.NextNotificationSlot(cfg.ProactiveFeed.FrequencyOrDefault(), s.state().Delivery, now, location)
	return slot, !slot.After(now)
}

func (s *proactiveFeedService) setRouteBlocked(blocked bool) {
	s.mu.Lock()
	s.routeBlocked = blocked
	s.mu.Unlock()
}

// stillPending keeps the current version of each item that is still in the
// feed, waiting for its notification, and due. An item postponed meanwhile
// waits for its new time.
func (s *proactiveFeedService) stillPending(items []feed.Item) []feed.Item {
	now := s.now()
	current := make([]feed.Item, 0, len(items))
	for _, item := range items {
		if stored, ok := s.store.Get(item.ID); ok && stored.Notification.Status == feed.NotifyPending && !stored.NotifyAt.After(now) && !stored.NotificationStale(now) {
			current = append(current, stored)
		}
	}
	return current
}

// finishDelivery records the outcome. A discovery on its own does not count
// toward the frequency, so it never holds back a reminder.
func (s *proactiveFeedService) finishDelivery(items []feed.Item, status string) {
	at := s.now().UTC()
	if err := s.store.SetNotification(feedItemIDs(items), feed.Notification{Status: status, At: &at}); err != nil {
		s.warn("record notification: %v", err)
	}
	if slices.ContainsFunc(items, func(item feed.Item) bool { return item.Kind != feed.KindDiscovery }) {
		s.stateMu.Lock()
		s.updateLocked(func(st *feed.RunState) { st.Delivery = st.Delivery.Record(at) })
		s.stateMu.Unlock()
	}
	s.info("delivered %d item(s) as %s", len(items), status)
}

// deferNotifications moves due items to the next time they may notify.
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
	if err := s.store.SetNotification(skipped, feed.Notification{Status: feed.NotifySkipped, Reason: "expires before the next time a notification is allowed"}); err != nil {
		s.warn("skip notifications: %v", err)
	}
	if len(later) > 0 {
		s.info("deferred %d notification(s) to %s", len(later), slot.Format(time.RFC3339))
	}
}

// waitForRoute reports whether the phone is reachable. With wait it gives
// Wi-Fi and the App time to reconnect, as after a wake-up or a restart.
func (s *proactiveFeedService) waitForRoute(ctx context.Context, wait bool) bool {
	return s.waitForPhone(ctx, wait, s.notifier.RouteAvailable)
}

// waitForPhoneData waits until the phone is reachable and the App has reported
// what the user shares.
func (s *proactiveFeedService) waitForPhoneData(ctx context.Context) bool {
	return s.waitForPhone(ctx, true, func(ctx context.Context) bool {
		return s.notifier.RouteAvailable(ctx) && (s.phoneFacts == nil || s.phoneFacts().Current)
	})
}

func (s *proactiveFeedService) waitForPhone(ctx context.Context, wait bool, ready func(context.Context) bool) bool {
	if ready(ctx) {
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
			if ready(ctx) {
				return true
			}
		}
	}
}

// refreshBeforeNotify re-checks the items that asked for it with current phone
// data and stores what changed. A refresh that cannot finish in time leaves
// the original content.
func (s *proactiveFeedService) refreshBeforeNotify(ctx context.Context, due []feed.Item) {
	if s.refresh == nil {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, feedRefreshBudget)
	defer cancel()
	for _, item := range due {
		if !item.RefreshBeforeNotify {
			continue
		}
		// The previous item's refresh may have taken most of the budget.
		cfg := s.config()
		if ctx.Err() != nil || !cfg.ProactiveFeed.EnabledOrDefault() {
			return
		}
		if s.sharing == nil || s.sharing(cfg, item) == feedShared {
			s.refreshItem(ctx, cfg, item, s.location(cfg))
		}
	}
}

func (s *proactiveFeedService) refreshItem(ctx context.Context, cfg Config, item feed.Item, location *time.Location) {
	now := s.now()
	var phone map[string]feedPhoneSnapshot
	if s.phoneFor != nil {
		phone = s.phoneFor(ctx, cfg, item, now, location)
	}
	for {
		revised, changed, err := s.refresh(ctx, item, phone, now, location)
		if err == nil {
			if !changed {
				return
			}
			// An evaluation that updated the item meanwhile saw newer
			// material, so its version is the one to send.
			if _, err := s.store.Revise(item, revised.Title, revised.Body); err != nil {
				s.warn("revise %s: %v", item.ID, err)
			}
			return
		}
		if ctx.Err() != nil || silentTaskFailedDefinitively(err) || s.now().Sub(now) >= feedRefreshNetworkWait {
			s.warn("refresh %s failed; sending the original: %v", item.ID, err)
			return
		}
		select {
		case <-ctx.Done():
		case <-time.After(feedRefreshRetryBackoff):
		}
	}
}
