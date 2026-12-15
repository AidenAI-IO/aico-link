package main

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"aico-agent/internal/agent"
	"aico-agent/internal/agent/realtimevoice"
	"aico-agent/internal/agent/speech"
	"aico-agent/internal/agenttask"
	"aico-agent/internal/logging"
	langtools "github.com/tmc/langchaingo/tools"
)

type classicTaskTool struct {
	definition realtimevoice.Tool
	executor   realtimeVoiceToolExecutor
}

func (t classicTaskTool) Name() string        { return t.definition.Name }
func (t classicTaskTool) Description() string { return t.definition.Description }
func (t classicTaskTool) ArgsSchema() map[string]any {
	var schema map[string]any
	_ = json.Unmarshal(t.definition.Parameters, &schema)
	return schema
}
func (t classicTaskTool) Call(ctx context.Context, input string) (string, error) {
	return t.executor.call(ctx, t.Name(), input), nil
}

// Classic shares the task protocol, not the voice catalog or its delegation policy.
func classicTaskTools(runtime *agent.Runtime, tasks *agenttask.Manager) []langtools.Tool {
	executor := realtimeVoiceToolExecutor{runtime: runtime, tasks: tasks}
	var tools []langtools.Tool
	for _, definition := range agentTaskToolDefinitions(true) {
		tools = append(tools, classicTaskTool{definition: definition, executor: executor})
	}
	return tools
}

// Classic consumes the same persisted task events as Realtime. The input
// lifecycle serializes mode replacement with this projection. Every result is
// written into the conversation as a text notice. When the device can speak,
// delivery also waits for playback, as in Realtime: a result counts as
// delivered only after it played, and an unplayed one stays in the queue.
func (c *inputLifecycle) runClassicTextReports(ctx context.Context) {
	ticker := time.NewTicker(500 * time.Millisecond)
	defer ticker.Stop()
	var reportedTurns uint64
	reports := c.classicReportState()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		if !c.mu.TryLock() {
			continue
		}
		if pending := c.takeSessionFinish(); pending != nil {
			c.mu.Unlock()
			pending.finishCleanup()
			continue
		}
		if c.tasks == nil && !c.closed && !c.quiescing.Load() {
			if err := c.startTasks(c.cfg); err != nil {
				c.mu.Unlock()
				continue
			}
			if c.taskRecoveryQuick {
				c.taskRecoveryQuick = false
				c.startQuickCapture(c.cfg)
			}
			if c.taskRecoveryVoice {
				c.taskRecoveryVoice = false
				c.startVoice(c.cfg, c.dialog)
			}
		}
		if c.tasks == nil || c.cfg.InputModeOrDefault() == "realtime" {
			c.mu.Unlock()
			continue
		}
		// History clear and a failed handoff reset reattach the same manager
		// to a reopened queue, so the reader follows the queue too.
		delivery := c.classicDelivery
		if delivery == nil || delivery.tasks != c.tasks || delivery.queue != c.tasks.DeliveryQueue() {
			delivery = followDeliveryQueue(delivery, c.tasks)
			c.classicDelivery = delivery
		}
		turns, busy := c.runtime.ClassicTurnActivity()
		voice := c.server.RealtimeVoiceStatus()
		speakable := c.classicCanSpeak()
		if voice.State == "idle" && !busy && reportedTurns == turns && !speakable {
			c.classicStandby.poll(delivery, c.runtime.SendTaskNotification)
			c.mu.Unlock()
			continue
		}
		if speakable && voice.State == "idle" && !busy {
			// The phone can still be notified, but a successful reply must not
			// settle a result the speaker has not played.
			c.classicStandby.poll(delivery, c.notifyClassicStandbyWithoutSettle)
		} else {
			c.classicStandby.finish(delivery)
		}
		if busy || voice.State == "connecting" {
			c.mu.Unlock()
			continue
		}
		if voice.State != "idle" && speakable {
			// The voice session tells these results and settles them after playback.
			c.mu.Unlock()
			continue
		}
		reportedTurns = turns
		delivery.reconcile()
		if speakable {
			next := c.prepareClassicReports(ctx, delivery, reports)
			// Playback takes seconds and must not hold the lifecycle lock.
			c.mu.Unlock()
			if next != nil {
				c.playClassicReport(ctx, delivery, reports, next, nil)
			}
			continue
		}
		for _, task := range delivery.pending() {
			commitCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
			committed, err := c.runtime.AppendUserTaskNotice(commitCtx, c.tasks, task, formatRealtimeTaskUpdates([]agenttask.Task{task}, nil), func() {
				content := taskNoticeText(task)
				c.server.BroadcastMessage(agent.Message{Type: "notice", RequestID: deliveryEventID(task), Content: content, Status: string(task.Status), Source: "worker", Timestamp: time.Now()})
			})
			cancel()
			if err != nil {
				logging.Warnf("agent", "user_agent", "Commit Worker report: %v", err)
				continue
			}
			if committed {
				delivery.delivered([]agenttask.Task{task})
			}
		}
		c.mu.Unlock()
	}
}

