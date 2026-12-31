package feed

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

type clock struct{ at time.Time }

func (c *clock) now() time.Time      { return c.at }
func (c *clock) add(d time.Duration) { c.at = c.at.Add(d) }

func newTestStore(t *testing.T) (*Store, *clock, string) {
	t.Helper()
	dir := t.TempDir()
	c := &clock{at: time.Date(2026, 12, 20, 8, 0, 0, 0, time.UTC)}
	s, err := Open(dir, c.now)
	if err != nil {
		t.Fatal(err)
	}
	return s, c, dir
}

func item(title string) Item {
	return Item{
		Title:   title,
		Body:    "body of " + title,
		Sources: []Source{{Type: SourceMemory, Ref: "mem_1"}},
	}
}

func TestPublishAssignsIdentityAndPendingNotification(t *testing.T) {
	s, c, _ := newTestStore(t)
	got, err := s.Publish(item("Trip"))
	if err != nil {
		t.Fatal(err)
	}
	if got.ID == "" || !got.CreatedAt.Equal(c.now()) || !got.UpdatedAt.Equal(c.now()) {
		t.Fatalf("identity = %+v", got)
	}
	if got.Priority != PriorityNormal {
		t.Fatalf("priority = %q", got.Priority)
	}
	if got.Notification.Status != NotifyPending || !got.NotifyAt.Equal(c.now()) {
		t.Fatalf("an item without notify_at notifies at publish: %+v", got)
	}
}

