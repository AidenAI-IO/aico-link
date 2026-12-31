package agent

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"sync"
	"time"
	"unicode/utf8"

	"aico-agent/internal/feed"
)

// The debug page keeps a short in-memory history of evaluations and
// deliveries, with every tool call they made. Nothing here is persisted.
const (
	feedDebugKeep = 10
	// feedDebugTextLimit bounds the arguments and the result kept per call.
	feedDebugTextLimit = 2048
	feedDebugURLLimit  = 50
	// Only the latest evaluation keeps its material, and only up to this size.
	feedDebugMaterialLimit = 256 << 10
)

const (
	feedDebugEvaluation = "evaluation"
	feedDebugDelivery   = "delivery"

	feedCallerModel = "model"
	feedCallerBoard = "board"
)

// Evaluation outcomes.
const (
	feedOutcomeCancelled       = "cancelled"
	feedOutcomeCollectFailed   = "collect_failed"
	feedOutcomeNoNewMaterial   = "no_new_material"
	feedOutcomeMaterialDropped = "material_dropped"
	feedOutcomeFailed          = "failed"
	// feedOutcomeDiscarded: the feed was cleared or its sources changed
	// before the result could be committed.
	feedOutcomeDiscarded = "discarded"
	feedOutcomeRetry     = "kept_for_retry"
	feedOutcomeCommitted = "committed"
)

// Delivery outcomes.
const (
	feedOutcomeInApp           = "in_app"
	feedOutcomeDeferred        = "deferred"
	feedOutcomeNoRoute         = "no_route"
	feedOutcomeNothingSendable = "nothing_sendable"
	feedOutcomeDisabled        = "disabled"
	feedOutcomeSent            = "sent"
	feedOutcomeRefused         = "refused"
	feedOutcomeSendFailed      = "send_failed"
)

// feedDebugCall is one tool call. Arguments and results are cut to a preview;
// the byte counts give their full size.
type feedDebugCall struct {
	Tool        string    `json:"tool"`
	Caller      string    `json:"caller"`
	StartedAt   time.Time `json:"started_at"`
	DurationMS  int64     `json:"duration_ms"`
	Input       string    `json:"input,omitempty"`
	InputBytes  int       `json:"input_bytes"`
	Output      string    `json:"output,omitempty"`
	OutputBytes int       `json:"output_bytes"`
	// OutputClipped reports that Output is a preview of a longer result.
	OutputClipped bool   `json:"output_clipped,omitempty"`
	Error         string `json:"error,omitempty"`
	// URLs are the pages the result showed, which items may cite.
	URLs []string `json:"urls,omitempty"`
}

// feedDebugRun is one evaluation or one delivery. A run in progress has no
// FinishedAt.
type feedDebugRun struct {
	ID            string     `json:"id"`
	Type          string     `json:"type"`
	Trigger       string     `json:"trigger,omitempty"`
	Manual        bool       `json:"manual,omitempty"`
	Full          bool       `json:"full,omitempty"`
	DiscoveryOpen bool       `json:"discovery_open,omitempty"`
	StartedAt     time.Time  `json:"started_at"`
	FinishedAt    *time.Time `json:"finished_at,omitempty"`
	Outcome       string     `json:"outcome,omitempty"`
	Detail        string     `json:"detail,omitempty"`
	NewReasons    []string   `json:"new_reasons,omitempty"`
	Published     int        `json:"published,omitempty"`
	Removed       int        `json:"removed,omitempty"`
	Failed        int        `json:"failed,omitempty"`
	Capped        bool       `json:"capped,omitempty"`
	// ItemIDs are the items an evaluation stored or a delivery handled.
	ItemIDs   []string `json:"item_ids,omitempty"`
	CallCount int      `json:"call_count"`
	// Repeats counts later deliveries merged into this one because they
	// made no calls and ended the same way, such as while the phone is away.
	Repeats int `json:"repeats,omitempty"`
	// Only the detail of a run carries the calls and the material.
	HasMaterial bool            `json:"has_material,omitempty"`
	Calls       []feedDebugCall `json:"calls,omitempty"`
	Material    json.RawMessage `json:"material,omitempty"`
}

