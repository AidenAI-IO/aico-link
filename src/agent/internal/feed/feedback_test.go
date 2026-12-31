package feed

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"
)

func TestFeedbackPersistsWithoutChangingContentOrDelivery(t *testing.T) {
	s, c, dir := newTestStore(t)
	it := item("Outing")
	it.DedupeKey, it.FeedbackTopic = "outing", "weather_advice"
	it.ExpiresAt = ptr(c.now().Add(60 * 24 * time.Hour))
	it.Sources = []Source{{Type: SourceCalendar}, {Type: SourceCalendar}}
	original, err := s.Publish(it)
	if err != nil {
		t.Fatal(err)
	}
	var events int
	s.OnChange(func() { events++ })
	c.add(time.Hour)
	first := c.now()
	for range 2 {
		voted, err := s.SetFeedback(original.ID, Dislike)
		if err != nil || !original.sameVersion(voted) || voted.Notification.Status != NotifyPending || !voted.NotifyAt.Equal(original.NotifyAt) {
			t.Fatalf("vote = %+v, %v", voted, err)
		}
		c.add(time.Hour)
	}
	snapshot := s.Snapshot()
	if events != 1 || !snapshot.feedback[original.ID].At.Equal(first) {
		t.Fatalf("duplicate vote: events %d, %#v", events, snapshot.feedback)
	}
	it.Sources = []Source{{Type: SourceHealth}}
	it.FeedbackTopic = "travel_prep"
	updated, err := s.PublishFrom(it, &original)
	if err != nil || updated.FeedbackTopic != original.FeedbackTopic {
		t.Fatalf("correction: %+v, %v", updated, err)
	}
	if _, err = s.SetFeedback(original.ID, Like); err != nil {
		t.Fatal(err)
	}
	reloaded, err := Open(dir, c.now)
	if err != nil {
		t.Fatal(err)
	}
	now := reloaded.Snapshot()
	shared := []string{SourceCalendar, SourceHealth}
	if !slices.Equal(now.feedback[original.ID].RequiresSources, shared) || now.Preferences(shared[:1]) != nil || now.ModelFeedback(original.ID, shared[1:]) != "" {
		t.Fatalf("lost source constraints: %+v", now.feedback)
	}
	before, after := snapshot.Preferences(shared[:1]), now.Preferences(shared)
	if before == nil || after == nil || !slices.Equal(before.Ordinary.Less, []string{"weather_advice"}) || !slices.Equal(after.Ordinary.Prefer, []string{"weather_advice"}) {
		t.Fatalf("snapshot or changed vote: before=%+v after=%+v", before, after)
	}
	c.add(feedbackWindow)
	later := reloaded.Snapshot()
	if later.Preferences(shared) != nil || later.ModelFeedback(original.ID, shared) != "" || later.Feedback(original.ID) != Like {
		t.Fatal("old reaction should be visible only to the client")
	}
}

func TestUnclassifiedFeedbackLifetime(t *testing.T) {
	s, c, _ := newTestStore(t)
	it := item("Outing")
	it.ExpiresAt = ptr(c.now().Add(feedbackWindow + time.Hour))
	saved, err := s.Publish(it)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.SetFeedback(saved.ID, Dislike); err != nil {
		t.Fatal(err)
	}
	voted := c.now()
	for _, tc := range []struct {
		age  time.Duration
		want string
	}{
		{-time.Second, ""},
		{0, Dislike},
		{feedbackWindow - time.Second, Dislike},
		{feedbackWindow, ""},
	} {
		c.at = voted.Add(tc.age)
		snapshot := s.Snapshot()
		if got := snapshot.ModelFeedback(saved.ID, nil); got != tc.want || snapshot.Preferences(nil) != nil || snapshot.Feedback(saved.ID) != Dislike {
			t.Fatalf("age %s: model feedback = %q, want %q, preferences = %+v", tc.age, got, tc.want, snapshot.Preferences(nil))
		}
	}
	// A fresh vote is still discarded when an unclassified item expires.
	if _, err := s.SetFeedback(saved.ID, Like); err != nil {
		t.Fatal(err)
	}
	c.add(time.Hour)
	if s.Snapshot().Feedback(saved.ID) != "" {
		t.Fatal("unclassified feedback outlived its item")
	}
}