func (c *inputLifecycle) currentSessionSpeaker() func(context.Context, string) error {
	c.sessionSpeakerMu.Lock()
	defer c.sessionSpeakerMu.Unlock()
	return c.sessionSpeaker
}

// classicCanSpeak reports whether Classic can play a result. The caller holds c.mu.
func (c *inputLifecycle) classicCanSpeak() bool {
	if c.currentSessionSpeaker() != nil || c.speakReport != nil {
		return true
	}
	c.dialogMu.Lock()
	dialog := c.dialog
	c.dialogMu.Unlock()
	return dialog != nil && dialog.CanSpeakReport()
}

// notifyClassicStandbyWithoutSettle sends the standby notification and leaves
// settlement to playback.
func (c *inputLifecycle) notifyClassicStandbyWithoutSettle(ctx context.Context, body string) (bool, error) {
	if c.runtime == nil {
		return false, nil
	}
	_, err := c.runtime.SendTaskNotification(ctx, body)
	return false, err
}

var (
	// classicReportRetryDelay spaces the attempts to speak a result that did
	// not play, so a failing speaker is not retried on every tick.
	classicReportRetryDelay = 30 * time.Second
	// classicReportActionRetryDelay applies once a request for the user's
	// action has failed realtimeTaskUpdateTellings times. Such a request is
	// never counted as delivered, as in Realtime.
	classicReportActionRetryDelay = 5 * time.Minute
)

// classicReports remembers what the loop already did with each queued event.
// The queue still owns which events are pending.
type classicReports struct {
	noticed  map[string]struct{}
	attempts map[string]*classicReportAttempt
	// interruptions counts how often the user spoke over each result, and
	// retelling how an interrupted result comes back, as in Realtime: told
	// again, then only asked about, then dropped.
	interruptions map[string]int
	retelling     map[string]realtimeRetelling
	// awaiting holds results whose question played, until the user answers.
	awaiting map[string]agenttask.Task
	// telling holds results chosen for playback until that telling settles.
	// The queue record stays pending meanwhile, so collect must not offer
	// them again. Guarded by reportsMu: shutdown can release a telling
	// without taking c.mu.
	telling map[string]agenttask.Task
	// batch collects results that finish close together into one telling.
	batch realtimeTaskBatch
}

type classicReportAttempt struct {
	tellings int
	retryAt  time.Time
}

func newClassicReports() *classicReports {
	return &classicReports{
		noticed:       make(map[string]struct{}),
		attempts:      make(map[string]*classicReportAttempt),
		interruptions: make(map[string]int),
		retelling:     make(map[string]realtimeRetelling),
		awaiting:      make(map[string]agenttask.Task),
		telling:       make(map[string]agenttask.Task),
	}
}

// classicTelling returns the results currently being spoken. Collect uses
// this list so a result already prepared is not offered to another caller.
func (c *inputLifecycle) classicTelling() []agenttask.Task {
	reports := c.classicReportState()
	c.reportsMu.Lock()
	defer c.reportsMu.Unlock()
	out := make([]agenttask.Task, 0, len(reports.telling))
	for _, task := range reports.telling {
		out = append(out, task)
	}
	return out
}

func (c *inputLifecycle) beginClassicTelling(tasks []agenttask.Task) {
	if len(tasks) == 0 {
		return
	}
	reports := c.classicReportState()
	c.reportsMu.Lock()
	defer c.reportsMu.Unlock()
	for _, task := range tasks {
		reports.telling[deliveryEventID(task)] = task
	}
}

// endClassicTelling releases results whose telling ended. It does not take
// c.mu, so a session can release them while shutdown waits for that session.
func (c *inputLifecycle) endClassicTelling(tasks []agenttask.Task) {
	if len(tasks) == 0 {
		return
	}
	reports := c.classicReportState()
	c.reportsMu.Lock()
	defer c.reportsMu.Unlock()
	for _, task := range tasks {
		delete(reports.telling, deliveryEventID(task))
	}
}

