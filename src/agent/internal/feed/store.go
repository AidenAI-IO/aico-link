// Package feed stores the proactive feed: items the background evaluator
// publishes from memory, recent conversation and connected phone data, and
// the notification state of each item.
package feed

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
)

const (
	itemsFile = "items.json"

	// MaxItems bounds the feed; the oldest items go first.
	MaxItems = 200
	// RetentionWithoutExpiry is how long an item without expires_at is kept
	// after its last update.
	RetentionWithoutExpiry = 30 * 24 * time.Hour
	// PendingNotificationTTL is how long an item without expires_at may still
	// notify after its notify_at. Beyond that, the item stays in the feed until
	// RetentionWithoutExpiry, but its pending notification is skipped so
	// reconnecting days later never delivers stale alerts.
	PendingNotificationTTL = 24 * time.Hour
	MaxTitleRunes          = 80
	MaxBodyRunes           = 2000
	MaxSources             = 10
	maxDedupeKeyRunes      = 120
	// MaxDismissed bounds the remembered deletions; the oldest go first.
	MaxDismissed = 50
)

// ErrDismissed rejects an item whose dedupe key the user deleted.
var ErrDismissed = errors.New("the user deleted the item with this dedupe_key")

// ErrChanged rejects a revision of an item that was updated meanwhile.
var ErrChanged = errors.New("the feed item was updated meanwhile")

// Source kinds an item may cite.
const (
	SourceConversation = "conversation"
	SourceMemory       = "memory"
	SourceNotification = "notification"
	SourceCalendar     = "calendar"
	SourceLocation     = "location"
	SourceHealth       = "health"
	SourceWeb          = "web"
)

var sourceTypes = []string{SourceConversation, SourceMemory, SourceNotification, SourceCalendar, SourceLocation, SourceHealth, SourceWeb}

const (
	PriorityNormal = "normal"
	PriorityHigh   = "high"
)

// An update keeps the original kind. Older stores omitted kind for ordinary items.
const (
	KindOrdinary  = "ordinary"
	KindDiscovery = "discovery"
)

// Notification states. Pending items wait for their notify_at and the
// frequency policy; the others are final for the current content.
const (
	NotifyPending = "pending"
	NotifySent    = "sent"
	// NotifyInApp: the App was in the foreground, so the item was shown there
	// instead of as a system notification.
	NotifyInApp   = "in_app"
	NotifySkipped = "skipped"
	NotifyFailed  = "failed"
)

// These skip reasons apply to the item ID even after a content update.
const (
	skipCancelledByUser = "cancelled by user"
	SkipDiscoveryLimit  = "daily discovery notification limit reached"
	skipDiscoveryExpiry = "expires before the next discovery notification window"
)

type Source struct {
	Type string `json:"type"`
	// Ref identifies the cited record: a memory ID, a notification context
	// ID, a URL, or a calendar event ID.
	Ref   string `json:"ref,omitempty"`
	Title string `json:"title,omitempty"`
}

type Notification struct {
	Status string     `json:"status"`
	At     *time.Time `json:"at,omitempty"`
	Reason string     `json:"reason,omitempty"`
}

