package agent

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"aico-agent/internal/feed"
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
	location := s.location(cfg)
	// The App shows the feed itself while the user is in it.
	if proactiveAppInForeground(s.notifier.Status()) {
		s.dispatchMu.Lock()
		defer s.dispatchMu.Unlock()
		if due = s.stillPending(due); len(due) > 0 {
			s.finishDelivery(due, feed.NotifyInApp)
		}
		return
	}
	s.dispatchMu.Lock()
	due = s.holdDiscoveriesLocked(s.skipWithdrawnLocked(s.stillPending(due), cfg), location)
	s.dispatchMu.Unlock()
	if len(due) == 0 {
		return
	}
	if slot, open := s.notificationSlot(cfg, location); !open {
		s.dispatchMu.Lock()
		defer s.dispatchMu.Unlock()
		s.deferNotifications(s.stillPending(due), slot)
		return
	}
	if !s.waitForRoute(ctx, woke) {
		s.setRouteBlocked(true)
		s.info("no notification route; %d item(s) stay pending", len(due))
		return
	}
	s.refreshBeforeNotify(ctx, cfg, due, location)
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
		return
	}
	due = s.stillPending(due)
	// The user may have opened the App during the route wait or refresh.
	if len(due) > 0 && proactiveAppInForeground(s.notifier.Status()) {
		s.finishDelivery(due, feed.NotifyInApp)
		return
	}
	due = s.holdDiscoveriesLocked(s.skipWithdrawnLocked(due, cfg), location)
	if len(due) == 0 {
		s.info("due items were deleted, postponed or withdrawn before their notification")
		return
	}
	ids := feedItemIDs(due)
	if slot, open := s.notificationSlot(cfg, location); !open {
		s.deferNotifications(due, slot)
		return
	}
	notification := composeFeedNotification(due, cfg.LocaleOrDefault())
	err := s.notifier.Send(ctx, notification)
	var appErr *bridgeAppError
	refused := errors.As(err, &appErr)
	// An answer from the App, even a refusal, came over a working route.
	s.setRouteBlocked(err != nil && !refused)
	switch {
	case err == nil:
		s.finishDelivery(due, feed.NotifySent)
	case refused:
		s.warn("notification rejected by the App: %v", err)
		if setErr := s.store.SetNotification(ids, feed.Notification{Status: feed.NotifyFailed, Reason: err.Error()}); setErr != nil {
			s.warn("record notification failure: %v", setErr)
		}
	default:
		s.warn("send notification: %v", err)
	}
}

// skipWithdrawnLocked drops the notifications of items that rely on phone data
// the user no longer shares and returns the other items. Callers hold
// dispatchMu.
func (s *proactiveFeedService) skipWithdrawnLocked(due []feed.Item, cfg Config) []feed.Item {
	if s.withdrawn == nil {
		return due
	}
	var skipped, others []feed.Item
	for _, item := range due {
		if s.withdrawn(cfg, item) {
			skipped = append(skipped, item)
		} else {
			others = append(others, item)
		}
	}
	if err := s.store.SetNotification(feedItemIDs(skipped), feed.Notification{Status: feed.NotifySkipped, Reason: "the user no longer shares the phone data it relies on"}); err != nil {
		s.warn("skip notifications: %v", err)
	}
	return others
}

// holdDiscoveriesLocked postpones due discoveries outside the hours in which they
// may notify and returns the other items. They can become due there after the
// frequency deferred them, the phone was away or a refresh took long. Callers
// hold dispatchMu.
func (s *proactiveFeedService) holdDiscoveriesLocked(due []feed.Item, location *time.Location) []feed.Item {
	at := feed.DiscoveryTime(s.now(), location)
	if at.IsZero() {
		return due
	}
	var held, others []feed.Item
	for _, item := range due {
		if item.Kind == feed.KindDiscovery {
			held = append(held, item)
		} else {
			others = append(others, item)
		}
	}
	if len(held) > 0 {
		s.deferNotifications(s.stillPending(held), at)
	}
	return others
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
		if stored, ok := s.store.Get(item.ID); ok && stored.Notification.Status == feed.NotifyPending && !stored.NotifyAt.After(now) {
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
// data and stores what changed. A refresh that cannot finish in time leaves
// the original content.
func (s *proactiveFeedService) refreshBeforeNotify(ctx context.Context, cfg Config, due []feed.Item, location *time.Location) {
	if s.refresh == nil {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, feedRefreshBudget)
	defer cancel()
	for _, item := range due {
		if item.RefreshBeforeNotify {
			s.refreshItem(ctx, cfg, item, location)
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
		if ctx.Err() != nil || memoryTaskFailedDefinitively(err) || s.now().Sub(now) >= feedRefreshNetworkWait {
			s.warn("refresh %s failed; sending the original: %v", item.ID, err)
			return
		}
		select {
		case <-ctx.Done():
		case <-time.After(feedRefreshRetryBackoff):
		}
	}
}