func TestFeedbackFollowsFirstConcreteTopic(t *testing.T) {
	s, c, dir := newTestStore(t)
	it := item("Outing")
	it.DedupeKey = "outing"
	it.Sources = []Source{{Type: SourceCalendar}}
	original, err := s.Publish(it)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.SetFeedback(original.ID, Like); err != nil {
		t.Fatal(err)
	}
	shared := []string{SourceCalendar, SourceLocation}
	before := s.Snapshot()
	if before.Feedback(original.ID) != Like || before.ModelFeedback(original.ID, shared) != Like || before.Preferences(shared) != nil {
		t.Fatal("unclassified feedback should reach the model only on its own item")
	}
	if before.ModelFeedback(original.ID, shared[1:]) != "" {
		t.Fatal("unclassified feedback bypassed calendar permissions")
	}

	c.add(time.Hour)
	it.FeedbackTopic = "travel_prep"
	it.Sources = []Source{{Type: SourceLocation}}
	if _, err = s.PublishFrom(it, &original); err != nil {
		t.Fatal(err)
	}
	s, err = Open(dir, c.now)
	if err != nil {
		t.Fatal(err)
	}
	after := s.Snapshot()
	prefs := after.Preferences(shared)
	if prefs == nil || prefs.Ordinary == nil || !slices.Equal(prefs.Ordinary.Prefer, []string{"travel_prep"}) || after.ModelFeedback(original.ID, shared) != Like {
		t.Fatalf("existing feedback did not count for the assigned topic: %+v", after.feedback)
	}
	if after.Preferences(shared[:1]) != nil || after.Preferences(shared[1:]) != nil {
		t.Fatal("scoring requires both the original and updated sources")
	}
	c.add(feedbackWindow - time.Hour)
	if s.Snapshot().Preferences(shared) != nil {
		t.Fatal("assigning a topic extended the feedback window")
	}
}

func TestDiscoveryFeedbackAndSkipAreAtomic(t *testing.T) {
	s, c, dir := newTestStore(t)
	it := item("Concert")
	it.DedupeKey, it.Kind, it.FeedbackTopic = "show", KindDiscovery, "live_music"
	original, err := s.Publish(it)
	if err != nil {
		t.Fatal(err)
	}
	blocked := filepath.Join(t.TempDir(), "blocked")
	if err := os.WriteFile(blocked, nil, 0600); err != nil {
		t.Fatal(err)
	}
	s.dir = blocked
	if _, err = s.SetFeedback(original.ID, Dislike); err == nil || s.Snapshot().Feedback(original.ID) != "" || len(s.DueNotifications()) != 1 {
		t.Fatal("failed write changed the feedback or the queue")
	}
	s.dir = dir
	if _, err = s.SetFeedback(original.ID, Dislike); err != nil {
		t.Fatal(err)
	}
	it.Body = "Revised schedule"
	it.Kind = "" // A correction can omit the original discovery kind.
	it.NotifyAt = c.now().Add(time.Hour)
	if _, err = s.PublishFrom(it, &original); err != nil {
		t.Fatal(err)
	}
	if len(s.Pending()) != 0 {
		t.Fatal("in-flight evaluation requeued a disliked item")
	}
}

func TestDiscoveryCorrectionAfterSkip(t *testing.T) {
	for _, op := range []string{"withdraw", "like", "reset", "delivery window"} {
		t.Run(op, func(t *testing.T) {
			s, c, dir := newTestStore(t)
			it := item("Concert")
			it.DedupeKey, it.Kind, it.FeedbackTopic = "show", KindDiscovery, "live_music"
			original, err := s.Publish(it)
			if err != nil {
				t.Fatal(err)
			}
			if op != "delivery window" {
				if _, err = s.SetFeedback(original.ID, Dislike); err != nil {
					t.Fatal(err)
				}
			}
			wantVote := ""
			switch op {
			case "withdraw":
				err = s.WithdrawFeedback(original.ID)
			case "like":
				wantVote = Like
				_, err = s.SetFeedback(original.ID, Like)
			case "reset":
				err = s.ResetFeedback()
			case "delivery window":
				c.add(PendingNotificationTTL)
				err = s.SkipStaleNotifications()
			}
			if err != nil {
				t.Fatal(err)
			}
			s, err = Open(dir, c.now)
			if err != nil {
				t.Fatal(err)
			}
			base, ok := s.Get(original.ID)
			if !ok || base.Notification.Status != NotifySkipped {
				t.Fatalf("after %s: %+v", op, base)
			}
			if vote := s.Snapshot().Feedback(original.ID); vote != wantVote {
				t.Fatalf("vote = %q, want %q", vote, wantVote)
			}
			it.Body = "New venue"
			it.NotifyAt = c.now().Add(time.Hour)
			got, err := s.PublishFrom(it, &base)
			if err != nil || got.ID != original.ID || got.Body != it.Body {
				t.Fatalf("correction: %+v, %v", got, err)
			}
			if op == "delivery window" {
				if got.Notification.Status != NotifyPending || !got.NotifyAt.Equal(it.NotifyAt) {
					t.Fatalf("missed window prevented rescheduling: %+v", got)
				}
				return
			}
			if got.Notification.Status != NotifySkipped || !got.NotifyAt.Equal(base.NotifyAt) || len(s.Pending()) != 0 {
				t.Fatalf("correction requeued a cancelled discovery: %+v", got.Notification)
			}
		})
	}
}

