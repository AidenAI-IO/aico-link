package agent

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"maps"
	"math"
	"slices"
	"sort"
	"strings"
	"time"

	"aico-agent/internal/agent/contextmanager"
	"aico-agent/internal/agent/messages"
	"aico-agent/internal/feed"
	"aico-agent/internal/routines"
)

// Material limits of one proactive feed evaluation.
const (
	feedMessageLimit = 40
	// feedReplyRunes shortens the assistant's replies in the material.
	feedReplyRunes          = 300
	feedRecordChangeLimit   = 30
	feedFactExpiryHorizon   = 48 * time.Hour
	feedCalendarHorizon     = 48 * time.Hour
	feedPhoneBudget         = 40 * time.Second
	feedHealthDays          = 7
	feedBodyMassDays        = 30
	feedCalendarEventLimit  = 30
	feedScheduleLimit       = 20
	feedHealthWorkoutsLimit = 20
)

// Snapshot states of a phone source.
const (
	feedPhoneOK          = "ok"
	feedPhoneUnavailable = "unavailable"
)

// feedRecord is a memory record shown to the evaluator.
type feedRecord struct {
	ID        string `json:"id"`
	Type      string `json:"type,omitempty"`
	Content   string `json:"content"`
	ExpiresAt string `json:"expires_at,omitempty"`
	// New marks a record added or revised since the last evaluation.
	New bool `json:"new,omitempty"`
}

// feedPhoneSnapshot is one phone source read for this evaluation only.
type feedPhoneSnapshot struct {
	Status string `json:"status"`
	Data   any    `json:"data,omitempty"`
	Error  string `json:"error,omitempty"`
}

// feedSchedule is a reminder or scheduled task of the user that is still to
// run.
type feedSchedule struct {
	Task  string `json:"task"`
	RunAt string `json:"run_at"`
	// RepeatEvery is empty for a schedule that runs once.
	RepeatEvery string `json:"repeat_every,omitempty"`
}

// feedPhoneSource is one source of phone data.
type feedPhoneSource struct {
	// name is the source kind items cite. It is also the name the companion
	// App reports in connected_apps.
	name string
	// enabled reports the user's toggle for the source.
	enabled func(ProactiveFeedSourcesConfig) bool
	// fullOnly limits the source to full evaluations; a refresh before a
	// notification does not read it either.
	fullOnly bool
	// instructions tell the model what the source holds and how to use it.
	instructions string
	// baseline marks a source whose first known value is not new material.
	baseline bool
	// read returns the snapshot and a signature of its content. ok is false
	// when there is nothing to compare with the last evaluation.
	read func(ctx context.Context, phone feedPhoneReader, now time.Time, location *time.Location) (snapshot feedPhoneSnapshot, signature string, ok bool)
}

var feedPhoneSources = []feedPhoneSource{
	{name: feed.SourceCalendar, enabled: ProactiveFeedSourcesConfig.CalendarOrDefault, read: readFeedCalendar,
		instructions: "the events of the next 48 hours."},
	{name: feed.SourceLocation, enabled: ProactiveFeedSourcesConfig.LocationOrDefault, baseline: true, read: readFeedLocation,
		instructions: "the city and district the user is in."},
	{name: feed.SourceHealth, enabled: ProactiveFeedSourcesConfig.HealthOrDefault, fullOnly: true, read: readFeedHealth,
		instructions: "recent sleep, activity, heart rate and weight. A clear pattern is worth an item; state it without medical judgement. The title of an item that cites health is visible on the lock screen, so keep it neutral."},
}

func (s feedPhoneSource) sharedBy(cfg ProactiveFeedSourcesConfig, connected []string) bool {
	return s.enabled(cfg) && slices.Contains(connected, s.name)
}

func isFeedPhoneSource(kind string) bool {
	return slices.ContainsFunc(feedPhoneSources, func(s feedPhoneSource) bool { return s.name == kind })
}

