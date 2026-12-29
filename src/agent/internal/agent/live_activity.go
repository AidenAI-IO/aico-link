package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"aico-agent/internal/agent/speech"
	"aico-agent/internal/agenttask"
)

const (
	LiveActivityStatusRunning   = "running"
	LiveActivityStatusReady     = "ready"
	LiveActivityStatusNeedsApp  = "needs_app"
	LiveActivityStatusNeedsUser = "needs_user"
	LiveActivityStatusCompleted = "completed"
	LiveActivityStatusFailed    = "failed"
	LiveActivityStatusCanceled  = "canceled"

	liveActivityFinalStateRetention = 5 * time.Minute
	liveActivityCompletedRetention  = 30 * time.Second
	liveActivityLocalNotifyInterval = 750 * time.Millisecond
	liveActivityLocalNotifyTimeout  = time.Second
)

// LiveActivityState is one request's snapshot for the phone. Status is the
// task lifecycle; Display is everything the phone shows, already in the Agent
// language.
type LiveActivityState struct {
	RequestID     string              `json:"request_id"`
	PhoneID       string              `json:"phone_id,omitempty"`
	Locale        string              `json:"locale"`
	Status        string              `json:"status"`
	TaskTitle     string              `json:"task_title"`
	Display       LiveActivityDisplay `json:"display"`
	Progress      float64             `json:"progress,omitempty"`
	ShowsProgress bool                `json:"shows_progress"`
	CanStop       bool                `json:"can_stop"`
	// Voice is independent of task progress, including while no task runs.
	VoiceActive bool       `json:"voice_active"`
	StartedAt   time.Time  `json:"started_at"`
	UpdatedAt   time.Time  `json:"updated_at"`
	EndedAt     *time.Time `json:"ended_at,omitempty"`

	observingScreen bool
}

// MarshalJSON adds local_display to every snapshot: the words for what the
// phone shows on its own, which it keeps for when the board is unreachable.
func (s LiveActivityState) MarshalJSON() ([]byte, error) {
	type wire LiveActivityState
	return json.Marshal(struct {
		wire
		LocalDisplay LiveActivityLocalDisplay `json:"local_display"`
	}{wire: wire(s), LocalDisplay: liveActivityLocalDisplayIn(s.Locale)})
}

func liveActivityCancelingDisplay(locale string) LiveActivityDisplay {
	var state LiveActivityState
	state.show(locale, LiveActivityStageCanceling, nil, liveActivityFinishingOperation.in(locale), nil)
	return state.Display
}

// LiveActivityDisplay is the phone's layout input. The phone draws these
// fields as given and keys only colour, icon, and timer on Stage.
type LiveActivityDisplay struct {
	Stage string `json:"stage"`
	// Title heads the expanded view and the lock screen.
	Title string `json:"title"`
	// Short is the compact Dynamic Island word, at most
	// liveActivityShortMaxZH or liveActivityShortMaxEN characters.
	Short string `json:"short"`
	// Detail is the current step.
	Detail string `json:"detail"`
	// ToolLabel names the tool the step uses, if any.
	ToolLabel string `json:"tool_label,omitempty"`
	// TimerStartedAt starts the elapsed timer; nil shows no timer.
	TimerStartedAt *time.Time `json:"timer_started_at,omitempty"`
}

// LiveActivityLocalDisplay holds the words for what the phone shows on its
// own: standby and its USB connection states while it cannot ask the board,
// a stop it is waiting on, its voice session, and its control buttons. The
// board writes every word; the phone only decides when each applies.
type LiveActivityLocalDisplay struct {
	Standby      LiveActivityDisplay `json:"standby"`
	Connecting   LiveActivityDisplay `json:"connecting"`
	Connected    LiveActivityDisplay `json:"connected"`
	Disconnected LiveActivityDisplay `json:"disconnected"`
	// Stopping is the canceling display a stop tap shows before the board answers.
	Stopping LiveActivityDisplay `json:"stopping"`
	// SpeakingTitle and SpeakingShort replace standby while a reply plays.
	SpeakingTitle string `json:"speaking_title"`
	SpeakingShort string `json:"speaking_short"`
	// VoiceActiveTitle describes a voice session while nothing plays.
	VoiceActiveTitle string `json:"voice_active_title"`
	// Control button labels.
	EndVoice    string `json:"end_voice"`
	EndingVoice string `json:"ending_voice"`
	StopTask    string `json:"stop_task"`
}