func TestPublishRejectsInvalidItems(t *testing.T) {
	s, c, _ := newTestStore(t)
	past := c.now().Add(-time.Hour)
	cases := map[string]Item{
		"unknown kind":       {Title: "t", Body: "b", Kind: "other", Sources: []Source{{Type: SourceMemory}}},
		"no title":           {Body: "b", Sources: []Source{{Type: SourceWeb, Ref: "https://a"}}},
		"no sources":         {Title: "t", Body: "b"},
		"unknown source":     {Title: "t", Body: "b", Sources: []Source{{Type: "gossip"}}},
		"long body":          {Title: "t", Body: strings.Repeat("x", MaxBodyRunes+1), Sources: []Source{{Type: SourceWeb}}},
		"bad priority":       {Title: "t", Body: "b", Priority: "urgent", Sources: []Source{{Type: SourceWeb}}},
		"expired":            {Title: "t", Body: "b", ExpiresAt: &past, Sources: []Source{{Type: SourceWeb}}},
		"notify past expiry": {Title: "t", Body: "b", ExpiresAt: ptr(c.now().Add(time.Hour)), NotifyAt: c.now().Add(2 * time.Hour), Sources: []Source{{Type: SourceWeb}}},
	}
	for name, it := range cases {
		if _, err := s.Publish(it); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestPublishClampsNotifyAtToNow(t *testing.T) {
	s, c, _ := newTestStore(t)
	it := item("Late")
	it.NotifyAt = c.now().Add(-time.Hour)
	got, err := s.Publish(it)
	if err != nil {
		t.Fatal(err)
	}
	if !got.NotifyAt.Equal(c.now()) {
		t.Fatalf("notify_at = %s", got.NotifyAt)
	}
}

func TestPublishSameDedupeKeyUpdatesInPlace(t *testing.T) {
	s, c, _ := newTestStore(t)
	first := item("Weekend trip")
	first.DedupeKey = "trip"
	a, err := s.Publish(first)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.SetNotification([]string{a.ID}, Notification{Status: NotifySent}); err != nil {
		t.Fatal(err)
	}
	c.add(time.Hour)
	second := item("Weekend trip: rain expected")
	second.DedupeKey = "trip"
	b, err := s.Publish(second)
	if err != nil {
		t.Fatal(err)
	}
	if b.ID != a.ID || !b.CreatedAt.Equal(a.CreatedAt) || !b.UpdatedAt.Equal(c.now()) || b.Title != second.Title {
		t.Fatalf("update = %+v (first %+v)", b, a)
	}
	if b.Notification.Status != NotifySent {
		t.Fatalf("an update without a later notify time re-notified: %+v", b.Notification)
	}
	repeated := item("Weekend trip: same plan")
	repeated.DedupeKey = "trip"
	repeated.NotifyAt = a.NotifyAt
	if r, err := s.Publish(repeated); err != nil || r.Notification.Status != NotifySent {
		t.Fatalf("republishing the original, now past notify time re-notified: %+v %v", r.Notification, err)
	}
	third := item("Weekend trip: leave early")
	third.DedupeKey = "trip"
	third.NotifyAt = c.now().Add(3 * time.Hour)
	d, err := s.Publish(third)
	if err != nil {
		t.Fatal(err)
	}
	if d.Notification.Status != NotifyPending || !d.NotifyAt.Equal(third.NotifyAt) {
		t.Fatalf("a new notify time after delivery should notify again: %+v", d)
	}
	page, _ := s.List(10, "")
	if len(page) != 1 {
		t.Fatalf("items = %d, want 1", len(page))
	}
}

func TestListPagesNewestFirstAndHidesExpired(t *testing.T) {
	s, c, _ := newTestStore(t)
	var ids []string
	for i := 0; i < 5; i++ {
		it := item(fmt.Sprintf("item %d", i))
		if i == 2 {
			it.ExpiresAt = ptr(c.now().Add(30 * time.Minute))
		}
		got, err := s.Publish(it)
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, got.ID)
		c.add(time.Minute)
	}
	c.add(time.Hour) // item 2 expires
	page, next := s.List(2, "")
	if len(page) != 2 || page[0].ID != ids[4] || page[1].ID != ids[3] || next == "" {
		t.Fatalf("page 1 = %v next %q", titles(page), next)
	}
	if legacy, _ := s.List(2, ids[3]); len(legacy) != 2 || legacy[0].ID != ids[1] {
		t.Fatalf("page with legacy ID cursor = %v", titles(legacy))
	}
	page, next = s.List(2, next)
	if len(page) != 2 || page[0].ID != ids[1] || page[1].ID != ids[0] || next != "" {
		t.Fatalf("page 2 = %v next %q", titles(page), next)
	}
	if _, ok := s.Get(ids[2]); ok {
		t.Fatal("Get returned an expired item")
	}
}

func TestListContinuesPastDeletedItemWithTiedCreationTimes(t *testing.T) {
	s, _, _ := newTestStore(t)
	for _, title := range []string{"A", "B", "C"} {
		if _, err := s.Publish(item(title)); err != nil {
			t.Fatal(err)
		}
	}
	all, _ := s.List(3, "")
	_, cursor := s.List(2, "")
	if ok, err := s.Delete(all[1].ID); err != nil || !ok {
		t.Fatalf("delete: %v, %v", ok, err)
	}
	page, _ := s.List(2, cursor)
	if len(page) != 1 || page[0].ID != all[2].ID {
		t.Fatalf("page after deletion = %v, want %s", titles(page), all[2].Title)
	}
}

func TestDeleteAndClear(t *testing.T) {
	s, _, _ := newTestStore(t)
	a, _ := s.Publish(item("a"))
	b, _ := s.Publish(item("b"))
	if ok, err := s.Delete(a.ID); err != nil || !ok {
		t.Fatalf("delete = %v, %v", ok, err)
	}
	if ok, err := s.Delete(a.ID); err != nil || ok {
		t.Fatalf("second delete = %v, %v", ok, err)
	}
	if _, ok := s.Get(b.ID); !ok {
		t.Fatal("delete removed the wrong item")
	}
	if err := s.Clear(); err != nil {
		t.Fatal(err)
	}
	if page, _ := s.List(10, ""); len(page) != 0 {
		t.Fatalf("after clear = %v", titles(page))
	}
}

func TestPersistenceAndPruning(t *testing.T) {
	s, c, dir := newTestStore(t)
	old, _ := s.Publish(item("old without expiry"))
	c.add(RetentionWithoutExpiry + time.Hour)
	fresh, _ := s.Publish(item("fresh"))
	reopened, err := Open(dir, c.now)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := reopened.Get(old.ID); ok {
		t.Fatal("item without expiry outlived the retention window")
	}
	if _, ok := reopened.Get(fresh.ID); !ok {
		t.Fatal("fresh item was not persisted")
	}
	for i := 0; i < MaxItems+5; i++ {
		c.add(time.Second)
		if _, err := reopened.Publish(item(fmt.Sprintf("bulk %d", i))); err != nil {
			t.Fatal(err)
		}
	}
	page, _ := reopened.List(MaxItems+10, "")
	if len(page) != MaxItems {
		t.Fatalf("kept %d items, want %d", len(page), MaxItems)
	}
	if page[len(page)-1].Title != "bulk 5" {
		t.Fatalf("oldest kept = %q, want the newest %d", page[len(page)-1].Title, MaxItems)
	}
	if _, err := os.Stat(filepath.Join(dir, itemsFile)); err != nil {
		t.Fatal(err)
	}
}

func TestDueNotificationsAndNextNotifyAt(t *testing.T) {
	s, c, _ := newTestStore(t)
	now, _ := s.Publish(item("now"))
	later := item("later")
	later.NotifyAt = c.now().Add(2 * time.Hour)
	l, _ := s.Publish(later)
	if got := s.NextNotifyAt(time.Time{}); !got.Equal(now.NotifyAt) {
		t.Fatalf("next = %s", got)
	}
	if got := s.NextNotifyAt(c.now()); !got.Equal(l.NotifyAt) {
		t.Fatalf("next after now = %s", got)
	}
	due := s.DueNotifications()
	if len(due) != 1 || due[0].ID != now.ID {
		t.Fatalf("due = %v", titles(due))
	}
	if err := s.SetNotification([]string{now.ID}, Notification{Status: NotifySent}); err != nil {
		t.Fatal(err)
	}
	if got := s.NextNotifyAt(time.Time{}); !got.Equal(l.NotifyAt) {
		t.Fatalf("next after send = %s", got)
	}
	c.add(3 * time.Hour)
	if due := s.DueNotifications(); len(due) != 1 || due[0].ID != l.ID {
		t.Fatalf("due later = %v", titles(due))
	}
	got, _ := s.Get(now.ID)
	if got.Notification.At == nil || !got.Notification.At.Equal(c.now().Add(-3*time.Hour)) {
		t.Fatalf("notification time = %+v", got.Notification)
	}
}

func TestChangeCallbackFiresOnMutations(t *testing.T) {
	s, _, _ := newTestStore(t)
	calls := 0
	s.OnChange(func() { calls++ })
	a, _ := s.Publish(item("a"))
	_ = s.Defer([]string{"feed_missing"}, a.NotifyAt.Add(time.Hour))
	if calls != 1 {
		t.Fatalf("change callbacks = %d, want none for an unknown item", calls)
	}
	_ = s.Defer([]string{a.ID}, a.NotifyAt.Add(time.Hour))
	_ = s.SetNotification([]string{a.ID}, Notification{Status: NotifySent})
	_, _ = s.Delete(a.ID)
	_ = s.Clear()
	if calls != 5 {
		t.Fatalf("change callbacks = %d, want 5", calls)
	}
}

func titles(items []Item) []string {
	out := make([]string, len(items))
	for i, it := range items {
		out[i] = it.Title
	}
	return out
}

func ptr[T any](v T) *T { return &v }

func TestReviseReplacesContentAndKeepsNotification(t *testing.T) {
	s, c, _ := newTestStore(t)
	input := item("Weather")
	input.DedupeKey = "weather"
	first, err := s.Publish(input)
	if err != nil {
		t.Fatal(err)
	}
	// Both a publication and a refresh can supersede a base in the same clock tick.
	input.Body = "Cloudy"
	published, err := s.Publish(input)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Revise(first, "Old", "x"); !errors.Is(err, ErrChanged) {
		t.Fatalf("stale refresh after publication: %v", err)
	}
	revised, err := s.Revise(published, "Weather update", "rain later")
	if err != nil {
		t.Fatal(err)
	}
	if revised.Title != "Weather update" || revised.Body != "rain later" || !revised.UpdatedAt.Equal(c.at) || !revised.CreatedAt.Equal(published.CreatedAt) {
		t.Fatalf("revised = %+v", revised)
	}
	if revised.Notification.Status != NotifyPending {
		t.Fatalf("notification = %+v", revised.Notification)
	}
	if _, err := s.Revise(published, "Old", "x"); !errors.Is(err, ErrChanged) {
		t.Fatalf("revision of an older version: %v", err)
	}
	if _, err := s.Revise(revised, "", "x"); err == nil {
		t.Fatal("empty title accepted")
	}
	if _, err := s.Revise(Item{ID: "feed_missing"}, "t", "b"); err == nil {
		t.Fatal("missing item revised")
	}
}

func TestValidateMatchesPublishRules(t *testing.T) {
	_, c, _ := newTestStore(t)
	if err := Validate(item("ok"), c.at); err != nil {
		t.Fatal(err)
	}
	bad := item("bad")
	bad.Sources = nil
	if err := Validate(bad, c.at); err == nil {
		t.Fatal("item without sources accepted")
	}
}

func TestDeleteRemembersDismissalUntilItemWouldExpire(t *testing.T) {
	s, c, dir := newTestStore(t)
	expires := c.now().Add(48 * time.Hour)
	trip := item("Trip")
	trip.DedupeKey, trip.ExpiresAt = "trip:beijing", &expires
	published, _ := s.Publish(trip)
	loose, _ := s.Publish(item("Loose"))
	if _, err := s.Delete(published.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Delete(loose.ID); err != nil {
		t.Fatal(err)
	}
	dismissed := s.Dismissed()
	if len(dismissed) != 2 || dismissed[0].DedupeKey != "trip:beijing" || dismissed[0].Title != "Trip" || !dismissed[0].Until.Equal(expires) {
		t.Fatalf("dismissed = %+v", dismissed)
	}
	if want := c.now().Add(RetentionWithoutExpiry); dismissed[1].Title != "Loose" || !dismissed[1].Until.Equal(want) {
		t.Fatalf("dismissal without expiry = %+v, want until %s", dismissed[1], want)
	}
	if _, err := s.Publish(trip); !errors.Is(err, ErrDismissed) {
		t.Fatalf("republish err = %v, want ErrDismissed", err)
	}
	other := item("Other")
	other.DedupeKey = "trip:tokyo"
	if _, err := s.Publish(other); err != nil {
		t.Fatalf("publish of another matter: %v", err)
	}

	reopened, err := Open(dir, c.now)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := reopened.Publish(trip); !errors.Is(err, ErrDismissed) {
		t.Fatalf("dismissal not persisted: %v", err)
	}
	c.add(49 * time.Hour)
	if len(reopened.Dismissed()) != 1 {
		t.Fatalf("dismissed after expiry = %+v, want only the one without expiry", reopened.Dismissed())
	}
	later := c.now().Add(time.Hour)
	trip.ExpiresAt = &later
	if _, err := reopened.Publish(trip); err != nil {
		t.Fatalf("publish after the dismissal ended: %v", err)
	}
}

func TestDismissAllAndClear(t *testing.T) {
	s, _, _ := newTestStore(t)
	a := item("a")
	a.DedupeKey = "a"
	if _, err := s.Publish(a); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Publish(item("b")); err != nil {
		t.Fatal(err)
	}
	if err := s.DismissAll(); err != nil {
		t.Fatal(err)
	}
	if page, _ := s.List(10, ""); len(page) != 0 {
		t.Fatalf("after dismiss all = %v", titles(page))
	}
	if got := s.Dismissed(); len(got) != 2 {
		t.Fatalf("dismissed = %+v", got)
	}
	if err := s.Clear(); err != nil {
		t.Fatal(err)
	}
	if got := s.Dismissed(); len(got) != 0 {
		t.Fatalf("clear kept dismissals %+v", got)
	}
	if _, err := s.Publish(a); err != nil {
		t.Fatalf("publish after clear: %v", err)
	}
}

func TestDismissalsAreBounded(t *testing.T) {
	s, c, _ := newTestStore(t)
	for i := range MaxDismissed + 3 {
		c.add(time.Second)
		published, err := s.Publish(item(fmt.Sprintf("item %d", i)))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := s.Delete(published.ID); err != nil {
			t.Fatal(err)
		}
	}
	dismissed := s.Dismissed()
	if len(dismissed) != MaxDismissed || dismissed[0].Title != "item 3" {
		t.Fatalf("kept %d dismissals starting at %q, want the newest %d", len(dismissed), dismissed[0].Title, MaxDismissed)
	}
}

func TestReadsHideItemsPastRetentionWithoutPruning(t *testing.T) {
	s, c, _ := newTestStore(t)
	old, err := s.Publish(item("old without expiry"))
	if err != nil {
		t.Fatal(err)
	}
	c.add(RetentionWithoutExpiry + time.Hour)
	if _, ok := s.Get(old.ID); ok {
		t.Fatal("Get served an item past retention")
	}
	if page, _ := s.List(10, ""); len(page) != 0 {
		t.Fatalf("List served %v past retention", titles(page))
	}
	if due := s.DueNotifications(); len(due) != 0 {
		t.Fatalf("an item past retention is due: %v", titles(due))
	}
}

func TestRepublishWithAnyPastNotifyTimeKeepsDelivery(t *testing.T) {
	s, c, _ := newTestStore(t)
	first := item("Trip")
	first.DedupeKey = "trip"
	a, err := s.Publish(first)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.SetNotification([]string{a.ID}, Notification{Status: NotifySent}); err != nil {
		t.Fatal(err)
	}
	delivered := c.now()
	c.add(4 * time.Hour)
	again := item("Trip: unchanged")
	again.DedupeKey = "trip"
	// Later than the delivery, but already past when it is published.
	again.NotifyAt = delivered.Add(2 * time.Hour)
	got, err := s.Publish(again)
	if err != nil {
		t.Fatal(err)
	}
	if got.Notification.Status != NotifySent {
		t.Fatalf("republishing a past notify time re-notified: %+v", got.Notification)
	}
}

func TestSetNotificationKeepsTheOutcomeWhenTheWriteFails(t *testing.T) {
	s, _, dir := newTestStore(t)
	a, err := s.Publish(item("Trip"))
	if err != nil {
		t.Fatal(err)
	}
	// A file where the store directory should be makes every write fail.
	blocked := filepath.Join(t.TempDir(), "blocked")
	if err := os.WriteFile(blocked, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	s.dir = filepath.Join(blocked, "feed")
	if err := s.SetNotification([]string{a.ID}, Notification{Status: NotifySent}); err == nil {
		t.Fatal("write into a file succeeded")
	}
	if due := s.DueNotifications(); len(due) != 0 {
		t.Fatalf("a sent item is due again after a failed write: %v", titles(due))
	}
	// The next successful write persists the outcome.
	s.dir = dir
	if _, err := s.Publish(item("Parcel")); err != nil {
		t.Fatal(err)
	}
	reopened, err := Open(dir, s.now)
	if err != nil {
		t.Fatal(err)
	}
	if got, _ := reopened.Get(a.ID); got.Notification.Status != NotifySent {
		t.Fatalf("persisted notification = %+v", got.Notification)
	}
}

func TestDueNotificationsPutDiscoveriesLast(t *testing.T) {
	_, c, dir := newTestStore(t)
	// Older files have no kind for ordinary items. They should still compete
	// with newly published reminders by priority and notification time.
	legacy := `{"version":1,"items":[{
		"id":"legacy","title":"parcel","priority":"normal",
		"updated_at":"2026-12-20T07:00:00Z","notify_at":"2026-12-20T07:00:00Z",
		"notification":{"status":"pending"}
	}]}`
	if err := os.WriteFile(filepath.Join(dir, itemsFile), []byte(legacy), 0o600); err != nil {
		t.Fatal(err)
	}
	s, err := Open(dir, c.now)
	if err != nil {
		t.Fatal(err)
	}
	if old, ok := s.Get("legacy"); !ok || old.Kind != KindOrdinary || old.FeedbackTopic != Unclassified {
		t.Fatalf("legacy item = %+v, found = %v", old, ok)
	}
	discovery := item("exhibition")
	discovery.Kind = KindDiscovery
	if _, err := s.Publish(discovery); err != nil {
		t.Fatal(err)
	}
	c.add(time.Minute)
	meeting := item("meeting")
	meeting.Priority = PriorityHigh
	if _, err := s.Publish(meeting); err != nil {
		t.Fatal(err)
	}
	if got := titles(s.DueNotifications()); strings.Join(got, ",") != "meeting,parcel,exhibition" {
		t.Fatalf("due = %v", got)
	}
}

func TestPublishKeepsOneEmoji(t *testing.T) {
	s, _, _ := newTestStore(t)
	for in, want := range map[string]string{
		"1️⃣": "1️⃣", "™️": "™️", "ℹ️": "ℹ️", "1": "", "⣿": "",
		" 🎧 ": "🎧", "✈️": "✈️", "🇯🇵": "🇯🇵", "🇯": "", "👩🏽‍⚕️": "👩🏽‍⚕️", "🏴󠁧󠁢󠁥󠁮󠁧󠁿": "🏴󠁧󠁢󠁥󠁮󠁧󠁿",
		"": "", "🎧🎸": "", "🇯🇵🇫🇷": "", "plane": "", "✈️ trip": "", "机": "", "👩\u200d": "",
	} {
		it := item("Emoji")
		it.Emoji = in
		if got, err := s.Publish(it); err != nil || got.Emoji != want {
			t.Errorf("emoji %q = %q, %v, want %q", in, got.Emoji, err, want)
		}
	}

	it := item("Headphones")
	it.DedupeKey, it.Emoji = "headphones", "🎧"
	for _, step := range []struct{ in, want string }{{"🎧", "🎧"}, {"", "🎧"}, {"🎸", "🎸"}} {
		it.Emoji = step.in
		if got, err := s.Publish(it); err != nil || got.Emoji != step.want {
			t.Errorf("update with %q = %q, %v, want %q", step.in, got.Emoji, err, step.want)
		}
	}
}

func TestPublishKeepsTheKindOfAnItem(t *testing.T) {
	for _, kind := range []string{KindOrdinary, KindDiscovery} {
		s, c, _ := newTestStore(t)
		first := item("Exhibition")
		first.DedupeKey, first.Kind = "exhibition", kind
		if _, err := s.Publish(first); err != nil {
			t.Fatal(err)
		}
		c.add(time.Minute)
		update := first
		update.Kind = map[string]string{KindOrdinary: KindDiscovery, KindDiscovery: KindOrdinary}[kind]
		if got, err := s.Publish(update); err != nil || got.Kind != kind {
			t.Errorf("updated kind = %q, %v, want %q", got.Kind, err, kind)
		}
	}
}

func TestStalePendingNotificationWithoutExpiryIsSkipped(t *testing.T) {
	s, c, dir := newTestStore(t)
	loose, err := s.Publish(item("Loose"))
	if err != nil {
		t.Fatal(err)
	}
	bounded := item("Trip")
	expires := c.now().Add(72 * time.Hour)
	bounded.ExpiresAt = &expires
	savedBounded, err := s.Publish(bounded)
	if err != nil {
		t.Fatal(err)
	}

	c.add(PendingNotificationTTL - time.Minute)
	if due := s.DueNotifications(); len(due) != 2 {
		t.Fatalf("due before cutoff = %v, want both items", titles(due))
	}

	c.add(time.Minute)
	if due := s.DueNotifications(); len(due) != 1 || due[0].ID != savedBounded.ID {
		t.Fatalf("due at cutoff = %v, want only bounded item", titles(due))
	}
	if pending := s.Pending(); len(pending) != 1 || pending[0].ID != savedBounded.ID {
		t.Fatalf("pending at cutoff = %v, want only bounded item", titles(pending))
	}

	// Reopening after a restart persists the skipped state while keeping the
	// item readable in the feed until RetentionWithoutExpiry.
	reopened, err := Open(dir, c.now)
	if err != nil {
		t.Fatal(err)
	}
	got, ok := reopened.Get(loose.ID)
	if !ok {
		t.Fatal("stale-notification item disappeared from the feed before retention")
	}
	if got.Notification.Status != NotifySkipped || got.Notification.At == nil || !got.Notification.At.Equal(c.now()) {
		t.Fatalf("notification = %+v, want skipped at %s", got.Notification, c.now())
	}
	if gotBounded, ok := reopened.Get(savedBounded.ID); !ok || gotBounded.Notification.Status != NotifyPending {
		t.Fatalf("bounded item = %+v (%t), want still pending", gotBounded.Notification, ok)
	}
}

func TestRemoveFromChecksVersionAndDoesNotRecordDismissal(t *testing.T) {
	s, _, _ := newTestStore(t)
	in := item("Old meeting")
	in.DedupeKey = "meeting:2026-12-22"
	first, err := s.Publish(in)
	if err != nil {
		t.Fatal(err)
	}
	revised, err := s.Revise(first, "Updated meeting", "rescheduled")
	if err != nil {
		t.Fatal(err)
	}
	if removed, err := s.RemoveFrom(first); removed || !errors.Is(err, ErrChanged) {
		t.Fatalf("stale remove = %t, %v, want false, ErrChanged", removed, err)
	}
	if removed, err := s.RemoveFrom(revised); err != nil || !removed {
		t.Fatalf("remove = %t, %v, want true, nil", removed, err)
	}
	if removed, err := s.RemoveFrom(revised); err != nil || removed {
		t.Fatalf("second remove = %t, %v, want false, nil", removed, err)
	}
	if page, _ := s.List(10, ""); len(page) != 0 {
		t.Fatalf("list after remove = %v", titles(page))
	}
	if got := s.Dismissed(); len(got) != 0 {
		t.Fatalf("dismissed = %+v, want none for evaluator removal", got)
	}
	if _, err := s.Publish(in); err != nil {
		t.Fatalf("republish after evaluator removal failed: %v", err)
	}
}