// feedMaterial is everything one evaluation sees. The exported fields are the
// model's input; the rest is the progress to commit when the run succeeds.
type feedMaterial struct {
	Now               string                       `json:"now"`
	Timezone          string                       `json:"timezone"`
	Trigger           string                       `json:"trigger"`
	FullEvaluation    bool                         `json:"full_evaluation"`
	Conversation      []feedConversationTurn       `json:"new_conversation,omitempty"`
	UserProfile       string                       `json:"user_md,omitempty"`
	CurrentMatters    string                       `json:"now_md,omitempty"`
	DocumentChanges   []string                     `json:"document_changes,omitempty"`
	MemoryChanges     []feedRecord                 `json:"memory_changes,omitempty"`
	NotificationFacts []feedRecord                 `json:"notification_facts,omitempty"`
	Phone             map[string]feedPhoneSnapshot `json:"phone,omitempty"`
	// Schedules is nil when the board cannot tell what is set, and empty
	// when nothing is.
	Schedules   []feedSchedule         `json:"schedules,omitzero"`
	Preferences *feed.Preferences      `json:"feed_preferences,omitempty"`
	FeedItems   []feedItemSummary      `json:"existing_feed_items"`
	Dismissed   []feedDismissedSummary `json:"dismissed_items,omitempty"`
	// DiscoveryOpen allows one discovery in this review; the instructions
	// for it are added to the prompt.
	DiscoveryOpen bool `json:"-"`
	// A feed-only discovery can expire before the next notification window.
	skipDiscoveryNotification bool

	// newReasons names the sources that changed; empty means nothing new.
	newReasons []string
	// truncated reports new records left out over the limit; they stay new
	// for a follow-up evaluation.
	truncated bool
	progress  feed.Progress
}

// Capture individual reactions and the aggregate from the same read. Neither
// affects new-material detection, the retry key or the pre-send refresh.
func (m *feedMaterial) addFeedSnapshot(snapshot feed.Snapshot, shared []string) {
	m.Preferences = snapshot.Preferences(shared)
	m.FeedItems = summarizeFeedItems(snapshot.Items[:min(len(snapshot.Items), feedListLimit)])
	for i := range m.FeedItems {
		item := &m.FeedItems[i]
		item.Feedback = snapshot.ModelFeedback(item.ID, shared)
		item.FeedbackTopic = snapshot.Items[i].FeedbackTopic
	}
}

// A temporary disconnect keeps the last confirmed list. After a reconnect,
// Current stays false until the companion reports the new list.
func (s *proactiveFeedService) feedbackSources(cfg Config) []string {
	if s.phoneFacts == nil {
		return nil
	}
	facts := s.phoneFacts()
	if !facts.Current {
		return nil
	}
	var shared []string
	for _, source := range feedPhoneSources {
		if source.sharedBy(cfg.ProactiveFeed.Sources, facts.ConnectedApps) {
			shared = append(shared, source.name)
		}
	}
	return shared
}

func (m *feedMaterial) hasNew() bool { return len(m.newReasons) > 0 }

// Only changed first-party material can support a discovery on a regular check.
func (m *feedMaterial) discoverySources() []string {
	var sources []string
	for _, reason := range m.newReasons {
		switch reason {
		case "conversation":
			sources = append(sources, "new_conversation")
		case "documents":
			if len(m.DocumentChanges) > 0 {
				sources = append(sources, "document_changes")
			}
		case "memory":
			sources = append(sources, "memory_changes")
		}
	}
	return sources
}

// key identifies the new material, so repeated failures on the same material
// can be recognized and the material dropped.
func (m *feedMaterial) key() string {
	h := sha256.New()
	for _, turn := range m.Conversation {
		fmt.Fprintf(h, "m\x00%s\x00%s\x00%s\x00", turn.At, turn.Role, turn.Text)
	}
	for _, name := range sortedKeys(m.progress.Records) {
		fmt.Fprintf(h, "r\x00%s\x00%s\x00", name, m.progress.Records[name])
	}
	for _, name := range sortedKeys(m.progress.Signatures) {
		fmt.Fprintf(h, "s\x00%s\x00%s\x00", name, m.progress.Signatures[name])
	}
	return hex.EncodeToString(h.Sum(nil)[:12])
}

// phoneSourceOK reports whether a phone source was read for this evaluation.
func (m *feedMaterial) phoneSourceOK(name string) bool {
	snapshot, ok := m.Phone[name]
	return ok && snapshot.Status == feedPhoneOK
}