func (c *inputLifecycle) noteSessionFinish(s *classicSessionReports) {
	c.reportsMu.Lock()
	c.pendingSessionFinish = s
	c.reportsMu.Unlock()
}

func (c *inputLifecycle) clearSessionFinish(s *classicSessionReports) {
	c.reportsMu.Lock()
	if c.pendingSessionFinish == s {
		c.pendingSessionFinish = nil
	}
	c.reportsMu.Unlock()
}

func (c *inputLifecycle) takeSessionFinish() *classicSessionReports {
	c.reportsMu.Lock()
	defer c.reportsMu.Unlock()
	s := c.pendingSessionFinish
	c.pendingSessionFinish = nil
	return s
}

// classicReportState returns the state shared by the idle report loop and the
// voice sessions, so a result noticed or interrupted in one is known to the
// other.
func (c *inputLifecycle) classicReportState() *classicReports {
	c.reportsMu.Lock()
	defer c.reportsMu.Unlock()
	if c.reports == nil {
		c.reports = newClassicReports()
	}
	return c.reports
}

// forget drops the state of events that are no longer pending.
func (r *classicReports) forget(pending []agenttask.Task) {
	live := make(map[string]struct{}, len(pending))
	liveTasks := make(map[string]struct{}, len(pending))
	for _, task := range pending {
		live[deliveryEventID(task)] = struct{}{}
		liveTasks[task.ID] = struct{}{}
	}
	for id := range r.noticed {
		if _, ok := live[id]; !ok {
			delete(r.noticed, id)
		}
	}
	for id := range r.attempts {
		if _, ok := live[id]; !ok {
			delete(r.attempts, id)
		}
	}
	for id := range r.interruptions {
		if _, ok := liveTasks[id]; !ok {
			delete(r.interruptions, id)
		}
	}
	for id := range r.retelling {
		if _, ok := liveTasks[id]; !ok {
			delete(r.retelling, id)
		}
	}
	for id, task := range r.awaiting {
		if _, ok := live[deliveryEventID(task)]; !ok {
			delete(r.awaiting, id)
		}
	}
}

// classicSpokenReport is one telling, of one or more results, chosen to be
// played outside the lock.
type classicSpokenReport struct {
	tasks []agenttask.Task
	// text is spoken. told are the results text reports; asked are results
	// the user kept speaking over, which text only asks about.
	text  string
	told  []agenttask.Task
	asked []agenttask.Task
	speak func(context.Context, string) error
}

// reportSpeaker returns how Classic plays a result aloud, or nil when this
// configuration cannot, so the text notice is the whole delivery. The caller
// holds c.mu.
func (c *inputLifecycle) reportSpeaker() func(context.Context, string) error {
	if c.speakReport != nil {
		return c.speakReport
	}
	c.dialogMu.Lock()
	dialog := c.dialog
	c.dialogMu.Unlock()
	if dialog == nil || !dialog.CanSpeakReport() {
		return nil
	}
	return dialog.SpeakReport
}

// commitClassicNotice writes task into the conversation and the Web UI.
func (c *inputLifecycle) commitClassicNotice(ctx context.Context, task agenttask.Task) (bool, error) {
	commitCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	return c.runtime.AppendUserTaskNotice(commitCtx, c.tasks, task, formatRealtimeTaskUpdates([]agenttask.Task{task}, nil), func() {
		c.server.BroadcastMessage(agent.Message{Type: "notice", RequestID: deliveryEventID(task), Content: taskNoticeText(task), Status: string(task.Status), Source: "worker", Timestamp: time.Now()})
	})
}