func liveActivityLocalDisplayIn(locale string) LiveActivityLocalDisplay {
	locale = liveActivityLocale(locale)
	phoneState := func(stage string, detail liveActivityCopy) LiveActivityDisplay {
		var state LiveActivityState
		state.show(locale, stage, nil, detail.in(locale), nil)
		return state.Display
	}
	return LiveActivityLocalDisplay{
		Standby:          phoneState(LiveActivityStageStandby, liveActivityCopy{}),
		Connecting:       phoneState(LiveActivityStageConnecting, liveActivityConnectingDetail),
		Connected:        phoneState(LiveActivityStageConnected, liveActivityConnectedDetail),
		Disconnected:     phoneState(LiveActivityStageDisconnected, liveActivityDisconnectedDetail),
		Stopping:         liveActivityCancelingDisplay(locale),
		SpeakingTitle:    liveActivityVoiceSpeaking.title.in(locale),
		SpeakingShort:    liveActivityVoiceSpeaking.short.in(locale),
		VoiceActiveTitle: liveActivityVoiceActive.in(locale),
		EndVoice:         liveActivityEndVoice.in(locale),
		EndingVoice:      liveActivityEndingVoice.in(locale),
		StopTask:         liveActivityStopTask.in(locale),
	}
}

type LiveActivityManager struct {
	disabled           atomic.Bool
	voiceActive        atomic.Bool
	mu                 sync.Mutex
	states             map[string]LiveActivityState
	activeRequestID    string
	waitingPhones      map[string]string // Retained after the completed activity expires.
	waitingTasks       []agenttask.Task  // Oldest first; see SetWaiting.
	logger             *Logger
	locale             atomic.Value
	localNotifyMu      sync.RWMutex
	localNotifier      func(context.Context, string) error
	localNotifyQueue   chan struct{}
	localNotifyStarted bool
}

func NewLiveActivityManager(cfg LiveActivityConfig, locale string, logger *Logger) *LiveActivityManager {
	if !cfg.EnabledOrDefault() {
		return nil
	}
	return newReloadableLiveActivityManager(cfg, locale, logger)
}

func newReloadableLiveActivityManager(cfg LiveActivityConfig, locale string, logger *Logger) *LiveActivityManager {
	manager := &LiveActivityManager{
		states: make(map[string]LiveActivityState),
		logger: logger,
	}
	manager.locale.Store(liveActivityLocale(locale))
	manager.disabled.Store(!cfg.EnabledOrDefault())
	return manager
}

// currentLocale returns the language the snapshot's words are in.
func (m *LiveActivityManager) currentLocale() string {
	if m == nil {
		return localeEnglishUS
	}
	locale, _ := m.locale.Load().(string)
	return liveActivityLocale(locale)
}

func (m *LiveActivityManager) StartTask(requestID, title string, phoneIDs ...string) *LiveActivityState {
	if m == nil || m.disabled.Load() || strings.TrimSpace(requestID) == "" {
		return nil
	}
	m.logger.Info("Starting live activity task: %s, %s", requestID, title)
	phoneID := ""
	if len(phoneIDs) > 0 {
		phoneID = firstNonEmptyString(phoneIDs)
	}
	now := time.Now()
	locale := m.currentLocale()
	state := LiveActivityState{
		RequestID:   strings.TrimSpace(requestID),
		PhoneID:     strings.TrimSpace(phoneID),
		Locale:      locale,
		TaskTitle:   truncateLiveActivityText(firstNonEmptyString([]string{title, liveActivityDefaultTitle.in(locale)}), 80),
		Progress:    0.05,
		CanStop:     true,
		VoiceActive: m.voiceActive.Load(),
		StartedAt:   now,
		UpdatedAt:   now,
	}
	state.show(locale, LiveActivityStageThinking, nil, liveActivityProcessingRequest.in(locale), &now)
	m.mu.Lock()
	m.states[state.RequestID] = state
	m.activeRequestID = state.RequestID
	m.mu.Unlock()
	m.publish(state.RequestID, false)
	return &state
}

func (m *LiveActivityManager) UpdateFromRunEvent(requestID string, event RunEvent) *LiveActivityState {
	if m == nil || strings.TrimSpace(requestID) == "" {
		return nil
	}
	m.mu.Lock()
	requestID = strings.TrimSpace(requestID)
	state, ok := m.states[requestID]
	if !ok || state.EndedAt != nil || state.Display.Stage == LiveActivityStageCanceling {
		m.mu.Unlock()
		return nil
	}
	// A device CLI shell already reported its inner actions. Keep their state
	// unless the shell reports a new failure.
	if event.liveActivityHandled && ((!event.IsError && event.ToolError == nil) ||
		state.waiting() || state.Display.Stage == LiveActivityStageRecovering) {
		m.mu.Unlock()
		return &state
	}
	locale := m.currentLocale()
	state.Locale = locale
	if !state.apply(event, locale) {
		m.mu.Unlock()
		return &state
	}
	state.UpdatedAt = time.Now()
	m.states[requestID] = state
	m.activeRequestID = requestID
	m.mu.Unlock()
	m.publish(requestID, false)
	return &state
}