// feedPhoneReader reads phone data without bringing the App to the
// foreground.
type feedPhoneReader interface {
	CompanionAppFacts() CompanionFacts
	Read(ctx context.Context, command string, payload any, timeout time.Duration) (map[string]any, error)
}

// bridgeFeedReader reads through the Phone Bridge routes that work while the
// App is in the background. It never restores the App: a source the phone
// cannot serve in the background is unavailable for this evaluation.
type bridgeFeedReader struct{ bridge *PhoneBridge }

func (b bridgeFeedReader) CompanionAppFacts() CompanionFacts { return b.bridge.CompanionAppFacts() }

func (b bridgeFeedReader) Read(ctx context.Context, command string, payload any, timeout time.Duration) (map[string]any, error) {
	encoded, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}
	resp, _, err := sendRoutedBridgeCommand(ctx, b.bridge, nil, BridgeCommand{
		ID:        nextBridgeCmdID("feed_" + command),
		Type:      command,
		Payload:   encoded,
		TimeoutMs: int(timeout / time.Millisecond),
	})
	if err != nil {
		return nil, err
	}
	if resp.Error != nil {
		return nil, fmt.Errorf("%s: %s", resp.Error.Code, resp.Error.Message)
	}
	var data map[string]any
	if err := json.Unmarshal(resp.Data, &data); err != nil || data == nil {
		return nil, fmt.Errorf("%s returned no data", command)
	}
	return data, nil
}

// feedCollector gathers one evaluation's material and the progress that
// follows it.
type feedCollector struct {
	folders   []string
	docs      *MemoryDocStore
	longTerm  *LongTermMemoryStore
	temporary *LongTermMemoryStore
	phone     feedPhoneReader
	sources   ProactiveFeedSourcesConfig
	location  *time.Location
	// schedules lists the user's routines; nil when none are kept here.
	schedules func() []routines.Routine
}

type feedCollectRequest struct {
	now      time.Time
	full     bool
	trigger  string
	previous feed.Progress
}

func (c feedCollector) collect(ctx context.Context, req feedCollectRequest) (*feedMaterial, error) {
	location := c.location
	if location == nil {
		location = time.Local
	}
	m := &feedMaterial{
		Now:            req.now.In(location).Format(time.RFC3339),
		Timezone:       location.String(),
		Trigger:        req.trigger,
		FullEvaluation: req.full,
		progress:       feed.Progress{Cursors: map[string]string{}, Records: map[string]string{}, Signatures: map[string]string{}},
	}
	maps.Copy(m.progress.Signatures, req.previous.Signatures)
	if err := c.collectConversation(ctx, m, req.previous.Cursors); err != nil {
		return nil, err
	}
	if err := c.collectDocuments(m, req.previous); err != nil {
		return nil, err
	}
	if err := c.collectRecords(ctx, m, req.previous.Records, req.now); err != nil {
		return nil, err
	}
	c.collectPhone(ctx, m, req, location)
	c.collectSchedules(m, location)
	return m, nil
}

// collectSchedules shows what is really set, soonest first. The conversation
// only has what the assistant said it set. Schedules are context, never new
// material: setting one is part of the conversation already.
func (c feedCollector) collectSchedules(m *feedMaterial, location *time.Location) {
	if c.schedules == nil {
		return
	}
	pending := slices.DeleteFunc(c.schedules(), func(r routines.Routine) bool { return r.Status != "scheduled" })
	slices.SortFunc(pending, func(a, b routines.Routine) int { return a.RunAt.Compare(b.RunAt) })
	m.Schedules = []feedSchedule{}
	for _, r := range pending[:min(len(pending), feedScheduleLimit)] {
		shown := feedSchedule{Task: truncateRunes(r.Task, feedReplyRunes), RunAt: r.RunAt.In(location).Format(time.RFC3339)}
		if r.IntervalS > 0 {
			shown.RepeatEvery = (time.Duration(r.IntervalS) * time.Second).String()
		}
		m.Schedules = append(m.Schedules, shown)
	}
}

// feedConversationTurn is one message of the conversation since the last
// review. The assistant's replies are shortened; tool calls are left out.
type feedConversationTurn struct {
	At   string `json:"at"`
	Role string `json:"role"`
	Text string `json:"text"`
}