// prepareClassicReports writes the text notices and picks at most one result
// to play. The caller holds c.mu.
func (c *inputLifecycle) prepareClassicReports(ctx context.Context, delivery *realtimeTaskEvents, reports *classicReports) *classicSpokenReport {
	pending := delivery.pending()
	reports.forget(pending)
	speak := c.reportSpeaker()
	if sessionSpeak := c.currentSessionSpeaker(); sessionSpeak != nil {
		speak = sessionSpeak
	}
	var due []agenttask.Task
	now := time.Now()
	reports.batch.collect(delivery, c.classicTelling())
	reports.settleBatchTimer()
	for _, task := range pending {
		id := deliveryEventID(task)
		if speak == nil {
			// Nothing can speak here: the notice is the delivery. One already
			// written while a speaker existed is not written twice.
			if _, noticed := reports.noticed[id]; noticed {
				delivery.delivered([]agenttask.Task{task})
				continue
			}
			committed, err := c.commitClassicNotice(ctx, task)
			if err != nil {
				logging.Warnf("agent", "user_agent", "Commit Worker report: %v", err)
				continue
			}
			if committed {
				delivery.delivered([]agenttask.Task{task})
			}
			continue
		}
		if _, noticed := reports.noticed[id]; !noticed {
			committed, err := c.commitClassicNotice(ctx, task)
			if err != nil {
				logging.Warnf("agent", "user_agent", "Commit Worker report: %v", err)
				continue
			}
			if !committed {
				continue
			}
			reports.noticed[id] = struct{}{}
		}
		if attempt := reports.attempts[id]; attempt != nil && now.Before(attempt.retryAt) {
			continue
		}
		if reports.retelling[task.ID] == classicAwaitingAnswer {
			continue
		}
		due = append(due, task)
	}
	dueIDs := make(map[string]bool, len(due))
	for _, task := range due {
		dueIDs[deliveryEventID(task)] = true
	}
	pendingIDs := make(map[string]bool, len(pending))
	for _, task := range pending {
		pendingIDs[deliveryEventID(task)] = true
	}
	// Results still waiting out a retry stay in the batch for a later tick.
	// Events that already left the queue are dropped instead of retained.
	var waiting []agenttask.Task
	ready := reports.batch.pending[:0]
	for _, task := range reports.batch.pending {
		id := deliveryEventID(task)
		if dueIDs[id] {
			ready = append(ready, task)
		} else if pendingIDs[id] {
			waiting = append(waiting, task)
		}
	}
	reports.batch.pending = ready
	sending, remaining := reports.batch.prepare(delivery)
	reports.batch.pending = append(remaining, waiting...)
	next := &classicSpokenReport{speak: speak}
	for _, task := range sending {
		if classicReportSpeech(task) == "" {
			// Nothing speakable remains; the notice already carries it.
			delivery.delivered([]agenttask.Task{task})
			continue
		}
		next.tasks = append(next.tasks, task)
		if reports.retelling[task.ID] == realtimeAskToRetell && !realtimeTaskAwaitsUserAction(task) {
			next.asked = append(next.asked, task)
		} else {
			next.told = append(next.told, task)
		}
	}
	if len(next.tasks) == 0 {
		return nil
	}
	askedLocale = c.cfg.LocaleOrDefault()
	next.text = classicReportTelling(next.told, next.asked)
	c.beginClassicTelling(next.tasks)
	return next
}

// settleBatchTimer marks the batch ready once its debounce has run out, so a
// polling caller needs no timer of its own.
func (r *classicReports) settleBatchTimer() {
	if r.batch.deadline != nil {
		select {
		case <-r.batch.deadline:
			r.batch.expire()
		default:
		}
	}
}

// classicReportTelling is what one telling says: the short form of each
// result, then one question about the results the user kept speaking over.
func classicReportTelling(told, asked []agenttask.Task) string {
	var parts []string
	for _, task := range told {
		parts = append(parts, classicReportSpeech(task))
	}
	if len(asked) > 0 {
		parts = append(parts, classicAskToRetell(askedLocale))
	}
	return strings.Join(parts, " ")
}

// askedLocale is the locale of the last prepared telling. Classic runs one
// telling at a time, so a plain variable is enough.
var askedLocale string

// classicAskToRetell is spoken instead of a result the user has spoken over
// twice, as Realtime asks before telling it again.
func classicAskToRetell(locale string) string {
	if strings.HasPrefix(strings.ToLower(locale), "zh") {
		return "刚才有个结果被打断了，要我再说一遍吗？"
	}
	return "A result was interrupted. Should I say it again?"
}

// classicReportSpeech is the short spoken form of a result: the first
// sentence or two of what the notice shows.
func classicReportSpeech(task agenttask.Task) string {
	switch {
	case task.PendingUserAction != nil:
		return speech.FallbackText(task.PendingUserAction.Reason)
	case task.Error != "":
		return speech.FallbackText(task.Error)
	default:
		return speech.FallbackText(task.Result)
	}
}