// apply moves the snapshot to what the event shows and reports whether the
// display changed.
func (s *LiveActivityState) apply(event RunEvent, locale string) bool {
	now := event.Timestamp
	if now.IsZero() {
		now = time.Now()
	}
	switch event.Type {
	case runEventModelTurnStart:
		// A pending takeover or a closed Aico App stays on screen while the
		// model decides what to do about it.
		if s.waiting() {
			return false
		}
		s.observingScreen = event.ObservingScreen
		if s.observingScreen {
			s.show(locale, LiveActivityStageObserving, nil, liveActivityAnalyzingScreen.in(locale), &now)
		} else {
			s.show(locale, LiveActivityStageThinking, nil, liveActivityAnalyzingTask.in(locale), &now)
		}
	case runEventReasoningDelta:
		if strings.TrimSpace(event.ReasoningContent) == "" || s.waiting() || s.observingScreen || s.Display.Stage == LiveActivityStageThinking {
			return false
		}
		// Raw reasoning is not a display summary; show fixed copy instead.
		s.show(locale, LiveActivityStageThinking, nil, liveActivityAnalyzingTask.in(locale), &now)
	case "role_output", "assistant_output":
		if s.waiting() {
			return false
		}
		if speech.ExtractText(event.Content) != "" {
			// An answer shows what will be spoken, never its markup.
			s.show(locale, LiveActivityStageAnswering, nil, liveActivityResultText(event.Content), nil)
			break
		}
		detail := liveActivityStepFromRoleOutput(event, locale)
		timer := s.Display.TimerStartedAt
		if s.Display.Stage != LiveActivityStageThinking || timer == nil {
			timer = &now
		}
		s.show(locale, LiveActivityStageThinking, nil, detail, timer)
	case "steer":
		s.observingScreen = false
		s.show(locale, LiveActivityStageThinking, nil, liveActivityUpdatingPlan.in(locale), &now)
	case runEventToolCall:
		s.observingScreen = false
		name := strings.ToLower(strings.TrimSpace(event.ToolName))
		tool := liveActivityToolForCall(name, event.ToolInput)
		s.show(locale, tool.stage, &tool, liveActivityToolCallDetail(name, event.ToolInput, tool, locale), &now)
		s.Progress = bumpLiveActivityProgress(s.Progress)
	case runEventToolProgress:
		step, ok := liveActivityProgressSteps[event.ProgressKey]
		if !ok || s.waiting() {
			return false
		}
		timer := s.Display.TimerStartedAt
		if step.stage != s.Display.Stage || timer == nil {
			timer = &now
		}
		label := s.Display.ToolLabel
		s.show(locale, step.stage, nil, step.detail.in(locale), timer)
		s.Display.Short = step.short.in(locale)
		s.Display.ToolLabel = label
	case "tool_result":
		s.applyToolResult(event, locale)
	default:
		return false
	}
	return true
}

func (s *LiveActivityState) applyToolResult(event RunEvent, locale string) {
	name := strings.ToLower(strings.TrimSpace(event.ToolName))
	tool := liveActivityToolFor(name)
	if !liveActivityEventHasError(event) {
		switch name {
		case toolOpenApp, toolOpenURL, toolBridgeOpenApp, toolSearchLaunchApp:
			// An accepted launch does not prove the target app is on screen;
			// the next screen observation does.
			s.show(locale, LiveActivityStageObserving, &tool, liveActivityVerifyingLaunch.in(locale), nil)
		default:
			detail := tool.done.in(locale)
			if detail == "" {
				detail = liveActivityFinishedPrefix.in(locale) + tool.label.in(locale)
			}
			s.show(locale, tool.stage, &tool, detail, nil)
		}
		s.Progress = bumpLiveActivityProgress(s.Progress)
		return
	}
	if event.ToolStatus == LiveActivityStageWaitingApp || liveActivityResultNeedsApp(event, liveActivityEventErrorText(event)) {
		s.show(locale, LiveActivityStageWaitingApp, nil, liveActivityOpenAicoApp.in(locale), nil)
		return
	}
	// Errors stay off the phone: private tools can echo the user's data.
	s.show(locale, LiveActivityStageRecovering, &tool, liveActivityProblemPrefix.in(locale)+tool.label.in(locale), nil)
}