// collectConversation takes the conversation after each folder's cursor: the
// user's messages and the assistant's replies, so the evaluator sees what was
// already answered or done. It keeps the most recent feedMessageLimit user
// messages with the replies between them. Scheduled-task prompts and the
// replies to those prompts are not part of the user's conversation. Only a
// new user message makes the conversation new material.
func (c feedCollector) collectConversation(ctx context.Context, m *feedMaterial, previous map[string]string) error {
	maps.Copy(m.progress.Cursors, previous)
	users := 0
	for _, folder := range c.folders {
		after, _ := time.Parse(time.RFC3339Nano, m.progress.Cursors[folder])
		list, scheduled, err := feedConversationAfter(ctx, folder, after)
		if err != nil {
			return err
		}
		for _, message := range list {
			text := strings.TrimSpace(message.Content)
			at := message.Timestamp.Format(time.RFC3339)
			switch message.Role {
			case messages.MessageRoleUser:
				scheduled = isScheduledTaskPrompt(text)
				if !scheduled {
					m.Conversation = append(m.Conversation, feedConversationTurn{At: at, Role: "user", Text: text})
					users++
				}
			case messages.MessageRoleAssistant:
				if !scheduled {
					m.Conversation = append(m.Conversation, feedConversationTurn{At: at, Role: "assistant", Text: truncateRunes(text, feedReplyRunes)})
				}
			}
		}
		if len(list) > 0 {
			m.progress.Cursors[folder] = list[len(list)-1].Timestamp.Format(time.RFC3339Nano)
		}
	}
	if users > feedMessageLimit {
		skip := users - feedMessageLimit
		for i, turn := range m.Conversation {
			if turn.Role == "user" {
				if skip == 0 {
					m.Conversation = m.Conversation[i:]
					break
				}
				skip--
			}
		}
	}
	if users > 0 {
		m.newReasons = append(m.newReasons, "conversation")
	}
	return nil
}

// feedConversationAfter returns the text messages after a time, oldest first
// and without compaction summaries. It reads back through the revisions
// compaction left behind until it reaches that time or has more user
// messages than an evaluation can show. The second result
// says whether the turn in progress at the cursor was a scheduled task.
func feedConversationAfter(ctx context.Context, folder string, after time.Time) ([]messages.Message, bool, error) {
	type identity struct {
		at   int64
		role messages.MessageRole
		text string
	}
	seen := map[identity]bool{}
	users := 0
	var list []messages.Message
	var preceding messages.Message
	err := contextmanager.VisitRevisions(ctx, folder, func(createdAt time.Time, text []messages.Message) bool {
		for _, message := range text {
			if message.CompactionSummary || strings.TrimSpace(message.Content) == "" {
				continue
			}
			if !message.Timestamp.After(after) {
				if message.Role == messages.MessageRoleUser && message.Timestamp.After(preceding.Timestamp) {
					preceding = message
				}
				continue
			}
			// Revisions repeat the messages they retained.
			id := identity{message.Timestamp.UnixNano(), message.Role, message.Content}
			if seen[id] {
				continue
			}
			seen[id] = true
			list = append(list, message)
			if message.Role == messages.MessageRoleUser && !isScheduledTaskPrompt(message.Content) {
				users++
			}
		}
		// At exactly the limit, a leading reply still fits. Its prompt can
		// be in the parent revision. Only an overflow trims that reply.
		return createdAt.After(after) && users <= feedMessageLimit
	})
	if err != nil {
		return nil, false, err
	}
	slices.SortStableFunc(list, func(a, b messages.Message) int { return a.Timestamp.Compare(b.Timestamp) })
	return list, isScheduledTaskPrompt(strings.TrimSpace(preceding.Content)), nil
}