func TestFeedbackRetention(t *testing.T) {
	for _, op := range []string{"expire", "agent removal", "dismiss all", "delete", "reset"} {
		t.Run(op, func(t *testing.T) {
			s, c, dir := newTestStore(t)
			it := item("Event")
			it.FeedbackTopic = "schedule_assist"
			it.ExpiresAt = ptr(c.now().Add(time.Hour))
			published, err := s.Publish(it)
			if err != nil {
				t.Fatal(err)
			}
			if _, err = s.SetFeedback(published.ID, Like); err != nil {
				t.Fatal(err)
			}
			switch op {
			case "expire":
				c.add(time.Hour)
			case "agent removal":
				_, err = s.RemoveFrom(published)
			case "dismiss all":
				err = s.DismissAll()
			case "delete":
				_, err = s.Delete(published.ID)
			case "reset":
				err = s.Clear()
			}
			if err != nil {
				t.Fatal(err)
			}
			s, err = Open(dir, c.now)
			if err != nil {
				t.Fatal(err)
			}
			retained := op != "delete" && op != "reset"
			if (s.Snapshot().Preferences(nil) != nil) != retained {
				t.Fatalf("unexpected retention: %+v", s.feedback)
			}
			if _, err = s.SetFeedback(published.ID, Dislike); !errors.Is(err, ErrFeedbackTarget) {
				t.Fatalf("late vote: %v", err)
			}
			if retained {
				if err = s.WithdrawFeedback(published.ID); err != nil || s.Snapshot().Preferences(nil) != nil {
					t.Fatalf("withdraw retained: %v", err)
				}
			}
		})
	}
}

func TestFeedbackRetentionBoundsDetachedRecordsOnly(t *testing.T) {
	s, c, _ := newTestStore(t)
	it, err := s.Publish(item("Live"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.SetFeedback(it.ID, Like); err != nil {
		t.Fatal(err)
	}
	for i := 0; i <= maxDetached; i++ {
		s.feedback[fmt.Sprint(i)] = FeedbackRecord{At: c.now().Add(-time.Duration(i) * time.Hour), Kind: KindOrdinary, Topic: "info_brief", Value: Dislike}
	}
	if _, err = s.Prune(); err != nil {
		t.Fatal(err)
	}
	if len(s.feedback) != maxDetached+1 || s.feedback[fmt.Sprint(maxDetached)].Value != "" || s.feedback[it.ID].Value != Like {
		t.Fatalf("unexpected retention: %d records", len(s.feedback))
	}
	c.add(feedbackWindow)
	if _, err = s.Prune(); err != nil || len(s.feedback) != 1 || s.Snapshot().Preferences(nil) != nil {
		t.Fatalf("expiry: %v, %d records", err, len(s.feedback))
	}
}

func TestDiscoveryPreferences(t *testing.T) {
	for _, tc := range []struct {
		music, art, tech int
		overall          string
	}{
		{-4, 1, 0, ""}, {-1, -1, 0, ""}, {-2, -1, 0, "less"}, {-2, -1, 1, ""}, {-4, -1, 2, "less"},
	} {
		s := Snapshot{now: time.Now(), feedback: make(map[string]FeedbackRecord)}
		for topic, score := range map[string]int{"live_music": tc.music, "exhibitions": tc.art, "technology": tc.tech} {
			for i := min(score, 0); i < max(score, 0); i++ {
				value := Like
				if i < 0 {
					value = Dislike
				}
				s.feedback[fmt.Sprint(len(s.feedback))] = FeedbackRecord{Value: value, At: s.now, Kind: KindDiscovery, Topic: topic}
			}
		}
		got := s.Preferences(nil).Discovery
		if got.Overall != tc.overall || slices.Contains(got.Avoid, "live_music") != (tc.music <= -2) || slices.Contains(got.Less, "exhibitions") != (tc.art == -1) {
			t.Errorf("%+v: %+v", tc, got)
		}
	}
}

func TestTopicOrderAndTies(t *testing.T) {
	now := time.Now()
	s := Snapshot{now: now, feedback: map[string]FeedbackRecord{}}
	for i, topic := range []string{"travel_prep", "info_brief", "schedule_assist", "commute_traffic", "commute_traffic", "weather_advice", "weather_advice"} {
		at := now.Add(-time.Hour)
		if i == 2 {
			at = now
		}
		value := Like
		if i == 6 {
			value = Dislike
		}
		s.feedback[fmt.Sprint(i)] = FeedbackRecord{At: at, Kind: KindOrdinary, Topic: topic, Value: value}
	}
	got := s.Preferences(nil).Ordinary
	if len(got.Less) > 0 || !slices.Equal(got.Prefer, []string{"commute_traffic", "schedule_assist", "info_brief", "travel_prep"}) {
		t.Fatalf("net score, time and name order: %+v", got)
	}
}

func TestDiscoveryHintLimit(t *testing.T) {
	now := time.Now()
	s := Snapshot{now: now, feedback: map[string]FeedbackRecord{}}
	for i, topic := range discoveryTopics {
		s.feedback[topic] = FeedbackRecord{At: now.Add(-time.Duration(i) * time.Hour), Kind: KindDiscovery, Topic: topic, Value: Dislike}
	}
	got := s.Preferences(nil).Discovery
	if got.Overall != "less" || !slices.Equal(got.Less, discoveryTopics[:maxHints]) {
		t.Fatalf("expected only the most recent negative topics: %+v", got)
	}
}