// show sets the display for a stage. A tool supplies its own compact word for
// the stages it runs in and its label for the expanded view.
func (s *LiveActivityState) show(locale, stage string, tool *liveActivityTool, detail string, timer *time.Time) {
	words := liveActivityStages[stage]
	display := LiveActivityDisplay{
		Stage:          stage,
		Title:          words.title.in(locale),
		Short:          words.short.in(locale),
		Detail:         truncateLiveActivityText(detail, 160),
		TimerStartedAt: timer,
	}
	if tool != nil {
		switch stage {
		case LiveActivityStageActing, LiveActivityStageObserving:
			if stage == tool.stage {
				display.Short = tool.short.in(locale)
			}
			display.ToolLabel = tool.label.in(locale)
		case LiveActivityStageRecovering:
			display.ToolLabel = tool.label.in(locale)
		}
	}
	s.Display = display
	switch stage {
	case LiveActivityStageWaitingApp:
		s.Status = LiveActivityStatusNeedsApp
		s.ShowsProgress = false
	case LiveActivityStageCompleted:
		s.Status = LiveActivityStatusCompleted
		s.ShowsProgress = false
	case LiveActivityStageFailed:
		s.Status = LiveActivityStatusFailed
		s.ShowsProgress = false
	case LiveActivityStageCanceled:
		s.Status = LiveActivityStatusCanceled
		s.ShowsProgress = false
	default:
		s.Status = LiveActivityStatusRunning
		s.ShowsProgress = true
	}
}

// waiting reports whether the phone is asking the user to act.
func (s *LiveActivityState) waiting() bool {
	return s.Display.Stage == LiveActivityStageWaitingApp
}

func (m *LiveActivityManager) CompleteTask(requestID, output string) *LiveActivityState {
	return m.finishTask(requestID, LiveActivityStageCompleted, firstNonEmptyString([]string{
		truncateLiveActivityText(liveActivityResultText(output), 120),
		liveActivityCompleted.in(m.currentLocale()),
	}), false)
}

var liveActivityTTSTagPattern = regexp.MustCompile(`(?i)</?tts>|\[/?tts\]`)

// liveActivityResultText is the reply's spoken summary when it has one: the
// <tts> markup is not text for the phone, and the summary is the short form.
// A reply whose speech block is empty shows its text without the markup.
func liveActivityResultText(output string) string {
	if spoken := speech.BuildText(output); spoken != "" {
		return spoken
	}
	return strings.TrimSpace(liveActivityTTSTagPattern.ReplaceAllString(output, ""))
}

// FailTask ends a task as failed. The phone shows a fixed line, never the
// error: private tools can echo the user's data in an error.
func (m *LiveActivityManager) FailTask(requestID string) *LiveActivityState {
	return m.finishTask(requestID, LiveActivityStageFailed, liveActivityFailedDetail.in(m.currentLocale()), false)
}

// FailTaskUnlessSettled fails a task only while it is still in a non-terminal
// state. Cancellation settles the task through CancelTask, and a caller that
// observes the cancellation afterwards must not overwrite that outcome with a
// failure. The check and the transition share the manager lock so both terminal
// updates cannot race.
func (m *LiveActivityManager) FailTaskUnlessSettled(requestID string) *LiveActivityState {
	return m.finishTask(requestID, LiveActivityStageFailed, liveActivityFailedDetail.in(m.currentLocale()), true)
}

func (m *LiveActivityManager) CancelTask(requestID string) *LiveActivityState {
	return m.finishTask(requestID, LiveActivityStageCanceled, liveActivityCanceled.in(m.currentLocale()), false)
}

// MarkTaskCanceling reflects the manager's accepted cancellation while the
// executor unwinds. Late model/tool events cannot revive this task's display.
func (m *LiveActivityManager) MarkTaskCanceling(requestID string) {
	if m == nil {
		return
	}
	m.mu.Lock()
	state, ok := m.states[requestID]
	if !ok || state.EndedAt != nil || state.Display.Stage == LiveActivityStageCanceling {
		m.mu.Unlock()
		return
	}
	locale := m.currentLocale()
	state.Locale = locale
	state.Display = liveActivityCancelingDisplay(locale)
	state.Status = LiveActivityStatusRunning
	state.CanStop = false
	state.ShowsProgress = false
	state.UpdatedAt = time.Now()
	m.states[requestID] = state
	m.mu.Unlock()
	m.publish(requestID, false)
}