func (c feedCollector) collectDocuments(m *feedMaterial, previous feed.Progress) error {
	docs, err := c.docs.Read()
	if err != nil {
		return err
	}
	m.UserProfile, m.CurrentMatters = docs.User, docs.Now
	signature := ""
	if !docs.empty() {
		signature = feedHash(docs.User + "\x00" + docs.Now)
	}
	m.progress.Signatures["docs"] = signature
	if signature != previous.Signatures["docs"] {
		m.newReasons = append(m.newReasons, "documents")
	}
	// Legacy progress has only a combined signature. Establish a baseline
	// before treating any existing entry as newly written.
	canCompare := previous.Signatures["docs"] == "" || previous.DocumentLines != nil
	m.progress.DocumentLines = make(map[string]bool)
	for _, line := range memoryDocLines(docs.User + "\n" + docs.Now) {
		hash := feedHash(line)
		if !m.FullEvaluation && canCompare && !previous.DocumentLines[hash] && !m.progress.DocumentLines[hash] {
			m.DocumentChanges = append(m.DocumentChanges, line)
		}
		m.progress.DocumentLines[hash] = true
	}
	return nil
}

// collectRecords shows saved memories added or revised since the last
// evaluation, and notification facts that are new or expire soon. New
// records come first; a new record over the limit is not recorded as seen,
// so the next evaluation shows it.
func (c feedCollector) collectRecords(ctx context.Context, m *feedMaterial, previous map[string]string, now time.Time) error {
	for _, store := range []struct {
		prefix string
		store  *LongTermMemoryStore
		target *[]feedRecord
		facts  bool
	}{
		{"memory:", c.longTerm, &m.MemoryChanges, false},
		{"notification:", c.temporary, &m.NotificationFacts, true},
	} {
		// Every active record is loaded: a search parses them all anyway, and
		// a ranked limit would leave low-ranked memories out for good.
		records, err := loadMemoryDocsRecords(ctx, store.store, math.MaxInt, true)
		if err != nil {
			return err
		}
		changed := 0
		var expiring []feedRecord
		for _, record := range records {
			key := store.prefix + record.ID
			fingerprint := fmt.Sprintf("%d@%s", record.revision, record.createdAt)
			shown := feedRecord{ID: record.ID, Type: record.Type, Content: record.Content, ExpiresAt: record.ExpiresAt}
			if previous[key] == fingerprint {
				m.progress.Records[key] = fingerprint
				if store.facts && feedExpiresWithin(record.ExpiresAt, now, feedFactExpiryHorizon) {
					expiring = append(expiring, shown)
				}
				continue
			}
			changed++
			if len(*store.target) >= feedRecordChangeLimit {
				m.truncated = true
				if old, ok := previous[key]; ok {
					m.progress.Records[key] = old
				}
				continue
			}
			m.progress.Records[key] = fingerprint
			shown.New = true
			*store.target = append(*store.target, shown)
		}
		// Expiring facts already seen fill the slots new records left.
		room := max(feedRecordChangeLimit-len(*store.target), 0)
		*store.target = append(*store.target, expiring[:min(room, len(expiring))]...)
		if changed > 0 {
			m.newReasons = append(m.newReasons, strings.TrimSuffix(store.prefix, ":"))
		}
	}
	return nil
}

func feedExpiresWithin(expiresAt string, now time.Time, horizon time.Duration) bool {
	at, err := time.Parse(time.RFC3339, strings.TrimSpace(expiresAt))
	return err == nil && at.After(now) && !at.After(now.Add(horizon))
}

// phoneSources returns the sources the user connected in the App and enabled
// for the feed.
func (c feedCollector) phoneSources() []feedPhoneSource {
	if c.phone == nil {
		return nil
	}
	connected := c.phone.CompanionAppFacts().ConnectedApps
	var sources []feedPhoneSource
	for _, source := range feedPhoneSources {
		if source.sharedBy(c.sources, connected) {
			sources = append(sources, source)
		}
	}
	return sources
}

// wantsPhone reports whether collect would read any phone source.
func (c feedCollector) wantsPhone(full bool) bool {
	return slices.ContainsFunc(c.phoneSources(), func(s feedPhoneSource) bool { return full || !s.fullOnly })
}

