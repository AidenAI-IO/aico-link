package agent

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"aico-agent/internal/agent/contextmanager"
	"aico-agent/internal/agent/messages"
	"aico-agent/internal/feed"
	"aico-agent/internal/routines"

	"github.com/tmc/langchaingo/llms"
)

type fakeFeedPhone struct {
	apps  []string
	data  map[string]map[string]any
	fail  map[string]error
	calls []string
}

func (f *fakeFeedPhone) CompanionAppFacts() CompanionFacts {
	return CompanionFacts{Known: true, ConnectedApps: f.apps}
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
	m, err := feedCollector{folders: []string{folder}, location: time.UTC}.collect(context.Background(), req)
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
	total := 210
	for i := range total {
		if _, err := longTerm.AddMemory(ctx, MemoryItem{ID: fmt.Sprintf("m%03d", i), Type: "fact", Content: fmt.Sprintf("Saved plan number %d.", i), EvidenceExcerpts: []string{"e"}}); err != nil {
			t.Fatal(err)
		}
	}
	m, err := feedCollector{longTerm: longTerm, location: time.UTC}.collect(ctx, feedRequest(time.Now().UTC()))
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
	// Every record is either shown or left new; none is skipped for good.
	req := feedRequest(time.Now().UTC())
	req.previous = m.progress
	shown := seen
	for shown < total {
		next, err := feedCollector{longTerm: longTerm, location: time.UTC}.collect(ctx, req)
		if err != nil {
			t.Fatal(err)
		}
		if len(next.MemoryChanges) == 0 {
			t.Fatalf("stopped after %d of %d memories", shown, total)
		}
		shown += len(next.MemoryChanges)
		req.previous.Records = next.progress.Records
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
	if got := work.publish(feedAgentAction{Title: "Dentist", Body: "Tomorrow 9:00", Sources: []feedSourceArg{{Type: feed.SourceCalendar, Ref: "e1"}}}); !strings.HasPrefix(got, "Rejected") {
		t.Fatalf("unread calendar cited: %s", got)
	}
	if got := work.publish(feedAgentAction{Title: "Dentist", Body: "x", Sources: memory, NotifyAt: "tomorrow"}); !strings.HasPrefix(got, "Rejected") {
		t.Fatalf("bad notify_at accepted: %s", got)
	}
	if got := work.publish(feedAgentAction{Title: "No key", Body: "x", Sources: memory}); !strings.HasPrefix(got, "Rejected") {
		t.Fatalf("item without dedupe_key accepted: %s", got)
	}
	work.material.Dismissed = []feedDismissedSummary{{DedupeKey: "trip:beijing", Title: "Beijing trip"}}
	if got := work.publish(feedAgentAction{Title: "Beijing trip", Body: "x", DedupeKey: "trip:beijing", Sources: memory}); !strings.HasPrefix(got, "Rejected") {
		t.Fatalf("dismissed dedupe_key accepted: %s", got)
	}
	for i := range feedMaxItemsPerRun {
		key := string(rune('a' + i))
		if got := work.publish(feedAgentAction{Title: "Item " + key, Body: "x", DedupeKey: key, Sources: memory}); !strings.HasPrefix(got, "Staged") {
			t.Fatalf("item %d: %s", i, got)
		}
	}
	if got := work.publish(feedAgentAction{Title: "One too many", Body: "x", DedupeKey: "over", Sources: memory}); !strings.HasPrefix(got, "Rejected") {
		t.Fatalf("item over the cap accepted: %s", got)
	}
	if !work.nextRecheck().Equal(now.Add(feed.MinRecheck)) {
		t.Fatalf("recheck after the cap = %s, want a follow-up review in %s", work.nextRecheck(), feed.MinRecheck)
	}
	work.requestRecheck(feedAgentAction{At: now.Add(3 * time.Hour).Format(time.RFC3339)})
	if !work.nextRecheck().Equal(now.Add(feed.MinRecheck)) {
		t.Fatalf("a later feed_recheck postponed the cap follow-up to %s", work.nextRecheck())
	}
	if got := work.publish(feedAgentAction{Title: "Item b v2", Body: "y", DedupeKey: "b", Sources: memory}); !strings.HasPrefix(got, "Replaced") || work.staged[1].Title != "Item b v2" {
		t.Fatalf("dedupe replace: %s %+v", got, work.staged)
	}
	if got := work.requestRecheck(feedAgentAction{At: now.Add(3*time.Hour + 30*time.Minute).Format(time.RFC3339)}); !work.recheck.Equal(now.Add(3*time.Hour)) || !strings.Contains(got, now.Add(3*time.Hour).Format(time.RFC3339)) {
		t.Fatalf("a later request replaced the earlier recheck: %s", got)
	}
	work.recheck, work.followUp = time.Time{}, time.Time{}
	if got := work.requestRecheck(feedAgentAction{At: now.Add(5 * time.Minute).Format(time.RFC3339)}); !strings.Contains(got, now.Add(feed.MinRecheck).Format(time.RFC3339)) {
		t.Fatalf("recheck not clamped: %s", got)
	}
}

func TestRunFeedEvaluationStagesItemsUntilDone(t *testing.T) {
	model := &scriptedModel{responses: []*llms.ContentResponse{
		toolCallResponse("p1", "feed_publish", `{"title":"Tokyo trip tomorrow","body":"Flight CA925 at 09:40.","dedupe_key":"trip:tokyo","sources":[{"type":"memory","ref":"trip"}]}`),
		toolCallResponse("r1", "feed_recheck", `{"at":"2026-12-21T12:00:00Z"}`),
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
	if len(work.staged) != 1 || work.staged[0].DedupeKey != "trip:tokyo" || !work.recheck.Equal(now.Add(3*time.Hour)) {
		t.Fatalf("staged = %+v recheck = %s", work.staged, work.recheck)
	}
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