func (m *LiveActivityManager) finishTask(requestID, stage, detail string, onlyIfUnsettled bool) *LiveActivityState {
	if m == nil || strings.TrimSpace(requestID) == "" {
		return nil
	}
	now := time.Now()
	locale := m.currentLocale()
	m.mu.Lock()
	state, ok := m.states[requestID]
	// An outcome is final: a run that returns after its cancellation must not
	// turn canceled into completed, nor restart the outcome's retention.
	if ok && (state.EndedAt != nil || (onlyIfUnsettled && !isCancelableLiveActivityStatus(state.Status))) {
		m.mu.Unlock()
		return &state
	}
	if !ok {
		m.mu.Unlock()
		return nil
	}
	state.Locale = locale
	state.show(locale, stage, nil, detail, nil)
	state.Progress = 1
	state.CanStop = false
	state.UpdatedAt = now
	state.EndedAt = &now
	m.states[requestID] = state
	m.activeRequestID = requestID
	m.mu.Unlock()
	m.publish(requestID, true)
	retention := liveActivityFinalStateRetention
	if stage == LiveActivityStageCompleted {
		retention = liveActivityCompletedRetention
	}
	m.scheduleCleanup(requestID, now, retention)
	return &state
}

func bumpLiveActivityProgress(current float64) float64 {
	if current <= 0 {
		return 0.1
	}
	next := current + 0.08
	if next > 0.92 {
		return 0.92
	}
	return next
}

// liveActivityToolCallDetail is the step for a tool call, specialized by the
// call's own arguments where they say more than the tool's generic step.
func liveActivityToolCallDetail(name, input string, tool liveActivityTool, locale string) string {
	payload, _ := liveActivityJSONObject(input)
	action := strings.ToLower(liveActivityString(payload, "action"))
	switch name {
	case toolOpenApp, toolBridgeOpenApp:
		if target := firstNonEmptyString([]string{liveActivityString(payload, "app"), liveActivityString(payload, "name")}); target != "" {
			return fmt.Sprintf(liveActivityOpeningTarget.in(locale), truncateLiveActivityText(target, 40))
		}
	case toolOpenURL:
		return liveActivityOpenURLStep(liveActivityString(payload, "url"), tool, locale)
	case toolBridgeClipboard:
		switch action {
		case "read":
			return liveActivityReadingClipboard.in(locale)
		case "write":
			return liveActivityWritingClipboard.in(locale)
		}
	case toolBridgeCalendar:
		switch action {
		case "create":
			return liveActivityCreatingEvent.in(locale)
		case "query":
			return liveActivityCheckingCalendar.in(locale)
		case "delete":
			return liveActivityDeletingEvent.in(locale)
		}
	case toolBridgeContacts:
		switch action {
		case "create":
			return liveActivityCreatingContact.in(locale)
		case "update":
			return liveActivityUpdatingContact.in(locale)
		}
	case toolBridgeNotification:
		if action == "query" {
			return liveActivityCheckingNotices.in(locale)
		}
		return liveActivitySendingNotice.in(locale)
	}
	return tool.step.in(locale)
}

func liveActivityOpenURLStep(value string, tool liveActivityTool, locale string) string {
	switch liveActivityOpenURLKind(value) {
	case "web":
		// Only the site: a path or query can carry tokens or the user's data,
		// and the Activity shows on the Lock Screen.
		if parsed, err := url.Parse(strings.TrimSpace(value)); err == nil && parsed.Hostname() != "" {
			return fmt.Sprintf(liveActivityOpeningTarget.in(locale), parsed.Hostname())
		}
		return liveActivityOpeningWebpage.in(locale)
	case "sms":
		return liveActivityOpeningMessages.in(locale)
	case "email":
		return liveActivityOpeningMail.in(locale)
	case "phone":
		return liveActivityOpeningPhone.in(locale)
	default:
		return tool.step.in(locale)
	}
}

func liveActivityStepFromRoleOutput(event RunEvent, locale string) string {
	role := strings.ToLower(strings.TrimSpace(event.Role))
	content := strings.TrimSpace(event.Content)
	if strings.HasPrefix(content, "{") {
		if step := liveActivityStepFromJSONRoleOutput(content, locale); step != "" {
			return step
		}
	}
	if role != "agent" && content != "" && !strings.HasPrefix(content, "{") && !strings.HasPrefix(content, "[") {
		return content
	}
	return liveActivityProcessingRequest.in(locale)
}

func liveActivityStepFromJSONRoleOutput(content, locale string) string {
	var payload map[string]interface{}
	if err := json.Unmarshal([]byte(content), &payload); err != nil {
		return ""
	}
	if _, ok := payload["final_answer"]; ok {
		return liveActivityPreparingAnswer.in(locale)
	}
	for _, key := range []string{"current_step", "summary", "reason"} {
		if value, ok := payload[key].(string); ok {
			if value = strings.TrimSpace(value); value != "" {
				return value
			}
		}
	}
	if plan, ok := payload["plan"].([]interface{}); ok && len(plan) > 0 {
		if first, ok := plan[0].(string); ok && strings.TrimSpace(first) != "" {
			return liveActivityPlanningPrefix.in(locale) + strings.TrimSpace(first)
		}
	}
	return ""
}