// collectPhone reads the available phone sources within one shared budget.
func (c feedCollector) collectPhone(ctx context.Context, m *feedMaterial, req feedCollectRequest, location *time.Location) {
	// A list from before a reconnect may name sources the user disconnected.
	if c.phone == nil || !c.phone.CompanionAppFacts().Current {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, feedPhoneBudget)
	defer cancel()
	for _, source := range c.phoneSources() {
		if source.fullOnly && !req.full {
			continue
		}
		snapshot, signature, ok := source.read(ctx, c.phone, req.now, location)
		if m.Phone == nil {
			m.Phone = map[string]feedPhoneSnapshot{}
		}
		m.Phone[source.name] = snapshot
		if !ok {
			continue
		}
		m.progress.Signatures[source.name] = signature
		old := req.previous.Signatures[source.name]
		if signature != old && (old != "" || !source.baseline) {
			m.newReasons = append(m.newReasons, source.name)
		}
	}
}

// feedSharing is whether the user shares the phone data an item cites.
type feedSharing int

const (
	feedShared feedSharing = iota
	// feedWithdrawn: the user disconnected a source in the App or turned it
	// off for the feed.
	feedWithdrawn
	// feedSharingUnknown: the App has not reported yet what is connected.
	feedSharingUnknown
)

func (c feedCollector) sharing(item feed.Item) feedSharing {
	if c.phone == nil {
		return feedShared
	}
	facts := c.phone.CompanionAppFacts()
	result := feedShared
	for _, source := range feedPhoneSources {
		if !item.HasSource(source.name) {
			continue
		}
		switch {
		case !source.enabled(c.sources):
			return feedWithdrawn
		case !facts.Current:
			result = feedSharingUnknown
		case !slices.Contains(facts.ConnectedApps, source.name):
			return feedWithdrawn
		}
	}
	return result
}

// refreshPhone re-reads the sources an item cites.
func (c feedCollector) refreshPhone(ctx context.Context, item feed.Item, now time.Time, location *time.Location) map[string]feedPhoneSnapshot {
	ctx, cancel := context.WithTimeout(ctx, feedPhoneBudget)
	defer cancel()
	var snapshots map[string]feedPhoneSnapshot
	for _, source := range c.phoneSources() {
		if source.fullOnly || !item.HasSource(source.name) {
			continue
		}
		if snapshots == nil {
			snapshots = map[string]feedPhoneSnapshot{}
		}
		snapshots[source.name], _, _ = source.read(ctx, c.phone, now, location)
	}
	return snapshots
}

func unavailableSnapshot(err error) feedPhoneSnapshot {
	return feedPhoneSnapshot{Status: feedPhoneUnavailable, Error: err.Error()}
}

// readFeedCalendar reads the next 48 hours of events. The signature is empty
// when there are none.
func readFeedCalendar(ctx context.Context, phone feedPhoneReader, now time.Time, location *time.Location) (feedPhoneSnapshot, string, bool) {
	data, err := phone.Read(ctx, "calendar_query", map[string]string{
		"from": now.In(location).Format(time.RFC3339),
		"to":   now.Add(feedCalendarHorizon).In(location).Format(time.RFC3339),
	}, 8*time.Second)
	if err != nil {
		return unavailableSnapshot(err), "", false
	}
	raw, _ := data["events"].([]any)
	events := make([]map[string]any, 0, len(raw))
	for _, entry := range raw {
		event, ok := entry.(map[string]any)
		if !ok {
			continue
		}
		kept := map[string]any{}
		for _, key := range []string{"event_id", "title", "start_at", "end_at", "all_day", "location"} {
			if value, ok := event[key]; ok {
				kept[key] = value
			}
		}
		events = append(events, kept)
		if len(events) >= feedCalendarEventLimit {
			break
		}
	}
	signature := ""
	if len(events) > 0 {
		encoded, _ := json.Marshal(events)
		signature = feedHash(string(encoded))
	}
	return feedPhoneSnapshot{Status: feedPhoneOK, Data: map[string]any{"events": events}}, signature, true
}

