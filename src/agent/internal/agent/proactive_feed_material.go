package agent

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math"
	"slices"
	"sort"
	"strings"
	"time"

	"aico-agent/internal/agent/contextmanager"
	"aico-agent/internal/agent/messages"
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
	feedHealthWorkoutsLimit = 20
)

// Phone sources. They match the connected_apps names the companion App reports.
const (
	feedPhoneCalendar = "calendar"
	feedPhoneLocation = "location"
	feedPhoneHealth   = "health"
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
	MemoryChanges     []feedRecord                 `json:"memory_changes,omitempty"`
	NotificationFacts []feedRecord                 `json:"notification_facts,omitempty"`
	Phone             map[string]feedPhoneSnapshot `json:"phone,omitempty"`
	FeedItems         []feedItemSummary            `json:"existing_feed_items"`
	Dismissed         []feedDismissedSummary       `json:"dismissed_items,omitempty"`

	// newReasons names the sources that changed; empty means nothing new.
	newReasons []string
	// truncated reports new records left out over the limit; they stay new
	// for a follow-up evaluation.
	truncated  bool
	cursors    map[string]string
	records    map[string]string
	signatures map[string]string
}

func (m *feedMaterial) hasNew() bool { return len(m.newReasons) > 0 }

// key identifies the new material, so repeated failures on the same material
// can be recognized and the material dropped.
func (m *feedMaterial) key() string {
	h := sha256.New()
	for _, turn := range m.Conversation {
		fmt.Fprintf(h, "m\x00%s\x00%s\x00%s\x00", turn.At, turn.Role, turn.Text)
	}
	for _, name := range sortedKeys(m.records) {
		fmt.Fprintf(h, "r\x00%s\x00%s\x00", name, m.records[name])
	}
	for _, name := range sortedKeys(m.signatures) {
		fmt.Fprintf(h, "s\x00%s\x00%s\x00", name, m.signatures[name])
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
}

type feedCollectRequest struct {
	now     time.Time
	full    bool
	trigger string
	// previous progress
	cursors    map[string]string
	records    map[string]string
	signatures map[string]string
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
		cursors:        map[string]string{},
		records:        map[string]string{},
		signatures:     map[string]string{},
	}
	for name, value := range req.signatures {
		m.signatures[name] = value
	}
	if err := c.collectConversation(m, req.cursors); err != nil {
		return nil, err
	}
	if err := c.collectDocuments(m, req.signatures["docs"]); err != nil {
		return nil, err
	}
	if err := c.collectRecords(ctx, m, req.records, req.now); err != nil {
		return nil, err
	}
	c.collectPhone(ctx, m, req.now, location, req.full, req.signatures)
	return m, nil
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
// messages with the replies between them. Compaction summaries, scheduled-task
// prompts and the replies to those prompts are not part of the user's
// conversation. Only a new user message makes the conversation new material.
func (c feedCollector) collectConversation(m *feedMaterial, previous map[string]string) error {
	for folder, cursor := range previous {
		m.cursors[folder] = cursor
	}
	users := 0
	for _, folder := range c.folders {
		list, err := contextmanager.ReadCurrentSessionMessages(folder)
		if err != nil {
			return err
		}
		after, _ := time.Parse(time.RFC3339Nano, m.cursors[folder])
		latest := after
		scheduled := false
		for _, message := range list {
			if message.Timestamp.IsZero() || !message.Timestamp.After(after) {
				continue
			}
			if message.Timestamp.After(latest) {
				latest = message.Timestamp
			}
			text := strings.TrimSpace(message.Content)
			if message.CompactionSummary || text == "" {
				continue
			}
			at := message.Timestamp.Format(time.RFC3339)
			switch message.Role {
			case messages.MessageRoleUser:
				scheduled = strings.HasPrefix(text, "Scheduled task ")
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
		if !latest.IsZero() {
			m.cursors[folder] = latest.Format(time.RFC3339Nano)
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

func (c feedCollector) collectDocuments(m *feedMaterial, previous string) error {
	docs, err := c.docs.Read()
	if err != nil {
		return err
	}
	m.UserProfile, m.CurrentMatters = docs.User, docs.Now
	signature := ""
	if !docs.empty() {
		signature = feedHash(docs.User + "\x00" + docs.Now)
	}
	m.signatures["docs"] = signature
	if signature != previous {
		m.newReasons = append(m.newReasons, "documents")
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
				m.records[key] = fingerprint
				if store.facts && feedExpiresWithin(record.ExpiresAt, now, feedFactExpiryHorizon) {
					expiring = append(expiring, shown)
				}
				continue
			}
			changed++
			if len(*store.target) >= feedRecordChangeLimit {
				m.truncated = true
				if old, ok := previous[key]; ok {
					m.records[key] = old
				}
				continue
			}
			m.records[key] = fingerprint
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

// wantsPhone reports whether collect would read any phone source.
func (c feedCollector) wantsPhone(full bool) bool {
	if c.phone == nil {
		return false
	}
	connected := c.phone.CompanionAppFacts().ConnectedApps
	return (c.sources.CalendarOrDefault() && slices.Contains(connected, feedPhoneCalendar)) ||
		(c.sources.LocationOrDefault() && slices.Contains(connected, feedPhoneLocation)) ||
		(full && c.sources.HealthOrDefault() && slices.Contains(connected, feedPhoneHealth))
}

// collectPhone reads the phone sources the user connected in the App and
// enabled for the feed, within one shared budget. Health is read only by a
// full evaluation and is never new material by itself.
func (c feedCollector) collectPhone(ctx context.Context, m *feedMaterial, now time.Time, location *time.Location, full bool, previous map[string]string) {
	if c.phone == nil {
		return
	}
	connected := c.phone.CompanionAppFacts().ConnectedApps
	enabled := func(name string, on bool) bool { return on && slices.Contains(connected, name) }
	ctx, cancel := context.WithTimeout(ctx, feedPhoneBudget)
	defer cancel()
	snapshots := map[string]feedPhoneSnapshot{}
	if enabled(feedPhoneCalendar, c.sources.CalendarOrDefault()) {
		snapshot, signature, ok := readFeedCalendar(ctx, c.phone, now, location)
		snapshots[feedPhoneCalendar] = snapshot
		if ok {
			m.signatures[feedPhoneCalendar] = signature
			if signature != previous[feedPhoneCalendar] {
				m.newReasons = append(m.newReasons, feedPhoneCalendar)
			}
		}
	}
	if enabled(feedPhoneLocation, c.sources.LocationOrDefault()) {
		snapshot, city, ok := readFeedLocation(ctx, c.phone)
		snapshots[feedPhoneLocation] = snapshot
		if ok && city != "" {
			signature := feedHash(strings.ToLower(city))
			m.signatures[feedPhoneLocation] = signature
			if old := previous[feedPhoneLocation]; old != "" && old != signature {
				m.newReasons = append(m.newReasons, feedPhoneLocation)
			}
		}
	}
	if full && enabled(feedPhoneHealth, c.sources.HealthOrDefault()) {
		snapshots[feedPhoneHealth] = readFeedHealth(ctx, c.phone, now, location)
	}
	if len(snapshots) > 0 {
		m.Phone = snapshots
	}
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
func readFeedLocation(ctx context.Context, phone feedPhoneReader) (feedPhoneSnapshot, string, bool) {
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
	return feedPhoneSnapshot{Status: feedPhoneOK, Data: kept}, city, true
}

// readFeedHealth reads seven days of daily sleep, steps, workouts and resting
// heart rate, and the latest weight with its change over 30 days.
func readFeedHealth(ctx context.Context, phone feedPhoneReader, now time.Time, location *time.Location) feedPhoneSnapshot {
	local := now.In(location)
	dayStart := time.Date(local.Year(), local.Month(), local.Day(), 0, 0, 0, 0, location)
	daily, err := phone.Read(ctx, "health_query", map[string]any{
		"metrics":     []string{"sleep", "steps", "workouts", "resting_heart_rate"},
		"from":        dayStart.AddDate(0, 0, -feedHealthDays).Format(time.RFC3339),
		"to":          local.Format(time.RFC3339),
		"granularity": "day",
	}, 20*time.Second)
	if err != nil {
		return unavailableSnapshot(err)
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
	return feedPhoneSnapshot{Status: feedPhoneOK, Data: result}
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