// playClassicReport plays one telling without holding c.mu, then settles it.
// With a session it plays inside that session and the user can speak over it;
// otherwise it plays on the idle speaker.
func (c *inputLifecycle) playClassicReport(ctx context.Context, delivery *realtimeTaskEvents, reports *classicReports, next *classicSpokenReport, session *classicSessionReports) classicReportOutcome {
	if session != nil {
		return session.play(ctx, c, reports, next)
	}
	err := next.speak(ctx, next.text)
	if ctx.Err() != nil || errors.Is(err, agent.ErrSpeakerBusy) {
		// Shutting down, or other speech was playing and nothing was tried:
		// the result is simply offered again on a later tick.
		c.endClassicTelling(next.tasks)
		return classicReportOutcome{}
	}
	c.settleClassicReport(ctx, delivery, reports, next, err, false, "")
	return classicReportOutcome{}
}

// classicReportOutcome is what playing a telling inside a session left for
// the session to do.
type classicReportOutcome struct {
	exit  bool
	ended bool
	// hold means playback was not attempted or was stopped without a
	// decision. The result stays queued and this telling loop stops.
	hold bool
	// utterance is what the user said over the telling, to run as a turn.
	utterance []int16
	// words are the recognized utterance, for a pending question.
	words string
}

// settleClassicReport records how a telling ended. The caller does not hold
// c.mu. Only finished playback counts as delivery. A result that did not
// play, for whatever reason (a wakeup cut it off, a failing provider), stays
// queued and is tried again later. As in Realtime, an ordinary result that
// did not play realtimeTaskUpdateTellings times counts as delivered, so a
// fault never repeats it forever; its text notice is already in the
// conversation. interrupted means the user spoke over it after hearing some
// of it, and words are what they said, empty when they said nothing.
func (c *inputLifecycle) settleClassicReport(ctx context.Context, delivery *realtimeTaskEvents, reports *classicReports, next *classicSpokenReport, err error, interrupted bool, words string) {
	// A busy lifecycle that is closing cancels ctx before it waits for this
	// loop, so waiting for c.mu with ctx cannot deadlock.
	for !c.mu.TryLock() {
		if c.quiescing.Load() {
			c.endClassicTelling(next.tasks)
			return
		}
		select {
		case <-ctx.Done():
			c.endClassicTelling(next.tasks)
			return
		case <-time.After(20 * time.Millisecond):
		}
	}
	// Release before unlocking. The queue record stays pending until this
	// settlement records delivery, so releasing earlier would let collect
	// offer the same result again.
	defer func() {
		c.endClassicTelling(next.tasks)
		c.mu.Unlock()
	}()
	c.settleClassicReportLocked(delivery, reports, next, err, interrupted, words)
}

func (c *inputLifecycle) settleClassicReportLocked(delivery *realtimeTaskEvents, reports *classicReports, next *classicSpokenReport, err error, interrupted bool, words string) {
	// A mode switch or history clear may have replaced the queue meanwhile;
	// the new owner reads the events again.
	if c.closed || c.quiescing.Load() || c.tasks != delivery.tasks || c.tasks.DeliveryQueue() != delivery.queue || c.cfg.InputModeOrDefault() == "realtime" {
		return
	}
	if interrupted {
		c.interruptClassicReport(reports, next, words)
		return
	}
	for _, task := range next.told {
		id := deliveryEventID(task)
		if err == nil {
			delete(reports.attempts, id)
			delete(reports.interruptions, task.ID)
			delete(reports.retelling, task.ID)
			delivery.delivered([]agenttask.Task{task})
			continue
		}
		c.failClassicReport(delivery, reports, task, err)
	}
	for _, task := range next.asked {
		if err != nil {
			c.failClassicReport(delivery, reports, task, err)
			continue
		}
		// The question played; the next words the user says answer it.
		reports.retelling[task.ID] = classicAwaitingAnswer
		reports.awaiting[task.ID] = task
	}
}

// classicAwaitingAnswer marks a result whose question played and whose
// answer is the next thing the user says.
const classicAwaitingAnswer realtimeRetelling = "awaiting"

// classicAskGiveUpInterruptions bounds how often an unclear answer keeps a
// result in the asking step before it is dropped.
const classicAskGiveUpInterruptions = 4

func (c *inputLifecycle) failClassicReport(delivery *realtimeTaskEvents, reports *classicReports, task agenttask.Task, err error) {
	id := deliveryEventID(task)
	attempt := reports.attempts[id]
	if attempt == nil {
		attempt = &classicReportAttempt{}
		reports.attempts[id] = attempt
	}
	attempt.tellings++
	action := task.PendingUserAction != nil
	switch {
	case attempt.tellings >= realtimeTaskUpdateTellings && !action:
		logging.Warnf("agent", "user_agent", "Worker report told %d times without playing out, counted as delivered: %v", attempt.tellings, err)
		delete(reports.attempts, id)
		delivery.delivered([]agenttask.Task{task})
	case attempt.tellings >= realtimeTaskUpdateTellings:
		attempt.retryAt = time.Now().Add(classicReportActionRetryDelay)
		logging.Warnf("agent", "user_agent", "Worker action request did not play: %v", err)
	default:
		attempt.retryAt = time.Now().Add(classicReportRetryDelay)
		logging.Warnf("agent", "user_agent", "Worker report did not play, keeping it queued: %v", err)
	}
}