// readFeedLocation reads a coarse fix and keeps only the city and district.
// The signature covers the city.
func readFeedLocation(ctx context.Context, phone feedPhoneReader, _ time.Time, _ *time.Location) (feedPhoneSnapshot, string, bool) {
	data, err := phone.Read(ctx, "location_get", map[string]any{"accuracy": "coarse", "include_address": true}, 15*time.Second)
	if err != nil {
		return unavailableSnapshot(err), "", false
	}
	address, _ := data["address"].(map[string]any)
	city, _ := address["city"].(string)
	district, _ := address["district"].(string)
	city, district = strings.TrimSpace(city), strings.TrimSpace(district)
	if city == "" && district == "" {
		return feedPhoneSnapshot{Status: feedPhoneUnavailable, Error: "the phone returned no city or district"}, "", false
	}
	kept := map[string]any{"city": city, "district": district}
	if cached, ok := data["cached"].(bool); ok && cached {
		kept["cached"] = true
	}
	if age, ok := data["age_seconds"]; ok {
		kept["age_seconds"] = age
	}
	return feedPhoneSnapshot{Status: feedPhoneOK, Data: kept}, feedHash(strings.ToLower(city)), city != ""
}

// readFeedHealth reads seven days of daily sleep, steps, workouts and resting
// heart rate, and the latest weight with its change over 30 days. It has no
// signature: health is never new material by itself.
func readFeedHealth(ctx context.Context, phone feedPhoneReader, now time.Time, location *time.Location) (feedPhoneSnapshot, string, bool) {
	local := now.In(location)
	dayStart := time.Date(local.Year(), local.Month(), local.Day(), 0, 0, 0, 0, location)
	daily, err := phone.Read(ctx, "health_query", map[string]any{
		"metrics":     []string{"sleep", "steps", "workouts", "resting_heart_rate"},
		"from":        dayStart.AddDate(0, 0, -feedHealthDays).Format(time.RFC3339),
		"to":          local.Format(time.RFC3339),
		"granularity": "day",
	}, 20*time.Second)
	if err != nil {
		return unavailableSnapshot(err), "", false
	}
	result := map[string]any{}
	if metrics, ok := daily["metrics"].(map[string]any); ok {
		switch workouts := metrics["workouts"].(type) {
		case []any:
			if len(workouts) > feedHealthWorkoutsLimit {
				metrics["workouts"] = workouts[:feedHealthWorkoutsLimit]
			}
		case map[string]any:
			for key, value := range workouts {
				if list, ok := value.([]any); ok && len(list) > feedHealthWorkoutsLimit {
					workouts[key] = list[:feedHealthWorkoutsLimit]
				}
			}
		}
		result["daily"] = metrics
	}
	if unavailable, ok := daily["unavailable"]; ok {
		result["unavailable"] = unavailable
	}
	weight, err := phone.Read(ctx, "health_query", map[string]any{
		"metrics":     []string{"body_mass"},
		"from":        local.AddDate(0, 0, -feedBodyMassDays).Format(time.RFC3339),
		"to":          local.Format(time.RFC3339),
		"granularity": "day",
	}, 20*time.Second)
	if err == nil {
		if summary := summarizeBodyMass(weight); summary != nil {
			result["weight"] = summary
		}
	}
	return feedPhoneSnapshot{Status: feedPhoneOK, Data: result}, "", false
}

// summarizeBodyMass reduces body_mass samples, newest first, to the latest
// value and its change over the range.
func summarizeBodyMass(data map[string]any) map[string]any {
	metrics, _ := data["metrics"].(map[string]any)
	mass, _ := metrics["body_mass"].(map[string]any)
	if mass == nil {
		return nil
	}
	samples, _ := mass["samples"].([]any)
	var values []map[string]any
	for _, entry := range samples {
		if sample, ok := entry.(map[string]any); ok {
			if _, ok := sample["value"].(float64); ok {
				values = append(values, sample)
			}
		}
	}
	if len(values) == 0 {
		if latest, ok := mass["latest_before_range"].(map[string]any); ok {
			return map[string]any{"unit": "kg", "latest": latest}
		}
		return nil
	}
	latest, oldest := values[0], values[len(values)-1]
	summary := map[string]any{"unit": "kg", "latest": latest}
	if len(values) > 1 {
		change := latest["value"].(float64) - oldest["value"].(float64)
		summary["change_30d"] = math.Round(change*10) / 10
	}
	return summary
}

func feedHash(text string) string {
	sum := sha256.Sum256([]byte(text))
	return hex.EncodeToString(sum[:12])
}

func sortedKeys(values map[string]string) []string {
	keys := make([]string, 0, len(values))
	for key := range values {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}
