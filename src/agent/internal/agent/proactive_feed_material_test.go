package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"aico-agent/internal/agent/contextmanager"
	"aico-agent/internal/agent/messages"
	"aico-agent/internal/agenttask"
	"aico-agent/internal/feed"
	"aico-agent/internal/routines"

	"github.com/tmc/langchaingo/llms"
	langtools "github.com/tmc/langchaingo/tools"
)

type fakeFeedPhone struct {
	apps  []string
	data  map[string]map[string]any
	fail  map[string]error
	calls []string
	// unreported: the App has not reported since it reconnected.
	unreported bool
}

func (f *fakeFeedPhone) CompanionAppFacts() CompanionFacts {
	return CompanionFacts{Known: true, Current: !f.unreported, ConnectedApps: f.apps}
}

func (f *fakeFeedPhone) Read(_ context.Context, command string, _ any, _ time.Duration) (map[string]any, error) {
	f.calls = append(f.calls, command)
	if err := f.fail[command]; err != nil {
		return nil, err
	}
	return f.data[command], nil
}

func feedRequest(now time.Time) feedCollectRequest {
	return feedCollectRequest{now: now, trigger: feedTriggerScheduled}
}

func TestFeedMaterialIncludesUnclassifiedFeedbackOnlyOnItsItem(t *testing.T) {
	h := newFeedHarness(t)
	saved, err := h.store.Publish(stagedFeedItem("Outing"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.service.SetFeedback(saved.ID, feed.Dislike); err != nil {
		t.Fatal(err)
	}
	h.evaluate = func(_ context.Context, work *feedAgentRun) error {
		data, err := json.Marshal(work.material)
		if err != nil {
			t.Fatal(err)
		}
		var input struct {
			Items []struct {
				ID       string `json:"id"`
				Topic    string `json:"feedback_topic"`
				Feedback string `json:"feedback"`
			} `json:"existing_feed_items"`
			Preferences json.RawMessage `json:"feed_preferences"`
		}
		if err := json.Unmarshal(data, &input); err != nil {
			t.Fatal(err)
		}
		if len(input.Items) != 1 || input.Items[0].ID != saved.ID || input.Items[0].Topic != feed.Unclassified ||
			input.Items[0].Feedback != feed.Dislike || input.Preferences != nil {
			t.Fatalf("expected a per-item dislike without topic preferences: %s", data)
		}
		return nil
	}
	h.service.evaluateOnce(context.Background())
	if h.evals != 1 {
		t.Fatal("expected one feed evaluation")
	}
}

func TestFeedCollectorReadsConversationAfterCursor(t *testing.T) {
	folder := filepath.Join(t.TempDir(), "session")
	manager, err := contextmanager.NewContextManager(folder, "system")
	if err != nil {
		t.Fatal(err)
	}
	base := time.Date(2026, 12, 21, 9, 0, 0, 0, time.UTC)
	long := strings.Repeat("长", feedReplyRunes+50)
	if _, err := manager.AppendMessagesWithResult([]messages.Message{
		{Role: messages.MessageRoleUser, Content: "Book a table for Friday", Timestamp: base},
		{Role: messages.MessageRoleToolCall, Timestamp: base.Add(time.Second)},
		{Role: messages.MessageRoleAssistant, Content: "Booked for 19:00 at Lotus", Timestamp: base.Add(2 * time.Second)},
		{Role: messages.MessageRoleUser, Content: scheduledTaskPrompt(routines.Routine{ID: "r1", Task: "Remind me"}), Timestamp: base.Add(3 * time.Second)},
		{Role: messages.MessageRoleAssistant, Content: "Reminder sent", Timestamp: base.Add(4 * time.Second)},
		{Role: messages.MessageRoleUser, Content: "Scheduled task backup is due (scheduled for tomorrow). Explain this", Timestamp: base.Add(5 * time.Second)},
		{Role: messages.MessageRoleAssistant, Content: long, Timestamp: base.Add(6 * time.Second)},
	}); err != nil {
		t.Fatal(err)
	}
	collector := feedCollector{folders: []string{folder}, location: time.UTC}
	first, err := collector.collect(context.Background(), feedRequest(base.Add(time.Hour)))
	if err != nil {
		t.Fatal(err)
	}
	got := make([]string, 0, len(first.Conversation))
	for _, turn := range first.Conversation {
		got = append(got, turn.Role+":"+turn.Text)
	}
	want := []string{
		"user:Book a table for Friday",
		"assistant:Booked for 19:00 at Lotus",
		"user:Scheduled task backup is due (scheduled for tomorrow). Explain this",
		"assistant:" + truncateRunes(long, feedReplyRunes),
	}
	if strings.Join(got, "|") != strings.Join(want, "|") || !first.hasNew() {
		t.Fatalf("conversation = %q, want %q (scheduled task turns and tool calls left out)", got, want)
	}
	req := feedRequest(base.Add(time.Hour))
	req.previous = first.progress
	second, err := collector.collect(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	if len(second.Conversation) != 0 || second.hasNew() {
		t.Fatalf("second collect = %+v reasons=%v", second.Conversation, second.newReasons)
	}
	// A review can finish after the scheduled prompt but before its reply.
	req.previous.Cursors[folder] = base.Add(3 * time.Second).Format(time.RFC3339Nano)
	split, err := collector.collect(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(split.Conversation, first.Conversation[2:]) {
		t.Fatalf("scheduled reply crossed the cursor: %+v", split.Conversation)
	}
}

func TestFeedCollectorReadsMessagesCompactionDropped(t *testing.T) {
	folder := filepath.Join(t.TempDir(), "session")
	manager, err := contextmanager.NewContextManager(folder, "system")
	if err != nil {
		t.Fatal(err)
	}
	// The revision is created now, so the messages lie before it.
	base := time.Now().UTC().Add(-time.Hour)
	message := func(role messages.MessageRole, text string, minute int) messages.Message {
		return messages.Message{Role: role, Content: text, Timestamp: base.Add(time.Duration(minute) * time.Minute)}
	}
	kept := message(messages.MessageRoleUser, "And a taxi", 3)
	if _, err := manager.AppendMessagesWithResult([]messages.Message{
		message(messages.MessageRoleUser, "Already evaluated", 0),
		message(messages.MessageRoleUser, "Book a table for Friday", 1),
		message(messages.MessageRoleAssistant, "Booked", 2),
		kept,
	}); err != nil {
		t.Fatal(err)
	}
	parent := manager.GetSessionID()
	revision, err := contextmanager.NewContextManagerRevisionFromMessageList(manager, []messages.Message{
		{Role: messages.MessageRoleUser, Content: "summary", CompactionSummary: true}, kept,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := manager.Activate(revision); err != nil {
		t.Fatal(err)
	}
	if _, err := manager.AppendMessagesWithResult([]messages.Message{message(messages.MessageRoleAssistant, "Taxi booked", 4)}); err != nil {
		t.Fatal(err)
	}
	req := feedRequest(base.Add(2 * time.Hour))
	req.previous.Cursors = map[string]string{folder: base.Format(time.RFC3339Nano)}
	collector := feedCollector{folders: []string{folder}, location: time.UTC}
	for _, name := range []string{parent + ".jsonl", revision.GetSessionID() + ".meta.json"} {
		path := filepath.Join(folder, name)
		original, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("{"), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := collector.collect(context.Background(), req); err == nil {
			t.Errorf("accepted incomplete history with unreadable %s", name)
		}
		if err := os.WriteFile(path, original, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	m, err := collector.collect(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, turn := range m.Conversation {
		got = append(got, turn.Text)
	}
	if want := "Book a table for Friday|Booked|And a taxi|Taxi booked"; strings.Join(got, "|") != want {
		t.Fatalf("conversation = %q, want %q", got, want)
	}
}

func TestFeedCollectorAssistantRepliesAloneAreNotNew(t *testing.T) {
	folder := filepath.Join(t.TempDir(), "session")
	manager, err := contextmanager.NewContextManager(folder, "system")
	if err != nil {
		t.Fatal(err)
	}
	base := time.Date(2026, 12, 21, 9, 0, 0, 0, time.UTC)
	if _, err := manager.AppendMessagesWithResult([]messages.Message{
		{Role: messages.MessageRoleAssistant, Content: "Good morning", Timestamp: base},
	}); err != nil {
		t.Fatal(err)
	}
	m, err := feedCollector{folders: []string{folder}, location: time.UTC}.collect(context.Background(), feedRequest(base.Add(time.Hour)))
	if err != nil {
		t.Fatal(err)
	}
	if m.hasNew() {
		t.Fatalf("assistant-only conversation counted as new: %v", m.newReasons)
	}
}

func TestFeedCollectorKeepsLatestUserMessagesWithTheirReplies(t *testing.T) {
	folder := filepath.Join(t.TempDir(), "session")
	manager, err := contextmanager.NewContextManager(folder, "system")
	if err != nil {
		t.Fatal(err)
	}
	base := time.Date(2026, 12, 21, 9, 0, 0, 0, time.UTC)
	var list []messages.Message
	for i := range feedMessageLimit + 5 {
		at := base.Add(time.Duration(i) * time.Minute)
		list = append(list,
			messages.Message{Role: messages.MessageRoleUser, Content: fmt.Sprintf("question %d", i), Timestamp: at},
			messages.Message{Role: messages.MessageRoleAssistant, Content: fmt.Sprintf("answer %d", i), Timestamp: at.Add(time.Second)},
		)
	}
	if _, err := manager.AppendMessagesWithResult(list); err != nil {
		t.Fatal(err)
	}
	m, err := feedCollector{folders: []string{folder}, location: time.UTC}.collect(context.Background(), feedRequest(base.Add(2*time.Hour)))
	if err != nil {
		t.Fatal(err)
	}
	if len(m.Conversation) != 2*feedMessageLimit || m.Conversation[0].Text != "question 5" || m.Conversation[len(m.Conversation)-1].Text != fmt.Sprintf("answer %d", feedMessageLimit+4) {
		t.Fatalf("kept %d turns from %q to %q", len(m.Conversation), m.Conversation[0].Text, m.Conversation[len(m.Conversation)-1].Text)
	}
}

func TestFeedCollectorClassifiesReplyAcrossCompactionAtMessageLimit(t *testing.T) {
	for _, tc := range []struct {
		name      string
		prompt    string
		keepReply bool
	}{
		{"scheduled", scheduledTaskPrompt(routines.Routine{ID: "r1", Task: "Check the train"}), false},
		{"ordinary", "Check the train", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			folder := t.TempDir()
			manager, err := contextmanager.NewContextManager(folder, "system")
			if err != nil {
				t.Fatal(err)
			}
			cursor := time.Now().UTC().Add(-time.Hour)
			reply := messages.Message{Role: messages.MessageRoleAssistant, Content: "Train on time", Timestamp: cursor.Add(time.Second)}
			if err := manager.AppendMessages([]messages.Message{
				{Role: messages.MessageRoleUser, Content: tc.prompt, Timestamp: cursor}, reply,
			}); err != nil {
				t.Fatal(err)
			}
			// Compaction kept the reply but summarized its prompt.
			revision, err := contextmanager.NewContextManagerRevisionFromMessageList(manager, []messages.Message{
				{Role: messages.MessageRoleUser, Content: "summary", CompactionSummary: true}, reply,
			})
			if err != nil {
				t.Fatal(err)
			}
			if err := manager.Activate(revision); err != nil {
				t.Fatal(err)
			}
			var batch []messages.Message
			var want []string
			if tc.keepReply {
				want = append(want, reply.Content)
			}
			for i := range feedMessageLimit {
				text := fmt.Sprintf("question %d", i)
				want = append(want, text)
				batch = append(batch, messages.Message{Role: messages.MessageRoleUser, Content: text, Timestamp: cursor.Add(time.Duration(i+2) * time.Second)})
			}
			if err := manager.AppendMessages(batch); err != nil {
				t.Fatal(err)
			}
			req := feedRequest(time.Now())
			req.previous.Cursors = map[string]string{folder: cursor.Format(time.RFC3339Nano)}
			m, err := feedCollector{folders: []string{folder}}.collect(context.Background(), req)
			if err != nil {
				t.Fatal(err)
			}
			var got []string
			for _, turn := range m.Conversation {
				got = append(got, turn.Text)
			}
			if !slices.Equal(got, want) {
				t.Fatalf("conversation = %q, want %q", got, want)
			}
		})
	}
}

func TestProactiveFeedDiscoveryDocumentChanges(t *testing.T) {
	h := newFeedHarness(t)
	docs := newMemoryDocStore(t.TempDir())
	collector := feedCollector{docs: docs, location: time.UTC}
	h.service.gather = func(ctx context.Context, _ Config, req feedCollectRequest) (*feedMaterial, error) {
		return collector.collect(ctx, req)
	}
	if _, err := docs.AddEntry("user.md", "Enjoys jazz", "test", "test"); err != nil {
		t.Fatal(err)
	}
	deadline, err := docs.AddEntry("now.md", "Register by Friday", "test", "test")
	if err != nil {
		t.Fatal(err)
	}
	h.service.evaluateOnce(context.Background()) // Full review sets the baseline.
	check := func(want ...string) {
		t.Helper()
		// Exercise repeated regular checks within one full evaluation interval.
		h.clock.add(time.Hour)
		calls := h.evals
		h.evaluate = func(_ context.Context, work *feedAgentRun) error {
			if work.material.FullEvaluation {
				t.Fatal("expected a regular check")
			}
			input, err := json.Marshal(work.material)
			if err != nil {
				t.Fatal(err)
			}
			var review struct {
				Profile string   `json:"user_md"`
				Changes []string `json:"document_changes"`
			}
			if err := json.Unmarshal(input, &review); err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(review.Profile, "Enjoys jazz") || !slices.Equal(review.Changes, want) || work.material.DiscoveryOpen != (len(want) > 0) {
				t.Fatalf("regular review: profile=%q changes=%q want=%q discovery=%t", review.Profile, review.Changes, want, work.material.DiscoveryOpen)
			}
			return nil
		}
		h.service.evaluateOnce(context.Background())
		if h.evals != calls+1 {
			t.Fatal("a document edit should trigger a regular review")
		}
	}
	updated, _, err := docs.ReplaceEntry("now.md", deadline, "Register by Monday", "test", "test")
	if err != nil {
		t.Fatal(err)
	}
	check("- Register by Monday")
	pottery, err := docs.AddEntry("user.md", "Learning pottery", "test", "test")
	if err != nil {
		t.Fatal(err)
	}
	check("- Learning pottery")
	if _, _, err := docs.ReplaceEntry("now.md", pottery, "Learning pottery", "test", "test"); err != nil {
		t.Fatal(err)
	}
	check() // Moving an existing interest between documents adds no evidence.
	if _, err := docs.DeleteEntry(updated); err != nil {
		t.Fatal(err)
	}
	check()

	// An older installation has a combined signature but no line fingerprints.
	legacy := h.state()
	legacy.DocumentLines = nil
	h.saveState(legacy)
	if _, err := docs.AddEntry("now.md", "Meet on Saturday", "test", "test"); err != nil {
		t.Fatal(err)
	}
	check()
	if _, err := docs.AddEntry("now.md", "Started fencing", "test", "test"); err != nil {
		t.Fatal(err)
	}
	check("- Started fencing")
}

func TestFeedCollectorReportsNewRecordsAndExpiringFacts(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	longTerm := NewLongTermMemoryStore(filepath.Join(dir, "long_term"))
	temporary := NewLongTermMemoryStore(filepath.Join(dir, "temporary"))
	now := time.Now().UTC()
	if _, err := longTerm.AddMemory(ctx, MemoryItem{ID: "trip", Type: "fact", Content: "Flying to Tokyo on Friday.", EvidenceExcerpts: []string{"e"}}); err != nil {
		t.Fatal(err)
	}
	if _, err := temporary.AddMemory(ctx, MemoryItem{ID: "parcel", Type: "fact", Content: "Parcel arrives tomorrow.", ExpiresAt: now.Add(24 * time.Hour).Format(time.RFC3339), EvidenceExcerpts: []string{"e"}}); err != nil {
		t.Fatal(err)
	}
	collector := feedCollector{longTerm: longTerm, temporary: temporary, location: time.UTC}
	first, err := collector.collect(ctx, feedRequest(now))
	if err != nil {
		t.Fatal(err)
	}
	if len(first.MemoryChanges) != 1 || !first.MemoryChanges[0].New || len(first.NotificationFacts) != 1 {
		t.Fatalf("first = %+v / %+v", first.MemoryChanges, first.NotificationFacts)
	}
	req := feedRequest(now)
	req.previous = first.progress
	second, err := collector.collect(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	if second.hasNew() || len(second.MemoryChanges) != 0 {
		t.Fatalf("second = %+v reasons=%v", second.MemoryChanges, second.newReasons)
	}
	// A fact expiring within 48 hours stays visible as context, not as new.
	if len(second.NotificationFacts) != 1 || second.NotificationFacts[0].New {
		t.Fatalf("facts = %+v", second.NotificationFacts)
	}
}

func TestFeedCollectorKeepsRecordsOverTheLimitNewForTheNextEvaluation(t *testing.T) {
	ctx := context.Background()
	longTerm := NewLongTermMemoryStore(filepath.Join(t.TempDir(), "long_term"))
	total := feedRecordChangeLimit + 5
	for i := range total {
		if _, err := longTerm.AddMemory(ctx, MemoryItem{ID: fmt.Sprintf("m%02d", i), Type: "fact", Content: fmt.Sprintf("Plan number %d.", i), EvidenceExcerpts: []string{"e"}}); err != nil {
			t.Fatal(err)
		}
	}
	collector := feedCollector{longTerm: longTerm, location: time.UTC}
	now := time.Now().UTC()
	first, err := collector.collect(ctx, feedRequest(now))
	if err != nil {
		t.Fatal(err)
	}
	if len(first.MemoryChanges) != feedRecordChangeLimit || !first.truncated {
		t.Fatalf("first shows %d records truncated=%t", len(first.MemoryChanges), first.truncated)
	}
	shown := map[string]bool{}
	for _, record := range first.MemoryChanges {
		shown[record.ID] = true
	}
	req := feedRequest(now)
	req.previous = first.progress
	second, err := collector.collect(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	if len(second.MemoryChanges) != total-feedRecordChangeLimit || !second.hasNew() || second.truncated {
		t.Fatalf("second shows %d records reasons=%v truncated=%t", len(second.MemoryChanges), second.newReasons, second.truncated)
	}
	for _, record := range second.MemoryChanges {
		if shown[record.ID] || !record.New {
			t.Fatalf("second shows %+v again or not as new", record)
		}
	}
}

func TestFeedCollectorReachesEveryMemoryHoweverItRanks(t *testing.T) {
	ctx := context.Background()
	longTerm := NewLongTermMemoryStore(filepath.Join(t.TempDir(), "long_term"))
	const total = 210
	remaining := make(map[string]bool, total)
	for i := range total {
		id, err := longTerm.AddMemory(ctx, MemoryItem{ID: fmt.Sprintf("m%03d", i), Type: "fact", Content: fmt.Sprintf("Saved plan number %d.", i), EvidenceExcerpts: []string{"e"}})
		if err != nil {
			t.Fatal(err)
		}
		remaining[id] = true
	}
	collector := feedCollector{longTerm: longTerm, location: time.UTC}
	req := feedRequest(time.Now().UTC())
	m, err := collector.collect(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	seen := 0
	for key := range m.progress.Records {
		if strings.HasPrefix(key, "memory:") {
			seen++
		}
	}
	if seen != feedRecordChangeLimit {
		t.Fatalf("recorded %d memories as seen, want only the %d shown", seen, feedRecordChangeLimit)
	}
	for len(m.MemoryChanges) > 0 {
		for _, record := range m.MemoryChanges {
			if !remaining[record.ID] {
				t.Fatalf("duplicate or unexpected memory ID %q", record.ID)
			}
			delete(remaining, record.ID)
		}
		req.previous = m.progress
		m, err = collector.collect(ctx, req)
		if err != nil {
			t.Fatal(err)
		}
	}
	if len(remaining) != 0 {
		t.Fatalf("collector missed %d of %d memories", len(remaining), total)
	}
}

func TestFeedCollectorShowsNewFactsBeforeExpiringSeenOnes(t *testing.T) {
	ctx := context.Background()
	temporary := NewLongTermMemoryStore(filepath.Join(t.TempDir(), "temporary"))
	now := time.Now().UTC()
	expires := now.Add(24 * time.Hour).Format(time.RFC3339)
	for i := range feedRecordChangeLimit {
		if _, err := temporary.AddMemory(ctx, MemoryItem{ID: fmt.Sprintf("old%02d", i), Type: "fact", Content: fmt.Sprintf("Parcel %d arrives tomorrow.", i), ExpiresAt: expires, EvidenceExcerpts: []string{"e"}}); err != nil {
			t.Fatal(err)
		}
	}
	collector := feedCollector{temporary: temporary, location: time.UTC}
	first, err := collector.collect(ctx, feedRequest(now))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := temporary.AddMemory(ctx, MemoryItem{ID: "fresh", Type: "fact", Content: "Train ticket refund approved.", EvidenceExcerpts: []string{"e"}}); err != nil {
		t.Fatal(err)
	}
	req := feedRequest(now)
	req.previous = first.progress
	second, err := collector.collect(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.ContainsFunc(second.NotificationFacts, func(r feedRecord) bool { return r.ID == "fresh" && r.New }) {
		t.Fatalf("new fact crowded out by expiring ones: %d facts", len(second.NotificationFacts))
	}
	if second.truncated {
		t.Fatal("dropping expiring context marked the material truncated")
	}
}

func TestFeedCollectorReadsOnlyConnectedAndEnabledPhoneSources(t *testing.T) {
	now := time.Date(2026, 12, 21, 9, 0, 0, 0, time.UTC)
	phone := &fakeFeedPhone{
		apps: []string{"calendar", "health"},
		data: map[string]map[string]any{
			"calendar_query": {"events": []any{map[string]any{"event_id": "e1", "title": "Dentist", "start_at": "2026-12-22T09:00:00Z", "end_at": "2026-12-22T10:00:00Z", "notes": "private"}}},
			"location_get":   {"address": map[string]any{"city": "Shanghai"}},
		},
	}
	collector := feedCollector{phone: phone, location: time.UTC}
	m, err := collector.collect(context.Background(), feedRequest(now))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(phone.calls, ",") != "calendar_query" {
		t.Fatalf("calls = %v, want calendar only (location not connected, health off by default)", phone.calls)
	}
	events := m.Phone[feed.SourceCalendar].Data.(map[string]any)["events"].([]map[string]any)
	if len(events) != 1 || events[0]["notes"] != nil || events[0]["title"] != "Dentist" ||
		events[0]["start_at"] != "2026-12-22T09:00:00Z" || events[0]["end_at"] != "2026-12-22T10:00:00Z" {
		t.Fatalf("events = %+v", events)
	}
	if !m.phoneSourceOK(feed.SourceCalendar) || m.progress.Signatures[feed.SourceCalendar] == "" {
		t.Fatalf("calendar snapshot = %+v", m.Phone)
	}
}

func TestFeedCollectorLocationChangeIsNewOnlyAfterKnownCity(t *testing.T) {
	now := time.Date(2026, 12, 21, 9, 0, 0, 0, time.UTC)
	phone := &fakeFeedPhone{apps: []string{"location"}, data: map[string]map[string]any{
		"location_get": {"latitude": 31.2, "address": map[string]any{"city": "Shanghai", "district": "Huangpu", "name": "People's Square"}},
	}}
	enabled := true
	collector := feedCollector{phone: phone, location: time.UTC, sources: ProactiveFeedSourcesConfig{Location: &enabled}}
	first, _ := collector.collect(context.Background(), feedRequest(now))
	if first.hasNew() {
		t.Fatalf("first known city counted as new: %v", first.newReasons)
	}
	data := first.Phone[feed.SourceLocation].Data.(map[string]any)
	if data["city"] != "Shanghai" || data["district"] != "Huangpu" || data["latitude"] != nil || data["name"] != nil {
		t.Fatalf("location = %+v, want city and district only", data)
	}
	phone.data["location_get"] = map[string]any{"address": map[string]any{"city": "Hangzhou"}}
	req := feedRequest(now)
	req.previous = first.progress
	second, _ := collector.collect(context.Background(), req)
	if len(second.newReasons) != 1 || second.newReasons[0] != feed.SourceLocation {
		t.Fatalf("reasons = %v, want a city change", second.newReasons)
	}
}

func TestFeedCollectorUnavailablePhoneSourceKeepsSignature(t *testing.T) {
	now := time.Date(2026, 12, 21, 9, 0, 0, 0, time.UTC)
	phone := &fakeFeedPhone{apps: []string{"calendar"}, fail: map[string]error{"calendar_query": errors.New("app_backgrounded")}}
	collector := feedCollector{phone: phone, location: time.UTC}
	req := feedRequest(now)
	req.previous.Signatures = map[string]string{feed.SourceCalendar: "old"}
	m, _ := collector.collect(context.Background(), req)
	if m.Phone[feed.SourceCalendar].Status != feedPhoneUnavailable || m.progress.Signatures[feed.SourceCalendar] != "old" || m.hasNew() {
		t.Fatalf("snapshot = %+v signatures = %v reasons = %v", m.Phone, m.progress.Signatures, m.newReasons)
	}
}

func TestFeedCollectorHealthOnlyInFullEvaluation(t *testing.T) {
	now := time.Date(2026, 12, 21, 9, 0, 0, 0, time.UTC)
	phone := &fakeFeedPhone{apps: []string{"health"}, data: map[string]map[string]any{
		"health_query": {"metrics": map[string]any{"body_mass": map[string]any{"samples": []any{
			map[string]any{"value": 70.4, "at": "2026-12-20"}, map[string]any{"value": 71.6, "at": "2026-11-25"},
		}}}},
	}}
	enabled := true
	collector := feedCollector{phone: phone, location: time.UTC, sources: ProactiveFeedSourcesConfig{Health: &enabled}}
	if m, _ := collector.collect(context.Background(), feedRequest(now)); len(phone.calls) != 0 || m.Phone != nil {
		t.Fatalf("health read in a regular evaluation: %v", phone.calls)
	}
	req := feedRequest(now)
	req.full = true
	m, _ := collector.collect(context.Background(), req)
	if len(phone.calls) != 2 || m.hasNew() {
		t.Fatalf("calls = %v reasons = %v", phone.calls, m.newReasons)
	}
	weight := m.Phone[feed.SourceHealth].Data.(map[string]any)["weight"].(map[string]any)
	if weight["change_30d"] != -1.2 {
		t.Fatalf("weight = %+v", weight)
	}
}

func TestFeedAgentPublishValidation(t *testing.T) {
	now := time.Date(2026, 12, 21, 9, 0, 0, 0, time.UTC)
	work := &feedAgentRun{now: now, material: &feedMaterial{Phone: map[string]feedPhoneSnapshot{feed.SourceCalendar: {Status: feedPhoneUnavailable}}}}
	memory := []feedSourceArg{{Type: feed.SourceMemory, Ref: "mem_1"}}
	for _, topic := range []string{"", "  ", "invented", "live_music"} {
		args := feedAgentAction{FeedbackTopic: topic, Title: "Dentist", Body: "Tue 12/22 9:00", DedupeKey: "dentist", Timing: feedTimingNow, Sources: memory}
		if got := work.publish(args); !strings.HasPrefix(got, "Rejected") {
			t.Fatalf("ordinary item with topic %q accepted: %s", topic, got)
		}
	}
	if got := work.publish(feedAgentAction{FeedbackTopic: feed.Unclassified, Title: "Dentist", Body: "Tue 12/22 9:00", DedupeKey: "dentist", Sources: []feedSourceArg{{Type: feed.SourceCalendar, Ref: "e1"}}}); !strings.HasPrefix(got, "Rejected") {
		t.Fatalf("unread calendar cited: %s", got)
	}
	if got := work.publish(feedAgentAction{FeedbackTopic: feed.Unclassified, Title: "Dentist", Body: "x", DedupeKey: "k", Sources: memory, HappensAt: "soon"}); !strings.HasPrefix(got, "Rejected") {
		t.Fatalf("bad happens_at accepted: %s", got)
	}
	if got := work.publish(feedAgentAction{FeedbackTopic: feed.Unclassified, Title: "No key", Body: "x", Sources: memory}); !strings.HasPrefix(got, "Rejected") {
		t.Fatalf("item without dedupe_key accepted: %s", got)
	}
	for _, tc := range []struct {
		name   string
		timing string
	}{
		{"event without happens_at", feedTimingEvent},
		{"deadline without happens_at", feedTimingDeadline},
		{"unknown timing", "later"},
	} {
		if got := work.publish(feedAgentAction{FeedbackTopic: feed.Unclassified, Title: "Meeting", Body: "x", DedupeKey: "k", Timing: tc.timing, Sources: memory}); !strings.HasPrefix(got, "Rejected") {
			t.Fatalf("%s accepted: %s", tc.name, got)
		}
	}
	work.material.Dismissed = []feedDismissedSummary{{DedupeKey: "trip:beijing", Title: "Beijing trip"}}
	if got := work.publish(feedAgentAction{FeedbackTopic: feed.Unclassified, Title: "Beijing trip", Body: "x", DedupeKey: "trip:beijing", Sources: memory}); !strings.HasPrefix(got, "Rejected") {
		t.Fatalf("dismissed dedupe_key accepted: %s", got)
	}
	for i := range feedMaxItemsPerRun {
		key := string(rune('a' + i))
		if got := work.publish(feedAgentAction{FeedbackTopic: feed.Unclassified, Title: "Item " + key, Body: "x", DedupeKey: key, Sources: memory}); !strings.HasPrefix(got, "Staged") {
			t.Fatalf("item %d: %s", i, got)
		}
	}
	if got := work.publish(feedAgentAction{FeedbackTopic: feed.Unclassified, Title: "One too many", Body: "x", DedupeKey: "over", Sources: memory}); !strings.HasPrefix(got, "Rejected") {
		t.Fatalf("item over the cap accepted: %s", got)
	}
	if !work.capped {
		t.Fatal("the rejected item did not mark the review for follow-up")
	}
	if got := work.publish(feedAgentAction{FeedbackTopic: feed.Unclassified, Title: "Item b v2", Body: "y", DedupeKey: "b", Sources: memory}); !strings.HasPrefix(got, "Replaced") || work.staged[1].Title != "Item b v2" {
		t.Fatalf("dedupe replace: %s %+v", got, work.staged)
	}
}

func TestRunFeedEvaluationStagesItemsUntilDone(t *testing.T) {
	model := &scriptedModel{responses: []*llms.ContentResponse{
		toolCallResponse("p1", "feed_publish", `{"feedback_topic":"travel_prep","title":"Tue 12/22 trip to Tokyo","body":"Flight CA925 at 09:40.","dedupe_key":"trip:tokyo","sources":[{"type":"memory","ref":"trip"}]}`),
		contentResponse("DONE"),
	}}
	runtime := &Runtime{config: Config{ConfigDir: t.TempDir()}, models: &testModelResolver{model: model},
		memoryPlane: NewFilesystemMemoryPlane(t.TempDir(), DefaultMemoryExtractionConfig(), nil)}
	runtime.initRunGate()
	defer runtime.TaskManager().Close()
	now := time.Date(2026, 12, 21, 9, 0, 0, 0, time.UTC)
	work := &feedAgentRun{now: now, material: &feedMaterial{Now: now.Format(time.RFC3339)}}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := runtime.runFeedEvaluation(ctx, work); err != nil {
		t.Fatal(err)
	}
	if len(work.staged) != 1 || work.staged[0].DedupeKey != "trip:tokyo" {
		t.Fatalf("staged = %+v", work.staged)
	}
}

func TestProactiveFeedChecksChangesOnScheduleDuringForegroundWork(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cfg := withTestConfigDir(t, Config{Model: ModelConfig{Provider: "fake"}})
		// On the board, the resident UI helper waits on real pipes and
		// prevents synctest from advancing to the scheduled check.
		cfg.UIGroundingEnabled = boolPtr(false)
		model := &scriptedModel{responses: []*llms.ContentResponse{
			contentResponse("I will check the concert time."),
			contentResponse("DONE"),
		}}
		r := newRuntimeWithDeps(cfg, &testModelResolver{model: model}, NewMemoryManager(""),
			&ToolSet{tools: map[string]langtools.Tool{}}, NewSkillIndex())
		defer r.Close()
		start := time.Now()
		if err := feed.SaveState(proactiveFeedDir(cfg), feed.RunState{LastTickAt: start, LastFullEvalAt: start}); err != nil {
			t.Fatal(err)
		}
		if err := r.StartProactiveFeed(); err != nil {
			t.Fatal(err)
		}
		if _, err := r.Run(context.Background(), RunRequest{Input: "When is the concert?"}); err != nil {
			t.Fatal(err)
		}
		docs := r.memoryDocStore()
		if _, err := docs.AddEntry("user.md", "Prefers jazz", "test", "test"); err != nil {
			t.Fatal(err)
		}
		if _, err := docs.AddEntry("now.md", "Concert plans", "test", "test"); err != nil {
			t.Fatal(err)
		}
		time.Sleep(feed.TickInterval - time.Second)
		synctest.Wait()
		s := r.ProactiveFeed()
		if state := s.state(); !state.LastTickAt.Equal(start) || model.callCount != 1 {
			t.Fatalf("a write triggered an extra check: state = %+v calls = %d", state, model.callCount)
		}

		// Realtime holds this signal for the entire session. A foreground
		// turn starting during the scheduled evaluation must also leave it running.
		r.MemoryTaskStarted()
		defer r.MemoryTaskFinished()
		preempted := false
		r.TaskManager().SetLifecycleObserver(func(task agenttask.Task, phase string) {
			if task.Kind == agenttask.KindBackground && task.Silent && phase == "running" {
				r.MemoryTaskStarted()
				r.Preempt()
				preempted = true
				r.MemoryTaskFinished()
			}
		})
		time.Sleep(time.Second)
		synctest.Wait()
		if !preempted {
			t.Fatal("no foreground turn started during the scheduled evaluation")
		}
		if state := s.state(); !state.LastEvalAt.Equal(time.Now()) || model.callCount != 2 {
			t.Fatalf("scheduled evaluation: state = %+v calls = %d", state, model.callCount)
		}
		for _, text := range []string{"When is the concert?", "Prefers jazz", "Concert plans"} {
			if !runtimeModelCallContains(model.messages[1], text) {
				t.Errorf("scheduled evaluation missed %q", text)
			}
		}
	})
}

func TestFeedEvaluationAndRefreshWhileRecapBusy(t *testing.T) {
	runner := &scriptedTaskRunner{runs: make(chan scriptedRun, 3)}
	manager := agenttask.NewManager(runner)
	defer manager.Close()
	rt := &Runtime{taskManager: manager, tools: &ToolSet{tools: map[string]langtools.Tool{
		"weather":      namedTestTool("weather", "Rain"),
		"audio_volume": namedTestTool("audio_volume", "changed"),
	}}}
	if _, err := manager.Submit(agenttask.Request{Kind: agenttask.KindRecap, Prompt: "Consolidate memory"}); err != nil {
		t.Fatal(err)
	}
	recap := runner.next(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	checkTools := func(run scriptedRun, want ...string) {
		t.Helper()
		obs, ok := agenttask.TaskObservationFromContext(run.ctx)
		if !ok || obs.Task.Kind != agenttask.KindBackground || !obs.Task.Silent {
			t.Fatal("feed work did not start as a silent background task")
		}
		var names []string
		for _, tool := range obs.Task.Tools {
			names = append(names, tool.Name())
		}
		slices.Sort(names)
		if !slices.Equal(names, want) {
			t.Fatalf("feed task has tools %v, want %v", names, want)
		}
	}

	// Keep the evaluation and memory maintenance in flight until the
	// reminder has refreshed. Neither task should delay the reminder.
	evaluated := make(chan error, 1)
	go func() {
		evaluated <- rt.runFeedEvaluation(ctx, &feedAgentRun{material: &feedMaterial{}})
	}()
	evaluation := runner.next(t)
	checkTools(evaluation, "feed_list", "feed_publish", "feed_remove", "weather")
	refreshed := make(chan error, 1)
	go func() {
		_, _, err := rt.runFeedRefresh(ctx, stagedFeedItem("Trip"), nil, time.Now(), time.UTC)
		refreshed <- err
	}()
	refresh := runner.next(t)
	checkTools(refresh, "feed_revise", "weather")
	if len(manager.Outstanding()) != 0 || len(manager.CancelAll()) != 0 {
		t.Fatal("internal tasks were visible to the foreground")
	}
	finish := func(run scriptedRun) {
		t.Helper()
		select {
		case run.done <- "DONE":
		case <-run.ctx.Done():
			t.Fatalf("task stopped before completion: %v", run.ctx.Err())
		}
	}
	finish(refresh)
	if err := <-refreshed; err != nil {
		t.Fatal(err)
	}
	finish(evaluation)
	if err := <-evaluated; err != nil {
		t.Fatal(err)
	}
	finish(recap)
}

func TestRunFeedRefreshShowsTheWholeBody(t *testing.T) {
	model := &scriptedModel{responses: []*llms.ContentResponse{contentResponse("DONE")}}
	runtime := &Runtime{config: Config{ConfigDir: t.TempDir()}, models: &testModelResolver{model: model},
		memoryPlane: NewFilesystemMemoryPlane(t.TempDir(), DefaultMemoryExtractionConfig(), nil)}
	runtime.initRunGate()
	defer runtime.TaskManager().Close()
	item := stagedFeedItem("Parcel")
	// A revision replaces the whole body, so the model must see its end.
	item.Body = strings.Repeat("Bring your ID. ", 40) + "Pickup code 7-2-3051"
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, _, err := runtime.runFeedRefresh(ctx, item, nil, time.Now(), time.UTC); err != nil {
		t.Fatal(err)
	}
	if !runtimeModelCallContains(model.messages[0], "Pickup code 7-2-3051") {
		t.Fatal("the refresh saw a shortened body")
	}
}

func TestFeedCollectorShowsPendingSchedulesAsContext(t *testing.T) {
	zone := time.FixedZone("CST", 8*3600)
	now := time.Date(2026, 12, 22, 9, 0, 0, 0, time.UTC)
	collector := feedCollector{location: zone, schedules: func() []routines.Routine {
		return []routines.Routine{
			{Task: "Water the plants", RunAt: now.Add(5 * time.Hour), IntervalS: 86400, Status: "scheduled"},
			{Task: "Meeting tonight", RunAt: now.Add(time.Hour), Status: "scheduled"},
			{Task: "Old", RunAt: now.Add(-time.Hour), Status: "completed"},
		}
	}}
	m, err := collector.collect(context.Background(), feedRequest(now))
	if err != nil {
		t.Fatal(err)
	}
	want := []feedSchedule{
		{Task: "Meeting tonight", RunAt: "2026-12-22T18:00:00+08:00"},
		{Task: "Water the plants", RunAt: "2026-12-22T22:00:00+08:00", RepeatEvery: "24h0m0s"},
	}
	if !slices.Equal(m.Schedules, want) || m.hasNew() {
		t.Fatalf("schedules = %+v new = %v, want %+v as context only", m.Schedules, m.newReasons, want)
	}
	// The model must be able to tell "nothing is set" from "unknown".
	collector.schedules = func() []routines.Routine { return nil }
	none, _ := collector.collect(context.Background(), feedRequest(now))
	collector.schedules = nil
	unknown, _ := collector.collect(context.Background(), feedRequest(now))
	for m, shown := range map[*feedMaterial]bool{none: true, unknown: false} {
		encoded, err := json.Marshal(m)
		if err != nil || strings.Contains(string(encoded), `"schedules":[]`) != shown {
			t.Fatalf("material = %s, want an empty list shown = %t", encoded, shown)
		}
	}
}

func TestFeedPublishDerivesTimesFromTheMatter(t *testing.T) {
	zone := time.FixedZone("CST", 8*3600)
	now := time.Date(2026, 12, 22, 21, 0, 0, 0, zone)
	delivered := stagedFeedItem("Tax")
	delivered.DedupeKey, delivered.Notification.Status = "tax", feed.NotifySent
	for _, tc := range []struct {
		name            string
		args            feedAgentAction
		notify, expires time.Time
	}{
		{"timed", feedAgentAction{DedupeKey: "play", HappensAt: "2026-12-23T19:30:00+08:00", LeadMinutes: 150},
			time.Date(2026, 12, 23, 17, 0, 0, 0, zone), time.Date(2026, 12, 24, 0, 0, 0, 0, zone)},
		{"timed deadline", feedAgentAction{DedupeKey: "parcel", Timing: feedTimingDeadline, HappensAt: "2026-12-24T20:00:00+08:00"},
			time.Date(2026, 12, 23, 20, 0, 0, 0, zone), time.Date(2026, 12, 24, 20, 0, 0, 0, zone)},
		{"needs a decision now", feedAgentAction{DedupeKey: "clash", Timing: feedTimingNow, HappensAt: "2026-12-24T15:00:00+08:00"},
			time.Time{}, time.Date(2026, 12, 25, 0, 0, 0, 0, zone)},
		{"date only", feedAgentAction{DedupeKey: "fee", HappensAt: "2026-12-23"},
			time.Date(2026, 12, 23, 8, 0, 0, 0, zone), time.Date(2026, 12, 24, 0, 0, 0, 0, zone)},
		{"delivered before", feedAgentAction{DedupeKey: "tax", HappensAt: "2026-12-23"},
			time.Time{}, time.Date(2026, 12, 24, 0, 0, 0, 0, zone)},
		{"own expiry", feedAgentAction{DedupeKey: "trip", HappensAt: "2026-12-24T08:00:00+08:00", ExpiresAt: "2026-12-24T18:00:00+08:00"},
			time.Date(2026, 12, 23, 20, 0, 0, 0, zone), time.Date(2026, 12, 24, 18, 0, 0, 0, zone)},
	} {
		work := &feedAgentRun{now: now, location: zone, material: &feedMaterial{}, existing: []feed.Item{delivered}}
		tc.args.FeedbackTopic = "schedule_assist"
		tc.args.Title, tc.args.Body, tc.args.Sources = "T", "B", []feedSourceArg{{Type: feed.SourceMemory}}
		if got := work.publish(tc.args); !strings.HasPrefix(got, "Staged") {
			t.Errorf("%s: %s", tc.name, got)
			continue
		}
		if item := work.staged[0]; !item.NotifyAt.Equal(tc.notify) || !item.ExpiresAt.Equal(tc.expires) {
			t.Errorf("%s: notify %s expires %s, want %s and %s", tc.name, item.NotifyAt, item.ExpiresAt, tc.notify, tc.expires)
		}
	}
}

func TestFeedPublishSendsBackRelativeDatesOnce(t *testing.T) {
	work := &feedAgentRun{now: time.Now(), material: &feedMaterial{}}
	args := feedAgentAction{FeedbackTopic: feed.Unclassified, Title: "明天开会", Body: "10:00", DedupeKey: "meeting", Sources: []feedSourceArg{{Type: feed.SourceMemory}}}
	if got := work.publish(args); !strings.HasPrefix(got, "Rejected") {
		t.Fatalf("relative date accepted: %s", got)
	}
	// It may be a name, such as the title of a show.
	if got := work.publish(args); !strings.HasPrefix(got, "Staged") {
		t.Fatalf("the same item was rejected again: %s", got)
	}
}

func TestFeedPublishLimitsDiscoveries(t *testing.T) {
	zone := time.FixedZone("CST", 8*3600)
	now := time.Date(2026, 12, 22, 21, 0, 0, 0, zone)
	web := []feedSourceArg{{Type: feed.SourceWeb, Ref: "https://example.com/show"}}
	find := func(key string) feedAgentAction {
		return feedAgentAction{FeedbackTopic: feed.Unclassified, Title: "Show", Body: "B", Kind: feed.KindDiscovery, Priority: feed.PriorityHigh, DedupeKey: key, Sources: web, ExpiresAt: "2026-12-31T22:00:00+08:00"}
	}
	run := func(open bool, existing ...feed.Item) *feedAgentRun {
		work := &feedAgentRun{now: now, location: zone, material: &feedMaterial{DiscoveryOpen: open}, existing: existing}
		work.pages.add(web[0].Ref)
		return work
	}
	if got := run(false).publish(find("show")); !strings.HasPrefix(got, "Rejected") {
		t.Fatalf("discovery accepted in a review without one: %s", got)
	}
	work := run(true)
	noSource, noEnd := find("show"), find("show")
	noSource.Sources = []feedSourceArg{{Type: feed.SourceMemory, Ref: "mem_1"}}
	noEnd.ExpiresAt = ""
	for name, args := range map[string]feedAgentAction{"no web page": noSource, "no end": noEnd} {
		if got := work.publish(args); !strings.HasPrefix(got, "Rejected") {
			t.Errorf("discovery with %s accepted: %s", name, got)
		}
	}
	show := find("show")
	show.Emoji = "🎸"
	if got := work.publish(show); !strings.HasPrefix(got, "Staged") {
		t.Fatal(got)
	}
	if got := work.publish(find("fair")); !strings.HasPrefix(got, "Rejected") {
		t.Fatalf("second discovery accepted: %s", got)
	}
	// A correction in the same review stays a discovery without saying so.
	again := find("show")
	again.Kind = ""
	if got := work.publish(again); !strings.HasPrefix(got, "Replaced") || work.staged[0].Kind != feed.KindDiscovery {
		t.Fatalf("staged discovery updated: %s %+v", got, work.staged[0])
	}
	for _, step := range []struct{ in, want string }{{"", "🎸"}, {"bad", "🎸"}, {"🇯", "🎸"}, {"🎧", "🎧"}} {
		again.Emoji = step.in
		if got := work.publish(again); !strings.HasPrefix(got, "Replaced") || work.staged[0].Emoji != step.want {
			t.Fatalf("replacement %q: %s %+v", step.in, got, work.staged[0])
		}
	}
	for _, topic := range []string{"travel_prep", "live_music", "exhibitions", ""} {
		again.FeedbackTopic = topic
		got := work.publish(again)
		if topic == "travel_prep" || topic == "" {
			if !strings.HasPrefix(got, "Rejected") {
				t.Fatalf("invalid discovery correction with topic %q accepted: %s", topic, got)
			}
		} else if !strings.HasPrefix(got, "Replaced") || work.staged[0].FeedbackTopic != "live_music" {
			t.Fatalf("first concrete topic lost: %s %+v", got, work.staged[0])
		}
	}
	item := work.staged[0]
	if want := time.Date(2026, 12, 23, 10, 0, 0, 0, zone); !item.NotifyAt.Equal(want) || item.Priority != feed.PriorityNormal {
		t.Fatalf("notify %s priority %s, want %s and normal", item.NotifyAt, item.Priority, want)
	}
	// Avoid applies to new recommendations, never to corrections.
	work = run(true, item)
	work.material.Preferences = &feed.Preferences{Discovery: &feed.TopicHints{Avoid: []string{"live_music"}}}
	concert := find("concert")
	concert.FeedbackTopic = "live_music"
	if got := work.publish(concert); !strings.HasPrefix(got, "Rejected") {
		t.Fatalf("new discovery on an avoided topic accepted: %s", got)
	}
	concert.DedupeKey = item.DedupeKey
	if got := work.publish(concert); !strings.HasPrefix(got, "Staged") || work.staged[0].FeedbackTopic != "live_music" {
		t.Fatalf("existing discovery correction: %s %+v", got, work.staged)
	}
	// An ordinary item stays one: it counts toward the frequency and keeps
	// its own notification time.
	ordinary := stagedFeedItem("Show")
	ordinary.DedupeKey = "show"
	work = run(true, ordinary)
	if got := work.publish(find("show")); !strings.HasPrefix(got, "Staged") || work.staged[0].Kind != feed.KindOrdinary || work.staged[0].Priority != feed.PriorityHigh {
		t.Fatalf("ordinary item turned into a discovery: %s %+v", got, work.staged)
	}
	// Correcting a new ordinary draft must not consume the discovery slot.
	work = run(true)
	draft := find("show")
	draft.Kind = ""
	if got := work.publish(draft); !strings.HasPrefix(got, "Staged") || work.staged[0].Kind != feed.KindOrdinary {
		t.Fatalf("default kind: %s %+v", got, work.staged)
	}
	if got := work.publish(find("show")); !strings.HasPrefix(got, "Replaced") || work.staged[0].Kind != feed.KindOrdinary {
		t.Fatalf("ordinary draft changed kind: %s %+v", got, work.staged)
	}
	if got := work.publish(find("fair")); !strings.HasPrefix(got, "Staged") {
		t.Fatalf("discovery slot consumed by an ordinary draft: %s", got)
	}
	// An update keeps the kind and does not notify a delivered item again.
	old := stagedFeedItem("Show")
	old.DedupeKey, old.Kind, old.Notification.Status = "show", feed.KindDiscovery, feed.NotifySent
	update := find("show")
	update.Kind = ""
	work = run(false, old)
	if got := work.publish(update); !strings.HasPrefix(got, "Staged") || work.staged[0].Kind != feed.KindDiscovery || !work.staged[0].NotifyAt.IsZero() {
		t.Fatalf("update: %s %+v", got, work.staged)
	}
	work = run(true, old)
	for _, action := range []feedAgentAction{update, find("fair")} {
		if got := work.publish(action); !strings.HasPrefix(got, "Staged") {
			t.Fatalf("update and one new discovery should both fit: %s", got)
		}
	}
	if got := work.publish(find("concert")); !strings.HasPrefix(got, "Rejected") {
		t.Fatalf("second new discovery accepted after update: %s", got)
	}
}

func TestRunFeedEvaluationAcceptsOnlyPagesItSaw(t *testing.T) {
	publish := func(id, url string) *llms.ContentResponse {
		return toolCallResponse(id, "feed_publish", fmt.Sprintf(`{"feedback_topic":"info_brief","title":"%s","body":"B","dedupe_key":"%s","timing":"now","sources":[{"type":"web","ref":"%s"}]}`, id, id, url))
	}
	model := &scriptedModel{responses: []*llms.ContentResponse{
		publish("early", "https://example.com/show?id=1&lang=zh"),
		toolCallResponse("s1", "web_search", `{"query":"show"}`),
		publish("found", "https://example.com/show?id=1&lang=zh"),
		publish("slash", "https://example.com/fair/"),
		publish("home", "https://example.com/"),
		publish("told", "https://user.example/ticket"),
		contentResponse("DONE"),
	}}
	search := workerTool{name: "web_search", schema: objectArgsSchema(nil), call: func(context.Context, string) (string, error) {
		return "[1] Show\nhttps://example.com/show?id=1&lang=zh\nsee (https://example.com/fair).", nil
	}}
	runtime := &Runtime{config: Config{ConfigDir: t.TempDir()}, models: &testModelResolver{model: model},
		tools:       &ToolSet{tools: map[string]langtools.Tool{"web_search": search}},
		memoryPlane: NewFilesystemMemoryPlane(t.TempDir(), DefaultMemoryExtractionConfig(), nil)}
	runtime.initRunGate()
	defer runtime.TaskManager().Close()
	work := &feedAgentRun{now: time.Now(), material: &feedMaterial{
		Conversation: []feedConversationTurn{{Role: "user", Text: "My ticket is at https://user.example/ticket"}}}}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := runtime.runFeedEvaluation(ctx, work); err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, item := range work.staged {
		got = append(got, item.Title)
	}
	if strings.Join(got, ",") != "found,slash,told" {
		t.Fatalf("staged = %v, want only items citing a page this run saw", got)
	}
}

func TestFeedInstructionsDescribeOnlySharedPhoneData(t *testing.T) {
	mentions := func(text string) (found []string) {
		for _, source := range feedPhoneSources {
			if strings.Contains(text, "\n- "+source.name+": ") {
				found = append(found, source.name)
			}
		}
		return found
	}
	if got := mentions(feedInstructions(&feedMaterial{})); len(got) != 0 {
		t.Fatalf("instructions without phone data describe %v", got)
	}
	got := mentions(feedInstructions(&feedMaterial{Phone: map[string]feedPhoneSnapshot{feed.SourceHealth: {Status: feedPhoneOK}}}))
	if !slices.Equal(got, []string{feed.SourceHealth}) {
		t.Fatalf("instructions describe %v, want health only", got)
	}
}

func TestFeedCollectorChecksWhatTheUserShares(t *testing.T) {
	on, off := true, false
	item := feed.Item{Sources: []feed.Source{{Type: feed.SourceMemory}, {Type: feed.SourceHealth}}}
	for _, tc := range []struct {
		name  string
		facts CompanionFacts
		on    *bool
		want  feedSharing
	}{
		{"shared", CompanionFacts{Known: true, Current: true, ConnectedApps: []string{"health"}}, &on, feedShared},
		{"disconnected in the App", CompanionFacts{Known: true, Current: true, ConnectedApps: []string{"calendar"}}, &on, feedWithdrawn},
		{"turned off for the feed", CompanionFacts{}, &off, feedWithdrawn},
		{"never reported", CompanionFacts{}, &on, feedSharingUnknown},
		{"list from before a reconnect", CompanionFacts{Known: true, ConnectedApps: []string{"health"}}, &on, feedSharingUnknown},
	} {
		collector := feedCollector{phone: factsOnlyPhone{tc.facts}, sources: ProactiveFeedSourcesConfig{Health: tc.on}}
		if got := collector.sharing(item); got != tc.want {
			t.Errorf("%s: sharing = %v, want %v", tc.name, got, tc.want)
		}
	}
	if got := (feedCollector{phone: factsOnlyPhone{}}).sharing(stagedFeedItem("Trip")); got != feedShared {
		t.Errorf("an item without phone data: sharing = %v", got)
	}
}

func TestFeedPagesMatchTheWholeURL(t *testing.T) {
	var pages feedPages
	pages.add("[Mercury](https://en.example/wiki/Mercury_(planet)), see (https://example.com/fair).")
	for ref, want := range map[string]bool{
		"https://en.example/wiki/Mercury_(planet)":  true,
		"https://en.example/wiki/Mercury_(element)": false,
		"https://example.com/fair/":                 true,
		"javascript:x//https://example.com/fair":    false,
		"https://example.com/fair and more":         false,
	} {
		if got := pages.seen(ref); got != want {
			t.Errorf("seen(%q) = %t, want %t", ref, got, want)
		}
	}
}

type factsOnlyPhone struct{ facts CompanionFacts }

func (p factsOnlyPhone) CompanionAppFacts() CompanionFacts { return p.facts }
func (p factsOnlyPhone) Read(context.Context, string, any, time.Duration) (map[string]any, error) {
	return nil, errors.New("not read")
}

func TestFeedCollectorReadsNothingFromAnOutdatedList(t *testing.T) {
	phone := &fakeFeedPhone{apps: []string{"calendar"}, unreported: true}
	collector := feedCollector{phone: phone, location: time.UTC}
	if !collector.wantsPhone(false) {
		t.Fatal("the evaluation does not wait for the report")
	}
	if _, err := collector.collect(context.Background(), feedRequest(time.Now())); err != nil || len(phone.calls) != 0 {
		t.Fatalf("calls = %v, %v, want none before the App reports", phone.calls, err)
	}
}

func TestFeedAgentRemoveStagesAndReconcilesWithPublish(t *testing.T) {
	now := time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)
	existing := feed.Item{
		ID:        "feed_old",
		Title:     "12月22日 周二 20:00 开会",
		Body:      "12月22日周二20:00开会",
		DedupeKey: "meeting:2026-12-22:2000",
		Sources:   []feed.Source{{Type: feed.SourceConversation}},
	}
	work := &feedAgentRun{now: now, material: &feedMaterial{}, existing: []feed.Item{existing}}
	if got := work.remove(feedAgentAction{}); !strings.HasPrefix(got, "Rejected") {
		t.Fatalf("empty id accepted: %s", got)
	}
	if got := work.remove(feedAgentAction{ID: "feed_missing"}); !strings.HasPrefix(got, "Rejected") {
		t.Fatalf("unknown id accepted: %s", got)
	}
	// Staging a removal drops an earlier staged update for the same matter.
	if got := work.publish(feedAgentAction{FeedbackTopic: feed.Unclassified, Title: "Updated", Body: "x", DedupeKey: existing.DedupeKey, Timing: feedTimingNow, Sources: []feedSourceArg{{Type: feed.SourceMemory}}}); !strings.HasPrefix(got, "Staged") {
		t.Fatalf("publish: %s", got)
	}
	if got := work.remove(feedAgentAction{ID: existing.ID}); got != "Staged for removal." {
		t.Fatalf("remove: %s", got)
	}
	if len(work.staged) != 0 || !slices.Equal(work.removed, []string{existing.ID}) {
		t.Fatalf("staged=%+v removed=%v", work.staged, work.removed)
	}
	// Republishing the same dedupe_key afterwards cancels the staged removal.
	if got := work.publish(feedAgentAction{FeedbackTopic: feed.Unclassified, Title: "Keep", Body: "y", DedupeKey: existing.DedupeKey, Timing: feedTimingNow, Sources: []feedSourceArg{{Type: feed.SourceMemory}}}); !strings.HasPrefix(got, "Staged") {
		t.Fatalf("republish: %s", got)
	}
	if len(work.staged) != 1 || len(work.removed) != 0 {
		t.Fatalf("staged=%+v removed=%v", work.staged, work.removed)
	}
}