func (m *LiveActivityManager) SetLocalUpdateNotifier(notifier func(context.Context, string) error) {
	if m == nil {
		return
	}
	m.localNotifyMu.Lock()
	m.localNotifier = notifier
	queue := m.localNotifyQueue
	start := false
	if notifier != nil && queue == nil {
		queue = make(chan struct{}, 1)
		m.localNotifyQueue = queue
	}
	if notifier != nil && !m.localNotifyStarted {
		m.localNotifyStarted = true
		start = true
	}
	m.localNotifyMu.Unlock()
	if start && queue != nil {
		go m.runLocalUpdateNotifier(queue)
	}
}

func (m *LiveActivityManager) enqueueLocalUpdate() {
	if m == nil {
		return
	}
	m.localNotifyMu.RLock()
	queue := m.localNotifyQueue
	m.localNotifyMu.RUnlock()
	if queue == nil {
		return
	}
	select {
	case queue <- struct{}{}:
	default:
	}
}

func (m *LiveActivityManager) runLocalUpdateNotifier(queue <-chan struct{}) {
	var lastAttempt time.Time
	for range queue {
		if wait := liveActivityLocalNotifyInterval - time.Since(lastAttempt); !lastAttempt.IsZero() && wait > 0 {
			timer := time.NewTimer(wait)
			<-timer.C
		}
		m.localNotifyMu.RLock()
		notifier := m.localNotifier
		m.localNotifyMu.RUnlock()
		if notifier == nil {
			continue
		}
		ctx, cancel := context.WithTimeout(context.Background(), liveActivityLocalNotifyTimeout)
		err := notifier(ctx, "live_activity")
		cancel()
		lastAttempt = time.Now()
		if m.logger == nil {
			continue
		}
		if err != nil {
			m.logger.Debug("live activity: local BLE update wake unavailable: %v", err)
		} else {
			m.logger.Debug("live activity: local BLE update wake delivered")
		}
	}
}

func (m *LiveActivityManager) Snapshot(requestID string) *LiveActivityState {
	if m == nil {
		return nil
	}
	requestID = strings.TrimSpace(requestID)
	if requestID == "" {
		return nil
	}
	m.mu.Lock()
	waiting := m.waitingStateLocked(requestID)
	state, ok := m.states[requestID]
	m.mu.Unlock()
	if waiting != nil {
		return waiting
	}
	if !ok {
		return nil
	}
	state.VoiceActive = m.voiceActive.Load()
	return &state
}

// SetVoiceActive only updates the independent voice indicator. It must never
// replace a task's stage or change whether that task can be canceled.
func (m *LiveActivityManager) SetVoiceActive(active bool) {
	if m != nil && m.voiceActive.Swap(active) != active {
		m.enqueueLocalUpdate()
	}
}

// SnapshotCurrentForPhone includes standby so voice changes also have a
// snapshot when no task has run, or after the last result has expired.
func (m *LiveActivityManager) SnapshotCurrentForPhone(phoneID string) *LiveActivityState {
	if m == nil || m.disabled.Load() {
		return nil
	}
	if state := m.SnapshotActiveForPhone(phoneID); state != nil {
		return state
	}
	locale := m.currentLocale()
	return &LiveActivityState{
		RequestID: "aico_standby", PhoneID: strings.TrimSpace(phoneID),
		Locale: locale, Status: LiveActivityStatusReady,
		VoiceActive: m.voiceActive.Load(), UpdatedAt: time.Now(),
		Display: LiveActivityDisplay{
			Stage: LiveActivityStageStandby,
			Title: liveActivityStages[LiveActivityStageStandby].title.in(locale),
			Short: liveActivityStages[LiveActivityStageStandby].short.in(locale),
		},
	}
}