// interruptClassicReport applies the Realtime step-down to results the user
// spoke over: clear words that do not want the rest drop it, unclear words
// bring it back once more, and the second interruption only asks. A request
// for the user's action is always told again, since the task waits for it.
func (c *inputLifecycle) interruptClassicReport(reports *classicReports, next *classicSpokenReport, words string) {
	verdict := agent.InterruptedReportUnsure
	if strings.TrimSpace(words) != "" {
		verdict = decideClassicInterruptedResult(context.Background(), c.runtime, words, next.text)
	}
	var dropped []agenttask.Task
	for _, task := range next.tasks {
		if realtimeTaskAwaitsUserAction(task) {
			reports.retelling[task.ID] = realtimeRetell
			continue
		}
		// Speaking over it is one step; words that do not clearly want it
		// are one more, as Realtime counts them.
		reports.interruptions[task.ID]++
		if verdict != agent.InterruptedReportWanted {
			reports.interruptions[task.ID]++
		}
		switch step := reports.interruptions[task.ID] - 1; {
		case verdict == agent.InterruptedReportUnwanted || step > 1:
			dropped = append(dropped, task)
		case step == 1:
			reports.retelling[task.ID] = realtimeAskToRetell
		default:
			reports.retelling[task.ID] = realtimeRetell
		}
	}
	logging.Infof("agent", "user_agent", "Worker report interrupted by the user: tasks=%d dropped=%d verdict=%s", len(next.tasks), len(dropped), verdict)
	c.dropClassicReports(reports, dropped)
}

// answerClassicReports settles results whose question the user has now
// answered with words: wanted ones are told again, the rest are dropped.
func (c *inputLifecycle) answerClassicReports(reports *classicReports, words string) {
	var asked []agenttask.Task
	for id, task := range reports.awaiting {
		if reports.retelling[id] == classicAwaitingAnswer {
			asked = append(asked, task)
		}
		delete(reports.awaiting, id)
	}
	if len(asked) == 0 {
		return
	}
	var report []string
	for _, task := range asked {
		report = append(report, classicReportSpeech(task))
	}
	verdict := agent.InterruptedReportUnsure
	if strings.TrimSpace(words) != "" {
		verdict = decideClassicInterruptedResult(context.Background(), c.runtime, words, strings.Join(report, " "))
	}
	var dropped []agenttask.Task
	for _, task := range asked {
		switch {
		case verdict == agent.InterruptedReportWanted:
			reports.retelling[task.ID] = realtimeRetell
		case verdict == agent.InterruptedReportUnsure && reports.interruptions[task.ID] < classicAskGiveUpInterruptions:
			// Unclear answer: ask once more, as Realtime steps down rather
			// than dropping on the first unclear reply.
			reports.interruptions[task.ID]++
			reports.retelling[task.ID] = realtimeAskToRetell
		default:
			dropped = append(dropped, task)
		}
	}
	c.dropClassicReports(reports, dropped)
}

// dropClassicReports counts dropped results as delivered without telling
// them; the caller holds c.mu.
func (c *inputLifecycle) dropClassicReports(reports *classicReports, dropped []agenttask.Task) {
	if len(dropped) == 0 || c.tasks == nil {
		return
	}
	for _, task := range dropped {
		delete(reports.interruptions, task.ID)
		delete(reports.retelling, task.ID)
	}
	delivery := c.classicDelivery
	if delivery == nil || delivery.tasks != c.tasks || delivery.queue != c.tasks.DeliveryQueue() {
		delivery = followDeliveryQueue(delivery, c.tasks)
		c.classicDelivery = delivery
	}
	delivery.settle(dropped)
}

// decideClassicInterruptedResult judges, from the user's words over a result,
// whether they want the rest. A variable so tests can answer for the models.
var decideClassicInterruptedResult = func(ctx context.Context, runtime *agent.Runtime, words, report string) agent.InterruptedReportVerdict {
	if runtime == nil {
		return agent.InterruptedReportUnsure
	}
	return runtime.DecideInterruptedReport(ctx, words, report)
}
