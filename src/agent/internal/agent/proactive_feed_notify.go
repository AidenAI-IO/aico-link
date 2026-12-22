package agent

import (
	"context"
	"fmt"
	"strings"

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
