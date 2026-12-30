package feed

import (
	"cmp"
	"errors"
	"maps"
	"slices"
	"strings"
	"time"
)

const (
	Like           = "like"
	Dislike        = "dislike"
	Unclassified   = "unclassified"
	feedbackWindow = 30 * 24 * time.Hour
	maxDetached    = 100
	maxHints       = 8
)

var (
	ErrFeedbackTarget = errors.New("feed item not found or expired")
	ErrFeedbackValue  = errors.New("feedback value must be like or dislike")

	ordinaryTopics  = []string{"weather_advice", "commute_traffic", "travel_prep", "schedule_assist", "errand_logistics", "health_insight", "info_brief"}
	discoveryTopics = []string{"technology", "live_music", "exhibitions", "film_stage", "food_dining", "outdoors_travel", "sports_fitness", "reading_culture", "lifestyle_deals"}
)

// FeedbackTopics supplies the tool schema. A topic belongs to exactly one kind,
// except for the explicit fallback.
func FeedbackTopics(kind string) []string {
	if kind == KindDiscovery {
		return slices.Concat(discoveryTopics, []string{Unclassified})
	}
	return slices.Concat(ordinaryTopics, []string{Unclassified})
}

func ValidTopic(kind, topic string) bool {
	switch kind {
	case KindOrdinary:
		return topic == Unclassified || slices.Contains(ordinaryTopics, topic)
	case KindDiscovery:
		return topic == Unclassified || slices.Contains(discoveryTopics, topic)
	}
	return false
}

// KeepClassification preserves the first concrete topic, including one
// assigned to a previously unclassified item during this review.
func (it *Item) KeepClassification(old Item) {
	it.Kind = old.KindOrDefault()
	if old.FeedbackTopic != "" && old.FeedbackTopic != Unclassified {
		it.FeedbackTopic = old.FeedbackTopic
	}
}

type FeedbackRecord struct {
	Value           string    `json:"value"`
	At              time.Time `json:"at"`
	Kind            string    `json:"kind"`
	Topic           string    `json:"topic"`
	RequiresSources []string  `json:"requires_sources,omitempty"`
}

func (r FeedbackRecord) withItemMetadata(item Item) FeedbackRecord {
	r.Kind, r.Topic = item.Kind, item.FeedbackTopic
	sources := slices.Clone(r.RequiresSources)
	for _, source := range item.Sources {
		switch source.Type {
		case SourceCalendar, SourceHealth, SourceLocation:
			sources = append(sources, source.Type)
		}
	}
	slices.Sort(sources)
	r.RequiresSources = slices.Compact(sources)
	return r
}

func (r FeedbackRecord) current(now time.Time) bool {
	return (r.Value == Like || r.Value == Dislike) &&
		!r.At.After(now) && now.Sub(r.At) < feedbackWindow
}

func (r FeedbackRecord) scorable(now time.Time) bool {
	return r.current(now) && r.Topic != Unclassified && ValidTopic(r.Kind, r.Topic)
}

func (r FeedbackRecord) permitted(shared []string) bool {
	for _, source := range r.RequiresSources {
		if !slices.Contains(shared, source) {
			return false
		}
	}
	return true
}

// An expired item may disappear on a read before the next regular prune.
// Bound the detached pool independently of the live items. Permission changes
// affect scoring, never retention.
func retainedFeedback(records map[string]FeedbackRecord, items []Item, now time.Time) map[string]FeedbackRecord {
	if len(records) == 0 {
		return nil
	}
	kept := make(map[string]FeedbackRecord, len(records))
	for _, it := range items {
		if r, ok := records[it.ID]; ok && !it.expired(now) {
			kept[it.ID] = r
		}
	}
	var detached []string
	for id, r := range records {
		if _, live := kept[id]; !live && r.scorable(now) {
			detached = append(detached, id)
		}
	}
	if len(detached) > maxDetached {
		slices.SortFunc(detached, func(a, b string) int {
			return cmp.Or(records[b].At.Compare(records[a].At), strings.Compare(a, b))
		})
		detached = detached[:maxDetached]
	}
	for _, id := range detached {
		kept[id] = records[id]
	}
	return kept
}

// Snapshot holds a consistent view for one evaluation or HTTP request.
// Committed feedback maps and their source lists are never modified in place.
type Snapshot struct {
	Items    []Item
	feedback map[string]FeedbackRecord
	now      time.Time
}

// Feedback returns the current UI selection, including older reactions that
// no longer influence evaluations.
func (s Snapshot) Feedback(id string) string {
	return s.feedback[id].Value
}

// ModelFeedback returns feedback for the item itself, even without a topic.
func (s Snapshot) ModelFeedback(id string, shared []string) string {
	r := s.feedback[id]
	if r.current(s.now) && r.permitted(shared) {
		return r.Value
	}
	return ""
}

// SetFeedback stores one choice per live item. It never advances the content
// revision, so an in-flight correction can still commit against the same ID.
func (s *Store) SetFeedback(id, value string) (Item, error) {
	if value != Like && value != Dislike {
		return Item{}, ErrFeedbackValue
	}
	s.mu.Lock()
	now := s.now().UTC()
	i := slices.IndexFunc(s.items, func(it Item) bool { return it.ID == id })
	if i < 0 || s.items[i].expired(now) {
		s.mu.Unlock()
		return Item{}, ErrFeedbackTarget
	}
	it := s.items[i]
	record := s.feedback[id]
	if record.Value == value {
		s.mu.Unlock()
		return it, nil
	}
	record.Value, record.At = value, now
	next := maps.Clone(s.feedback)
	if next == nil {
		next = make(map[string]FeedbackRecord)
	}
	next[id] = record.withItemMetadata(it)
	items := s.items
	if it.Kind == KindDiscovery && value == Dislike && it.Notification.Status == NotifyPending {
		// Keep the cancellation in delivery history independently of the vote.
		it.Notification = Notification{Status: NotifySkipped, At: &now, Reason: skipCancelledByUser}
		items = slices.Clone(items)
		items[i] = it
	}
	err := s.commitFeedback(items, s.dismissed, next)
	s.mu.Unlock()
	if err != nil {
		return Item{}, err
	}
	s.changed()
	return it, nil
}

// WithdrawFeedback also accepts a retained record after its item expires.
func (s *Store) WithdrawFeedback(id string) error {
	s.mu.Lock()
	now := s.now()
	next := retainedFeedback(s.feedback, s.items, now)
	if _, ok := next[id]; !ok {
		live := slices.ContainsFunc(s.items, func(it Item) bool { return it.ID == id && !it.expired(now) })
		s.mu.Unlock()
		if !live {
			return ErrFeedbackTarget
		}
		return nil
	}
	delete(next, id)
	err := s.commitFeedback(s.items, s.dismissed, next)
	s.mu.Unlock()
	if err == nil {
		s.changed()
	}
	return err
}

// ResetFeedback preserves items, delivery history and dismissals.
func (s *Store) ResetFeedback() error {
	s.mu.Lock()
	if len(s.feedback) == 0 {
		s.mu.Unlock()
		return nil
	}
	err := s.commitFeedback(s.items, s.dismissed, nil)
	s.mu.Unlock()
	if err == nil {
		s.changed()
	}
	return err
}