func (m *LiveActivityManager) SnapshotActive() *LiveActivityState {
	if m == nil {
		return nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.selectActiveLocked(func(LiveActivityState) bool { return true })
}

func (m *LiveActivityManager) SnapshotActiveForPhone(phoneID string) *LiveActivityState {
	if m == nil {
		return nil
	}
	phoneID = strings.TrimSpace(phoneID)
	if phoneID == "" {
		return m.SnapshotActive()
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.selectActiveLocked(func(state LiveActivityState) bool {
		return liveActivityStateMatchesPhoneID(state, phoneID)
	})
}

// selectActiveLocked picks the state the phone shows. Work that is still
// running wins over a finished one, so a task or chat that ends while another
// runs never hides the running one's stop control. Among equals the most
// recently selected request wins, then the most recently updated one. Work that
// waits for the user shows whenever nothing runs and no newer outcome is due.
func (m *LiveActivityManager) selectActiveLocked(match func(LiveActivityState) bool) *LiveActivityState {
	var best *LiveActivityState
	better := func(candidate LiveActivityState) bool {
		if best == nil {
			return true
		}
		if (candidate.EndedAt == nil) != (best.EndedAt == nil) {
			return candidate.EndedAt == nil
		}
		if candidate.RequestID == m.activeRequestID || best.RequestID == m.activeRequestID {
			return candidate.RequestID == m.activeRequestID
		}
		return candidate.UpdatedAt.After(best.UpdatedAt)
	}
	for _, state := range m.states {
		// A task that handed over also completed; the wait replaces that.
		if !match(state) || m.waitsLocked(state.RequestID) {
			continue
		}
		if better(state) {
			candidate := state
			best = &candidate
		}
	}
	for i := len(m.waitingTasks) - 1; i >= 0; i-- {
		task := m.waitingTasks[i]
		if best != nil && (best.EndedAt == nil || !best.EndedAt.Before(task.UpdatedAt)) {
			break
		}
		if state := m.waitingStateLocked(task.ID); state != nil && match(*state) {
			best = state
			break
		}
	}
	if best != nil {
		best.VoiceActive = m.voiceActive.Load()
	}
	return best
}

// SetWaiting replaces the finished tasks that still wait for the user, oldest
// first. They stay until settled: the work cannot go on without the user.
func (m *LiveActivityManager) SetWaiting(tasks []agenttask.Task) {
	if m == nil {
		return
	}
	sameTask := func(a, b agenttask.Task) bool { return a.ID == b.ID }
	m.mu.Lock()
	changed := !slices.EqualFunc(m.waitingTasks, tasks, sameTask)
	phones := make(map[string]string, len(tasks))
	for _, task := range tasks {
		phone := m.waitingPhones[task.ID]
		if phone == "" {
			phone = m.states[task.ID].PhoneID
		}
		phones[task.ID] = phone
	}
	m.waitingPhones = phones
	m.waitingTasks = tasks
	m.mu.Unlock()
	if changed {
		m.enqueueLocalUpdate()
	}
}

func (m *LiveActivityManager) waitsLocked(requestID string) bool {
	return slices.ContainsFunc(m.waitingTasks, func(task agenttask.Task) bool { return task.ID == requestID })
}

func (m *LiveActivityManager) waitingStateLocked(requestID string) *LiveActivityState {
	index := slices.IndexFunc(m.waitingTasks, func(task agenttask.Task) bool { return task.ID == requestID })
	if index < 0 || m.disabled.Load() {
		return nil
	}
	task, locale := m.waitingTasks[index], m.currentLocale()
	words := liveActivityTakeovers[task.Takeover.Type]
	return &LiveActivityState{
		RequestID: task.ID, PhoneID: m.waitingPhones[task.ID], Locale: locale, Status: LiveActivityStatusNeedsUser,
		TaskTitle: truncateLiveActivityText(task.Prompt, 80), CanStop: true,
		VoiceActive: m.voiceActive.Load(), StartedAt: task.CreatedAt, UpdatedAt: task.UpdatedAt,
		Display: LiveActivityDisplay{
			Stage: LiveActivityStageWaitingUser, Title: words.title.in(locale), Short: words.short.in(locale),
			Detail: truncateLiveActivityText(task.Takeover.Instruction, 160),
		},
	}
}

func (m *LiveActivityManager) publish(requestID string, final bool) {
	if m == nil {
		return
	}
	if m.logger != nil {
		m.logger.Info("Publishing live activity locally: %s, %t", requestID, final)
	}
	m.enqueueLocalUpdate()
}

func (m *LiveActivityManager) scheduleCleanup(requestID string, endedAt time.Time, after time.Duration) {
	if m == nil || after <= 0 {
		return
	}
	time.AfterFunc(after, func() {
		m.mu.Lock()
		state, ok := m.states[requestID]
		if !ok || state.EndedAt == nil || !state.EndedAt.Equal(endedAt) {
			m.mu.Unlock()
			return
		}
		delete(m.states, requestID)
		if m.activeRequestID == requestID {
			m.activeRequestID = ""
		}
		m.mu.Unlock()
		// Background phones need a wake to fetch standby (or the next task)
		// when the retained result expires, even if no more run events occur.
		m.enqueueLocalUpdate()
	})
}

// ReleaseSettled drops retained completed, failed, and canceled outcomes. A
// new user turn replaces them as a new task does: retention is only the
// longest an outcome stays when nothing else happens. Running work stays.
func (m *LiveActivityManager) ReleaseSettled() {
	if m == nil {
		return
	}
	m.mu.Lock()
	released := false
	for requestID, state := range m.states {
		if state.EndedAt == nil {
			continue
		}
		switch state.Status {
		case LiveActivityStatusCompleted, LiveActivityStatusFailed, LiveActivityStatusCanceled:
		default:
			continue
		}
		delete(m.states, requestID)
		if m.activeRequestID == requestID {
			m.activeRequestID = ""
		}
		released = true
	}
	m.mu.Unlock()
	if released {
		m.enqueueLocalUpdate()
	}
}

func liveActivityStateMatchesPhoneID(state LiveActivityState, phoneID string) bool {
	phoneID = strings.TrimSpace(phoneID)
	if phoneID == "" {
		return true
	}
	statePhoneID := strings.TrimSpace(state.PhoneID)
	return statePhoneID == "" || statePhoneID == phoneID
}

func liveActivityEventHasError(event RunEvent) bool {
	if event.ToolError != nil || event.IsError {
		return true
	}
	payload, ok := liveActivityJSONObject(event.Content)
	if !ok {
		return false
	}
	if okValue, ok := payload["ok"].(bool); ok && !okValue {
		return true
	}
	return false
}

func liveActivityEventErrorText(event RunEvent) string {
	if event.ToolError != nil && strings.TrimSpace(event.ToolError.Message) != "" {
		return strings.TrimSpace(event.ToolError.Message)
	}
	payload, ok := liveActivityJSONObject(event.Content)
	if ok {
		if value, ok := payload["error"].(string); ok && strings.TrimSpace(value) != "" {
			return strings.TrimSpace(value)
		}
	}
	return strings.TrimSpace(event.Content)
}

func liveActivityResultNeedsApp(event RunEvent, errText string) bool {
	if !liveActivityToolRequiresApp(event.ToolName) {
		return false
	}
	text := strings.ToLower(strings.TrimSpace(errText))
	for _, marker := range []string{
		"phone bridge not connected",
		"not connected",
		"connection closed",
		"command timeout",
		"write command",
		"websocket",
	} {
		if strings.Contains(text, marker) {
			return true
		}
	}
	return false
}

func liveActivityToolRequiresApp(tool string) bool {
	switch strings.ToLower(strings.TrimSpace(tool)) {
	case toolOpenURL, toolBridgeOpenApp, toolBridgeClipboard, toolBridgeCalendar, toolBridgeContacts, toolBridgeNotification,
		toolBridgeLocation, toolBridgeHealth:
		return true
	default:
		return false
	}
}

func liveActivityJSONObject(input string) (map[string]interface{}, bool) {
	input = strings.TrimSpace(input)
	if input == "" || !strings.HasPrefix(input, "{") {
		return nil, false
	}
	var payload map[string]interface{}
	if err := json.Unmarshal([]byte(input), &payload); err != nil {
		return nil, false
	}
	return payload, true
}

func liveActivityString(payload map[string]interface{}, key string) string {
	if value, ok := payload[key].(string); ok {
		return strings.TrimSpace(value)
	}
	return ""
}

func liveActivityOpenURLKind(value string) string {
	value = strings.ToLower(strings.TrimSpace(value))
	switch {
	case strings.HasPrefix(value, "http://"), strings.HasPrefix(value, "https://"):
		return "web"
	case strings.HasPrefix(value, "sms:"):
		return "sms"
	case strings.HasPrefix(value, "mailto:"):
		return "email"
	case strings.HasPrefix(value, "tel:"):
		return "phone"
	default:
		return "link"
	}
}

func truncateLiveActivityText(s string, limit int) string {
	s = strings.TrimSpace(s)
	runes := []rune(s)
	if limit <= 0 || len(runes) <= limit {
		return s
	}
	return strings.TrimSpace(string(runes[:limit-1])) + "..."
}

func isCancelableLiveActivityStatus(status string) bool {
	switch status {
	case LiveActivityStatusRunning, LiveActivityStatusNeedsApp:
		return true
	default:
		return false
	}
}

func (m *LiveActivityManager) Reconfigure(cfg LiveActivityConfig, locale string) {
	if m == nil {
		return
	}
	m.locale.Store(liveActivityLocale(locale))
	m.disabled.Store(!cfg.EnabledOrDefault())
	if !cfg.EnabledOrDefault() {
		m.mu.Lock()
		running := make([]string, 0, len(m.states))
		for requestID, state := range m.states {
			if isCancelableLiveActivityStatus(state.Status) {
				running = append(running, requestID)
			}
		}
		m.mu.Unlock()
		for _, requestID := range running {
			m.CancelTask(requestID)
		}
	}
}