// feedDebugLog holds the latest runs of each type, oldest first.
type feedDebugLog struct {
	mu          sync.Mutex
	now         func() time.Time
	evaluations []*feedDebugRun
	deliveries  []*feedDebugRun
}

// start records a new run. Its trace is how the code doing the work adds to it.
func (l *feedDebugLog) start(kind, id string, setup func(*feedDebugRun)) *feedTrace {
	run := &feedDebugRun{ID: id, Type: kind, StartedAt: l.now().UTC()}
	if setup != nil {
		setup(run)
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	list := &l.evaluations
	if kind == feedDebugDelivery {
		list = &l.deliveries
	} else {
		// Only the latest evaluation keeps material, even one that ends
		// before collecting its own.
		for _, older := range l.evaluations {
			older.Material = nil
		}
	}
	*list = append(*list, run)
	if len(*list) > feedDebugKeep {
		*list = slices.Delete(*list, 0, len(*list)-feedDebugKeep)
	}
	return &feedTrace{log: l, run: run}
}

// reset forgets every run. A run still in progress keeps its trace but is no
// longer listed.
func (l *feedDebugLog) reset() {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.evaluations, l.deliveries = nil, nil
}

// summaries returns copies of the runs without calls and material, newest
// first.
func (l *feedDebugLog) summaries(kind string) []feedDebugRun {
	l.mu.Lock()
	defer l.mu.Unlock()
	list := l.evaluations
	if kind == feedDebugDelivery {
		list = l.deliveries
	}
	out := make([]feedDebugRun, 0, len(list))
	for i := len(list) - 1; i >= 0; i-- {
		run := list[i].copyLocked()
		run.Calls, run.Material = nil, nil
		out = append(out, run)
	}
	return out
}

// detail returns a copy of one run with its calls and material.
func (l *feedDebugLog) detail(id string) (feedDebugRun, bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, run := range slices.Concat(l.evaluations, l.deliveries) {
		if run.ID == id {
			return run.copyLocked(), true
		}
	}
	return feedDebugRun{}, false
}

func (r *feedDebugRun) copyLocked() feedDebugRun {
	out := *r
	out.NewReasons = slices.Clone(r.NewReasons)
	out.ItemIDs = slices.Clone(r.ItemIDs)
	out.Calls = slices.Clone(r.Calls)
	for i := range out.Calls {
		out.Calls[i].URLs = slices.Clone(out.Calls[i].URLs)
	}
	out.Material = slices.Clone(r.Material)
	out.HasMaterial = len(r.Material) > 0
	if r.FinishedAt != nil {
		at := *r.FinishedAt
		out.FinishedAt = &at
	}
	return out
}

// feedTrace adds to one run. A nil trace records nothing, so code that also
// runs outside a recorded run needs no checks.
type feedTrace struct {
	log *feedDebugLog
	run *feedDebugRun
}

func (t *feedTrace) update(fn func(*feedDebugRun)) {
	if t == nil {
		return
	}
	t.log.mu.Lock()
	defer t.log.mu.Unlock()
	fn(t.run)
}

func (t *feedTrace) finish(outcome, detail string) {
	if t == nil {
		return
	}
	at := t.log.now().UTC()
	t.log.mu.Lock()
	defer t.log.mu.Unlock()
	run := t.run
	run.FinishedAt, run.Outcome, run.Detail = &at, outcome, detail
	list := t.log.deliveries
	if run.Type != feedDebugDelivery || len(list) < 2 || list[len(list)-1] != run {
		return
	}
	if previous := list[len(list)-2]; previous.repeatedBy(run) {
		previous.Repeats++
		previous.FinishedAt = &at
		t.log.deliveries = list[:len(list)-1]
	}
}

func (r *feedDebugRun) repeatedBy(next *feedDebugRun) bool {
	return r.FinishedAt != nil && r.CallCount == 0 && next.CallCount == 0 &&
		r.Outcome == next.Outcome && r.Detail == next.Detail && slices.Equal(r.ItemIDs, next.ItemIDs)
}

// setMaterial keeps the material of this evaluation; starting it already
// dropped that of older ones.
func (t *feedTrace) setMaterial(material any) {
	if t == nil {
		return
	}
	encoded, err := json.Marshal(material)
	if err != nil {
		return
	}
	if len(encoded) > feedDebugMaterialLimit {
		encoded, _ = json.Marshal(map[string]any{
			"truncated": true, "bytes": len(encoded),
			"preview": clipFeedDebugText(string(encoded), feedDebugMaterialLimit/2),
		})
	}
	t.log.mu.Lock()
	defer t.log.mu.Unlock()
	t.run.Material = encoded
}

// call records one tool call that started at started.
func (t *feedTrace) call(caller, tool, input, output string, err error, started time.Time) {
	if t == nil {
		return
	}
	call := feedDebugCall{
		Tool: tool, Caller: caller, StartedAt: started.UTC(),
		DurationMS: time.Since(started).Milliseconds(),
		Input:      clipFeedDebugText(input, feedDebugTextLimit), InputBytes: len(input),
		Output: clipFeedDebugText(output, feedDebugTextLimit), OutputBytes: len(output),
		OutputClipped: len(output) > feedDebugTextLimit,
	}
	if err != nil {
		call.Error = err.Error()
	}
	for _, url := range feedURLs(output) {
		if len(call.URLs) == feedDebugURLLimit {
			break
		}
		if !slices.Contains(call.URLs, url) {
			call.URLs = append(call.URLs, url)
		}
	}
	t.update(func(run *feedDebugRun) {
		run.Calls = append(run.Calls, call)
		run.CallCount++
	})
}

// clipFeedDebugText cuts text to at most limit bytes on a character boundary.
func clipFeedDebugText(text string, limit int) string {
	if len(text) <= limit {
		return text
	}
	cut := limit
	for cut > 0 && !utf8.RuneStart(text[cut]) {
		cut--
	}
	return text[:cut] + "…"
}

type feedTraceKey struct{}

// withFeedTrace lets the board's own calls, such as phone reads, find the run
// they belong to.
func withFeedTrace(ctx context.Context, trace *feedTrace) context.Context {
	if trace == nil {
		return ctx
	}
	return context.WithValue(ctx, feedTraceKey{}, trace)
}

func feedTraceFrom(ctx context.Context) *feedTrace {
	trace, _ := ctx.Value(feedTraceKey{}).(*feedTrace)
	return trace
}

// feedTracedPhone records the phone reads of the run in the context.
type feedTracedPhone struct{ feedPhoneReader }

func (p feedTracedPhone) Read(ctx context.Context, command string, payload any, timeout time.Duration) (map[string]any, error) {
	trace := feedTraceFrom(ctx)
	started := time.Now()
	data, err := p.feedPhoneReader.Read(ctx, command, payload, timeout)
	if trace != nil {
		input, _ := json.Marshal(payload)
		var output []byte
		if data != nil {
			output, _ = json.Marshal(data)
		}
		trace.call(feedCallerBoard, command, string(input), string(output), err, started)
	}
	return data, err
}

// feedManualRun is an evaluation requested from the debug page.
type feedManualRun struct{ full bool }

func (m *feedManualRun) fullReview() bool { return m != nil && m.full }

var (
	errFeedDisabled = errors.New("proactive feed is disabled")
	errFeedBusy     = errors.New("an evaluation is already running or requested")
)

// RequestRun starts an evaluation as if one were due. It calls the model even
// without new material; full adds the daily sources. The result is committed
// and notified like any other evaluation, so it also moves the next checks.
func (s *proactiveFeedService) RequestRun(full bool) error {
	if !s.config().ProactiveFeed.EnabledOrDefault() {
		return errFeedDisabled
	}
	s.mu.Lock()
	if s.evaluating || s.manual != nil {
		s.mu.Unlock()
		return errFeedBusy
	}
	s.manual = &feedManualRun{full: full}
	s.mu.Unlock()
	s.kick()
	return nil
}

// feedDebugSnapshot is everything the debug page shows about the feed.
type feedDebugSnapshot struct {
	Now           time.Time              `json:"now"`
	Enabled       bool                   `json:"enabled"`
	Frequency     feed.Frequency         `json:"notification_frequency"`
	Sources       map[string]bool        `json:"sources"`
	Timezone      string                 `json:"timezone"`
	Schedule      feedDebugSchedule      `json:"schedule"`
	State         feed.RunState          `json:"state"`
	StateUnsaved  bool                   `json:"state_unsaved"`
	Runtime       feedDebugRuntime       `json:"runtime"`
	Notifications feedDebugNotifications `json:"notifications"`
	Phone         *feedDebugPhone        `json:"phone,omitempty"`
	// Preferences is the feed_preferences the next evaluation would get.
	Preferences *feed.Preferences `json:"feed_preferences,omitempty"`
	Items       []feedDebugItem   `json:"items"`
	Dismissed   []feed.Dismissal  `json:"dismissed"`
	Evaluations []feedDebugRun    `json:"evaluations"`
	Deliveries  []feedDebugRun    `json:"deliveries"`
}

type feedDebugSchedule struct {
	NextEvalAt time.Time `json:"next_eval_at"`
	// NextTrigger is the trigger the next evaluation will have if nothing
	// changes before it.
	NextTrigger string             `json:"next_trigger"`
	FullEvalDue bool               `json:"full_eval_due"`
	RecheckDue  bool               `json:"recheck_due"`
	Discovery   feedDebugDiscovery `json:"discovery"`
}

// feedDebugItem is a live item with the user's reaction to it.
type feedDebugItem struct {
	feed.Item
	Feedback string `json:"feedback,omitempty"`
	// FeedbackUsed reports whether the reaction can accompany this item
	// in an evaluation, even if the item has no topic.
	FeedbackUsed bool `json:"feedback_used,omitempty"`
}

// feedDebugDiscovery is what is left of today's discovery quota, lowered when
// feed_preferences asks for fewer. A regular check may use it only when the
// user said or saved something new.
type feedDebugDiscovery struct {
	ItemsLeft         int `json:"items_left"`
	NotificationsLeft int `json:"notifications_left"`
}

type feedDebugRuntime struct {
	Evaluating    bool       `json:"evaluating"`
	ManualPending bool       `json:"manual_pending"`
	EvalWakeAt    *time.Time `json:"eval_wake_at,omitempty"`
	// WakeAt is the MCU wake-up armed for the next step.
	WakeAt       *time.Time `json:"wake_at,omitempty"`
	RouteBlocked bool       `json:"route_blocked"`
}

type feedDebugNotifications struct {
	Pending int `json:"pending"`
	// NextNotifyAt is the earliest notify_at among pending items, even one
	// already past.
	NextNotifyAt *time.Time `json:"next_notify_at,omitempty"`
	// NextSlotAt is the earliest time the frequency allows a notification.
	NextSlotAt time.Time `json:"next_slot_at"`
	SlotOpen   bool      `json:"slot_open"`
}

type feedDebugPhone struct {
	Connected     bool     `json:"connected"`
	AppState      string   `json:"app_state,omitempty"`
	Foreground    bool     `json:"foreground"`
	Reported      bool     `json:"reported"`
	Known         bool     `json:"known"`
	ConnectedApps []string `json:"connected_apps"`
}

func (s *proactiveFeedService) debugSnapshot() feedDebugSnapshot {
	now := s.now()
	cfg := s.config()
	location := s.location(cfg)
	s.stateMu.Lock()
	state, unsaved := s.loadStateLocked(), s.unsaved != nil
	s.stateMu.Unlock()
	next := state.NextEvalAt(now)
	trigger := feedTriggerScheduled
	if state.RecheckDue(next) {
		trigger = feedTriggerRecheck
	}
	if state.FullEvalDue(next) {
		trigger = feedTriggerDaily
	}
	sources := cfg.ProactiveFeed.Sources
	snapshot := feedDebugSnapshot{
		Now: now.UTC(), Enabled: cfg.ProactiveFeed.EnabledOrDefault(),
		Frequency: cfg.ProactiveFeed.FrequencyOrDefault(),
		Sources: map[string]bool{
			feed.SourceCalendar: sources.CalendarOrDefault(),
			feed.SourceLocation: sources.LocationOrDefault(),
			feed.SourceHealth:   sources.HealthOrDefault(),
		},
		Timezone: location.String(),
		Schedule: feedDebugSchedule{
			NextEvalAt: next.UTC(), NextTrigger: trigger,
			FullEvalDue: state.FullEvalDue(now), RecheckDue: state.RecheckDue(now),
		},
		State: state, StateUnsaved: unsaved,
		Dismissed:   s.store.Dismissed(),
		Evaluations: s.debug.summaries(feedDebugEvaluation),
		Deliveries:  s.debug.summaries(feedDebugDelivery),
	}
	// Items, reactions and preferences come from one read, as in an evaluation.
	store, shared := s.store.Snapshot(), s.feedbackSources(cfg)
	snapshot.Preferences = store.Preferences(shared)
	items, notify := state.DiscoveryQuota(now, location, snapshot.Preferences.FewerDiscoveries())
	snapshot.Schedule.Discovery = feedDebugDiscovery{ItemsLeft: items, NotificationsLeft: notify}
	live, _ := store.List(feed.MaxItems, "")
	snapshot.Items = make([]feedDebugItem, 0, len(live))
	for _, item := range live {
		snapshot.Items = append(snapshot.Items, feedDebugItem{
			Item: item, Feedback: store.Feedback(item.ID),
			FeedbackUsed: store.ModelFeedback(item.ID, shared) != "",
		})
	}
	if snapshot.Dismissed == nil {
		snapshot.Dismissed = []feed.Dismissal{}
	}
	s.mu.Lock()
	snapshot.Runtime = feedDebugRuntime{
		Evaluating: s.evaluating, ManualPending: s.manual != nil,
		EvalWakeAt: optionalFeedTime(s.evalWakeAt), RouteBlocked: s.routeBlocked,
	}
	if s.systemArmed {
		snapshot.Runtime.WakeAt = optionalFeedTime(s.systemAt)
	}
	s.mu.Unlock()
	pending := s.store.Pending()
	slot := feed.NextNotificationSlot(cfg.ProactiveFeed.FrequencyOrDefault(), state.Delivery, now, location)
	snapshot.Notifications = feedDebugNotifications{
		Pending: len(pending), NextNotifyAt: optionalFeedTime(s.store.NextNotifyAt(time.Time{})),
		NextSlotAt: slot.UTC(), SlotOpen: !slot.After(now),
	}
	if s.notifier != nil {
		status := s.notifier.Status()
		phone := &feedDebugPhone{
			Connected: status.Connected, AppState: status.AppState,
			Foreground: proactiveAppInForeground(status), Reported: true,
			ConnectedApps: []string{},
		}
		if s.phoneFacts != nil {
			facts := s.phoneFacts()
			phone.Known, phone.Reported = facts.Known, facts.Current
			phone.ConnectedApps = append(phone.ConnectedApps, facts.ConnectedApps...)
		}
		snapshot.Phone = phone
	}
	return snapshot
}

func optionalFeedTime(at time.Time) *time.Time {
	if at.IsZero() {
		return nil
	}
	at = at.UTC()
	return &at
}