type Item struct {
	ID        string    `json:"id"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
	Title     string    `json:"title"`
	Body      string    `json:"body"`
	// Emoji shows what the item is about. Items from older firmware have none.
	Emoji               string       `json:"emoji,omitempty"`
	Kind                string       `json:"kind"`
	FeedbackTopic       string       `json:"feedback_topic"`
	Priority            string       `json:"priority"`
	DedupeKey           string       `json:"dedupe_key,omitempty"`
	Sources             []Source     `json:"sources"`
	ExpiresAt           *time.Time   `json:"expires_at,omitempty"`
	NotifyAt            time.Time    `json:"notify_at"`
	RefreshBeforeNotify bool         `json:"refresh_before_notify,omitempty"`
	Notification        Notification `json:"notification"`
	Trigger             string       `json:"trigger,omitempty"`
	RunID               string       `json:"run_id,omitempty"`
	// Refreshes only run in this process. Distinguish content updates
	// even when the clock returns the same time for both writes.
	revision uint64
}

// KindOrDefault also handles legacy items and publish calls that omit kind.
func (it Item) KindOrDefault() string {
	if kind := strings.TrimSpace(it.Kind); kind != "" {
		return kind
	}
	return KindOrdinary
}

// HasSource reports whether the item cites a source of the given type.
func (it Item) HasSource(kind string) bool {
	return slices.ContainsFunc(it.Sources, func(s Source) bool { return s.Type == kind })
}

// Delivered reports whether the user has been shown the item.
func (it Item) Delivered() bool {
	return it.Notification.Status == NotifySent || it.Notification.Status == NotifyInApp
}

// DiscoveryNotificationBlocked reports skips that a correction cannot undo.
func (it Item) DiscoveryNotificationBlocked() bool {
	return it.Kind == KindDiscovery && it.Notification.Status == NotifySkipped &&
		(it.Notification.Reason == skipCancelledByUser || it.Notification.Reason == SkipDiscoveryLimit ||
			it.Notification.Reason == skipDiscoveryExpiry)
}

// expired reports whether the item is gone: past its expiry, or past the
// retention of an item without one. Reads apply it, so retention holds even
// before the next prune.
func (it Item) expired(now time.Time) bool {
	if it.ExpiresAt == nil {
		return now.Sub(it.UpdatedAt) > RetentionWithoutExpiry
	}
	return !it.ExpiresAt.After(now)
}

// NotificationStale reports whether a pending item without expires_at has
// missed its notification window.
func (it Item) NotificationStale(now time.Time) bool {
	return it.Notification.Status == NotifyPending && it.ExpiresAt == nil && !now.Before(it.NotifyAt.Add(PendingNotificationTTL))
}

// Dismissal remembers an item the user deleted, so the evaluator does not
// publish the same matter again. It lasts until the item would have expired,
// or for the retention of an item without expiry.
type Dismissal struct {
	DedupeKey   string    `json:"dedupe_key,omitempty"`
	Title       string    `json:"title"`
	DismissedAt time.Time `json:"dismissed_at"`
	Until       time.Time `json:"until"`
}

func dismissalOf(it Item, now time.Time) Dismissal {
	until := now.Add(RetentionWithoutExpiry)
	if it.ExpiresAt != nil {
		until = *it.ExpiresAt
	}
	return Dismissal{DedupeKey: it.DedupeKey, Title: it.Title, DismissedAt: now, Until: until}
}

type fileState struct {
	Version   int                       `json:"version"`
	Feedback  map[string]FeedbackRecord `json:"feedback,omitempty"`
	Items     []Item                    `json:"items"`
	Dismissed []Dismissal               `json:"dismissed,omitempty"`
}

// Store keeps the feed in one JSON file that is replaced atomically.
type Store struct {
	mu        sync.Mutex
	dir       string
	now       func() time.Time
	items     []Item
	dismissed []Dismissal
	feedback  map[string]FeedbackRecord
	onChange  func()
}

func Open(dir string, now func() time.Time) (*Store, error) {
	if dir == "" {
		return nil, errors.New("feed directory is required")
	}
	if now == nil {
		now = time.Now
	}
	s := &Store{dir: dir, now: now}
	data, err := os.ReadFile(filepath.Join(dir, itemsFile))
	switch {
	case errors.Is(err, os.ErrNotExist):
	case err != nil:
		return nil, err
	default:
		var state fileState
		if err := json.Unmarshal(data, &state); err != nil {
			return nil, fmt.Errorf("decode feed: %w", err)
		}
		s.items, s.dismissed, s.feedback = state.Items, state.Dismissed, state.Feedback
		for i := range s.items {
			s.items[i].Kind = s.items[i].KindOrDefault()
			if !ValidTopic(s.items[i].Kind, s.items[i].FeedbackTopic) {
				s.items[i].FeedbackTopic = Unclassified
			}
		}
	}
	at := s.now()
	items, skipped := skipStaleNotifications(s.pruned(s.items), at)
	dismissed := s.prunedDismissals(s.dismissed)
	feedback := retainedFeedback(s.feedback, items, at)
	if len(items) != len(s.items) || skipped || len(dismissed) != len(s.dismissed) || len(feedback) != len(s.feedback) {
		if err := s.commitFeedback(items, dismissed, feedback); err != nil {
			return nil, err
		}
	}
	return s, nil
}

// OnChange registers a callback for every successful mutation. It runs after
// the store's lock is released.
func (s *Store) OnChange(fn func()) {
	s.mu.Lock()
	s.onChange = fn
	s.mu.Unlock()
}

// Publish adds an item, or updates the live item with the same dedupe key.
// An update keeps a delivered notification unless it requests a notify time
// that is still ahead and later than that delivery. An item whose dedupe key the user deleted is
// rejected with ErrDismissed.
func (s *Store) Publish(in Item) (Item, error) {
	return s.PublishFrom(in, nil)
}

// PublishFrom checks the version used to draft an update under the same lock
// as the write. A nil base is an ordinary upsert.
func (s *Store) PublishFrom(in Item, base *Item) (Item, error) {
	s.mu.Lock()
	now := s.now()
	index := -1
	if key := strings.TrimSpace(in.DedupeKey); key != "" {
		index = slices.IndexFunc(s.items, func(old Item) bool { return old.DedupeKey == key && !old.expired(now) })
		if index >= 0 {
			in.Kind = s.items[index].KindOrDefault()
		}
	}
	item, err := normalize(in, now)
	if err == nil && item.DedupeKey != "" && s.dismissedKey(item.DedupeKey, now) {
		err = ErrDismissed
	}
	if err != nil {
		s.mu.Unlock()
		return Item{}, err
	}
	next := slices.Clone(s.items)
	if base != nil && (index < 0 || !next[index].sameVersion(*base)) {
		s.mu.Unlock()
		return Item{}, ErrChanged
	}
	if index >= 0 {
		old := next[index]
		item.ID, item.CreatedAt = old.ID, old.CreatedAt
		item.KeepClassification(old)
		item.revision = old.revision + 1
		if item.Emoji == "" {
			item.Emoji = old.Emoji
		}
		// Only a requested time still ahead reschedules a delivered item; a
		// past one, even after the delivery, is the matter already notified.
		requested := in.NotifyAt.After(now) && (old.Notification.At == nil || in.NotifyAt.After(*old.Notification.At))
		keepDiscovery := old.DiscoveryNotificationBlocked() || (old.Kind == KindDiscovery && s.feedback[old.ID].Value == Dislike)
		if keepDiscovery || (old.Delivered() && !requested) {
			item.NotifyAt, item.Notification = old.NotifyAt, old.Notification
		}
		next[index] = item
	} else {
		item.ID = "feed_" + uuid.NewString()
		if item.Kind == KindDiscovery && in.Notification.Status == NotifySkipped && in.Notification.Reason == SkipDiscoveryLimit {
			at := now.UTC()
			item.Notification = Notification{Status: NotifySkipped, At: &at, Reason: SkipDiscoveryLimit}
		}
		next = append(next, item)
	}
	feedback := s.feedback
	if record, ok := feedback[item.ID]; ok {
		feedback = maps.Clone(feedback)
		feedback[item.ID] = record.withItemMetadata(item)
	}
	err = s.commitFeedback(s.pruned(next), s.dismissed, feedback)
	s.mu.Unlock()
	if err != nil {
		return Item{}, err
	}
	s.changed()
	return item, nil
}

func (it Item) sameVersion(base Item) bool {
	return it.ID == base.ID && it.revision == base.revision && it.UpdatedAt.Equal(base.UpdatedAt)
}

// Validate reports whether Publish would accept the item at the given time.
func Validate(in Item, now time.Time) error {
	_, err := normalize(in, now)
	return err
}

// Revise replaces the title and body of an item, as after a refresh before
// its notification, keeping its identity, sources and notification state.
// base is the version the revision was made from; ErrChanged reports that the
// stored item has been updated since.
func (s *Store) Revise(base Item, title, body string) (Item, error) {
	s.mu.Lock()
	now := s.now()
	index := slices.IndexFunc(s.items, func(it Item) bool { return it.ID == base.ID })
	if index < 0 {
		s.mu.Unlock()
		return Item{}, fmt.Errorf("feed item %s not found", base.ID)
	}
	revised := s.items[index]
	if !revised.sameVersion(base) {
		s.mu.Unlock()
		return Item{}, ErrChanged
	}
	revised.Title, revised.Body = strings.TrimSpace(title), strings.TrimSpace(body)
	revised.UpdatedAt = now
	revised.revision++
	if err := validateContent(revised); err != nil {
		s.mu.Unlock()
		return Item{}, err
	}
	next := slices.Clone(s.items)
	next[index] = revised
	err := s.commit(next, s.dismissed)
	s.mu.Unlock()
	if err != nil {
		return Item{}, err
	}
	s.changed()
	return revised, nil
}

func validateContent(item Item) error {
	switch {
	case item.Title == "" || utf8.RuneCountInString(item.Title) > MaxTitleRunes:
		return fmt.Errorf("title must be 1..%d characters", MaxTitleRunes)
	case item.Body == "" || utf8.RuneCountInString(item.Body) > MaxBodyRunes:
		return fmt.Errorf("body must be 1..%d characters", MaxBodyRunes)
	}
	return nil
}

func normalize(in Item, now time.Time) (Item, error) {
	item := Item{
		Title:               strings.TrimSpace(in.Title),
		Body:                strings.TrimSpace(in.Body),
		Emoji:               SingleEmoji(in.Emoji),
		Kind:                in.KindOrDefault(),
		FeedbackTopic:       strings.TrimSpace(in.FeedbackTopic),
		Priority:            strings.TrimSpace(in.Priority),
		DedupeKey:           strings.TrimSpace(in.DedupeKey),
		Sources:             slices.Clone(in.Sources),
		ExpiresAt:           in.ExpiresAt,
		NotifyAt:            in.NotifyAt,
		RefreshBeforeNotify: in.RefreshBeforeNotify,
		Trigger:             in.Trigger,
		RunID:               in.RunID,
		CreatedAt:           now,
		UpdatedAt:           now,
		Notification:        Notification{Status: NotifyPending},
	}
	if err := validateContent(item); err != nil {
		return Item{}, err
	}
	switch {
	case utf8.RuneCountInString(item.DedupeKey) > maxDedupeKeyRunes:
		return Item{}, fmt.Errorf("dedupe_key exceeds %d characters", maxDedupeKeyRunes)
	case len(item.Sources) == 0 || len(item.Sources) > MaxSources:
		return Item{}, fmt.Errorf("an item needs 1..%d sources", MaxSources)
	}
	if item.Priority == "" {
		item.Priority = PriorityNormal
	}
	if item.Priority != PriorityNormal && item.Priority != PriorityHigh {
		return Item{}, fmt.Errorf("priority must be %s or %s", PriorityNormal, PriorityHigh)
	}
	if item.Kind != KindOrdinary && item.Kind != KindDiscovery {
		return Item{}, fmt.Errorf("unknown kind %q", item.Kind)
	}
	if item.FeedbackTopic == "" {
		item.FeedbackTopic = Unclassified
	}
	if !ValidTopic(item.Kind, item.FeedbackTopic) {
		return Item{}, fmt.Errorf("invalid feedback_topic %q for %s", item.FeedbackTopic, item.Kind)
	}
	for _, source := range item.Sources {
		if !slices.Contains(sourceTypes, source.Type) {
			return Item{}, fmt.Errorf("unknown source type %q", source.Type)
		}
	}
	if item.ExpiresAt != nil {
		expires := item.ExpiresAt.UTC()
		if !expires.After(now) {
			return Item{}, errors.New("expires_at must be in the future")
		}
		item.ExpiresAt = &expires
	}
	if item.NotifyAt.Before(now) {
		item.NotifyAt = now
	}
	item.NotifyAt = item.NotifyAt.UTC()
	if item.ExpiresAt != nil && !item.NotifyAt.Before(*item.ExpiresAt) {
		if item.Kind != KindDiscovery {
			return Item{}, errors.New("notify_at must be before expires_at")
		}
		// The board chooses the discovery window. A live item can still be
		// read in the feed even if it expires before that window opens.
		at := now.UTC()
		item.NotifyAt = at
		item.Notification = Notification{Status: NotifySkipped, At: &at, Reason: skipDiscoveryExpiry}
	}
	return item, nil
}

// List returns live items newest first. A cursor carries both ordering fields
// so the previous page's last item can expire or be deleted between requests.
func (s *Store) List(limit int, before string) (items []Item, next string) {
	return s.Snapshot().List(limit, before)
}

// Snapshot reads live items and feedback together, including votes on removed items.
func (s *Store) Snapshot() Snapshot {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	live := make([]Item, 0, len(s.items))
	for _, it := range s.items {
		if !it.expired(now) {
			live = append(live, it)
		}
	}
	slices.SortFunc(live, newestFirst)
	return Snapshot{Items: live, feedback: retainedFeedback(s.feedback, live, now), now: now}
}

func (s Snapshot) List(limit int, before string) (items []Item, next string) {
	live := s.Items
	start := 0
	if stamp, id, ok := strings.Cut(before, "~"); ok {
		at, err := time.Parse(time.RFC3339Nano, stamp)
		if err != nil || id == "" {
			return []Item{}, ""
		}
		var found bool
		start, found = slices.BinarySearchFunc(live, Item{CreatedAt: at, ID: id}, newestFirst)
		if found {
			start++
		}
	} else if before != "" {
		// Older clients can still pass a live item ID.
		i := slices.IndexFunc(live, func(it Item) bool { return it.ID == before })
		if i < 0 {
			return []Item{}, ""
		}
		start = i + 1
	}
	if limit <= 0 {
		limit = 20
	}
	end := min(len(live), start+limit)
	items = slices.Clone(live[start:end])
	if end < len(live) && len(items) > 0 {
		last := items[len(items)-1]
		next = last.CreatedAt.UTC().Format(time.RFC3339Nano) + "~" + last.ID
	}
	return items, next
}

func (s *Store) Get(id string) (Item, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	i := slices.IndexFunc(s.items, func(it Item) bool { return it.ID == id })
	if i < 0 || s.items[i].expired(s.now()) {
		return Item{}, false
	}
	return s.items[i], true
}

// Delete removes one item at the user's request, remembers it as dismissed
// and reports whether it existed.
func (s *Store) Delete(id string) (bool, error) {
	s.mu.Lock()
	i := slices.IndexFunc(s.items, func(it Item) bool { return it.ID == id })
	if i < 0 {
		s.mu.Unlock()
		return false, nil
	}
	now := s.now()
	dismissed := s.prunedDismissals(append(slices.Clone(s.dismissed), dismissalOf(s.items[i], now)))
	feedback := maps.Clone(s.feedback)
	delete(feedback, id)
	err := s.commitFeedback(slices.Delete(slices.Clone(s.items), i, i+1), dismissed, feedback)
	s.mu.Unlock()
	if err != nil {
		return false, err
	}
	s.changed()
	return true, nil
}

// RemoveFrom removes a live item when it still matches base, without recording
// a user dismissal. ErrChanged reports that the item was updated meanwhile.
// Missing or already-expired items succeed with removed=false.
func (s *Store) RemoveFrom(base Item) (bool, error) {
	s.mu.Lock()
	now := s.now()
	i := slices.IndexFunc(s.items, func(it Item) bool { return it.ID == base.ID })
	if i < 0 || s.items[i].expired(now) {
		s.mu.Unlock()
		return false, nil
	}
	if !s.items[i].sameVersion(base) {
		s.mu.Unlock()
		return false, ErrChanged
	}
	err := s.commit(slices.Delete(slices.Clone(s.items), i, i+1), s.dismissed)
	s.mu.Unlock()
	if err != nil {
		return false, err
	}
	s.changed()
	return true, nil
}

// DismissAll removes every item at the user's request and remembers each as
// dismissed.
func (s *Store) DismissAll() error {
	s.mu.Lock()
	now := s.now()
	dismissed := slices.Clone(s.dismissed)
	for _, it := range s.pruned(s.items) {
		dismissed = append(dismissed, dismissalOf(it, now))
	}
	err := s.commit(nil, s.prunedDismissals(dismissed))
	s.mu.Unlock()
	if err != nil {
		return err
	}
	s.changed()
	return nil
}

// Clear forgets every item and dismissal, as when the user's memory is reset.
func (s *Store) Clear() error {
	s.mu.Lock()
	err := s.commitFeedback(nil, nil, nil)
	s.mu.Unlock()
	if err != nil {
		return err
	}
	s.changed()
	return nil
}

// Dismissed returns the live dismissals, oldest first.
func (s *Store) Dismissed() []Dismissal {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.prunedDismissals(s.dismissed)
}

func (s *Store) dismissedKey(key string, now time.Time) bool {
	return slices.ContainsFunc(s.dismissed, func(d Dismissal) bool { return d.DedupeKey == key && d.Until.After(now) })
}

// DueNotifications returns live pending items whose notify time has come,
// high priority first and discoveries last, then by notify time.
func (s *Store) DueNotifications() []Item {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	var due []Item
	for _, it := range s.items {
		if it.Notification.Status == NotifyPending && !it.NotifyAt.After(now) && !it.expired(now) && !it.NotificationStale(now) {
			due = append(due, it)
		}
	}
	slices.SortStableFunc(due, func(a, b Item) int {
		aDiscovery, bDiscovery := a.Kind == KindDiscovery, b.Kind == KindDiscovery
		if aDiscovery != bDiscovery {
			if bDiscovery {
				return -1
			}
			return 1
		}
		if a.Priority != b.Priority {
			if a.Priority == PriorityHigh {
				return -1
			}
			return 1
		}
		return a.NotifyAt.Compare(b.NotifyAt)
	})
	return due
}

// Pending returns every live item still waiting to notify.
func (s *Store) Pending() []Item {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	var out []Item
	for _, it := range s.items {
		if it.Notification.Status == NotifyPending && !it.expired(now) && !it.NotificationStale(now) {
			out = append(out, it)
		}
	}
	return out
}

// NextNotifyAt is the earliest notify time after the given one of a live
// pending item, or zero. A zero time considers every pending item.
func (s *Store) NextNotifyAt(after time.Time) time.Time {
	var next time.Time
	for _, it := range s.Pending() {
		if it.NotifyAt.After(after) && (next.IsZero() || it.NotifyAt.Before(next)) {
			next = it.NotifyAt
		}
	}
	return next
}

// SetNotification records the notification outcome of items. A missing
// time is the current time. The outcome is kept in memory even when saving
// it fails, and the error is returned.
func (s *Store) SetNotification(ids []string, n Notification) error {
	if len(ids) == 0 {
		return nil
	}
	s.mu.Lock()
	if n.At == nil {
		at := s.now().UTC()
		n.At = &at
	}
	next := slices.Clone(s.items)
	changed := false
	for i := range next {
		if slices.Contains(ids, next[i].ID) {
			next[i].Notification = n
			changed = true
		}
	}
	var err error
	if changed {
		// The outcome already happened, such as a notification already on
		// the phone, so it holds in memory even when the write fails; the
		// next successful write persists it. Otherwise a failed write would
		// send the same items again.
		if err = s.commit(next, s.dismissed); err != nil {
			s.items = next
		}
	}
	s.mu.Unlock()
	if changed {
		s.changed()
	}
	return err
}

// Defer moves pending items to a later notify time without changing them.
func (s *Store) Defer(ids []string, at time.Time) error {
	s.mu.Lock()
	next := slices.Clone(s.items)
	changed := false
	for i := range next {
		if slices.Contains(ids, next[i].ID) && next[i].Notification.Status == NotifyPending {
			next[i].NotifyAt = at.UTC()
			changed = true
		}
	}
	var err error
	if changed {
		err = s.commit(next, s.dismissed)
	}
	s.mu.Unlock()
	if changed && err == nil {
		s.changed()
	}
	return err
}

// SkipStaleNotifications marks live pending items without expires_at whose
// notification window has passed as skipped.
func (s *Store) SkipStaleNotifications() error {
	s.mu.Lock()
	next, changed := skipStaleNotifications(s.items, s.now())
	if !changed {
		s.mu.Unlock()
		return nil
	}
	err := s.commit(next, s.dismissed)
	if err != nil {
		s.items = next
	}
	s.mu.Unlock()
	s.changed()
	return err
}

// Prune applies retention and skips stale pending notifications, reporting
// whether any item was removed or updated.
func (s *Store) Prune() (bool, error) {
	s.mu.Lock()
	now := s.now()
	pruned, skipped := skipStaleNotifications(s.pruned(s.items), now)
	dismissed := s.prunedDismissals(s.dismissed)
	removed := len(pruned) != len(s.items)
	feedback := retainedFeedback(s.feedback, pruned, now)
	if !removed && !skipped && len(dismissed) == len(s.dismissed) && len(feedback) == len(s.feedback) {
		s.mu.Unlock()
		return false, nil
	}
	err := s.commitFeedback(pruned, dismissed, feedback)
	s.mu.Unlock()
	if err != nil {
		return false, err
	}
	if !removed && !skipped {
		return false, nil
	}
	s.changed()
	return true, nil
}

func skipStaleNotifications(items []Item, now time.Time) ([]Item, bool) {
	var next []Item
	at := now.UTC()
	for i, it := range items {
		if it.expired(now) || !it.NotificationStale(now) {
			continue
		}
		if next == nil {
			next = slices.Clone(items)
		}
		next[i].Notification = Notification{
			Status: NotifySkipped,
			At:     &at,
			Reason: "notification time has passed",
		}
	}
	if next == nil {
		return items, false
	}
	return next, true
}

// prunedDismissals drops ended dismissals and keeps the newest MaxDismissed,
// oldest first.
func (s *Store) prunedDismissals(dismissed []Dismissal) []Dismissal {
	now := s.now()
	kept := make([]Dismissal, 0, len(dismissed))
	for _, d := range dismissed {
		if d.Until.After(now) {
			kept = append(kept, d)
		}
	}
	if len(kept) > MaxDismissed {
		kept = kept[len(kept)-MaxDismissed:]
	}
	return kept
}

func (s *Store) pruned(items []Item) []Item {
	now := s.now()
	kept := make([]Item, 0, len(items))
	for _, it := range items {
		if it.expired(now) {
			continue
		}
		kept = append(kept, it)
	}
	if len(kept) > MaxItems {
		slices.SortFunc(kept, newestFirst)
		kept = kept[:MaxItems]
	}
	return kept
}

func newestFirst(a, b Item) int {
	if c := b.CreatedAt.Compare(a.CreatedAt); c != 0 {
		return c
	}
	return strings.Compare(b.ID, a.ID)
}

func (s *Store) changed() {
	s.mu.Lock()
	fn := s.onChange
	s.mu.Unlock()
	if fn != nil {
		fn()
	}
}

// commit replaces memory only after the complete file is on disk.
func (s *Store) commit(items []Item, dismissed []Dismissal) error {
	return s.commitFeedback(items, dismissed, s.feedback)
}

func (s *Store) commitFeedback(items []Item, dismissed []Dismissal, feedback map[string]FeedbackRecord) error {
	feedback = retainedFeedback(feedback, items, s.now())
	if items == nil {
		items = []Item{}
	}
	if err := writeJSONAtomic(filepath.Join(s.dir, itemsFile), fileState{Version: 1, Items: items, Dismissed: dismissed, Feedback: feedback}); err != nil {
		return err
	}
	s.items, s.dismissed, s.feedback = items, dismissed, feedback
	return nil
}

func writeJSONAtomic(path string, value any) error {
	data, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		return err
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, ".feed-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if _, err = f.Write(data); err == nil {
		err = f.Sync()
	}
	if err = errors.Join(err, f.Close()); err != nil {
		return err
	}
	return os.Rename(f.Name(), path)
}
