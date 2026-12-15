package main

import (
	"context"
	"errors"
	"os"
	"time"

	"aico-agent/internal/agent"
	"aico-agent/internal/logging"
	streamcontract "aico-agent/internal/stream"
)

// classicSessionReports tells task results inside a running Classic voice
// session, as a Realtime session does: while the session is idle and
// listening, a ready result is spoken, the user can speak over it, and what
// they said decides whether it comes back.
type classicSessionReports struct {
	lifecycle *inputLifecycle
	dialog    audioDialogRunner
	runtime   *agent.Runtime
	sigChan   chan os.Signal
	events    chan voiceEvent
	// changed fires when the queue changes, so a listen can stop early to
	// tell a new result.
	changed  <-chan struct{}
	dueCheck time.Time
	// told reports that the last due check found a result to tell, so the
	// session loop can tell it without asking again.
	told bool
	// interrupted is the telling the user spoke over, settled once their
	// words are recognized. spokenOver marks that the next utterance is
	// those words.
	interrupted *classicSpokenReport
	spokenOver  bool
	delivery    *realtimeTaskEvents
	// deferredAnswer holds words that answered a repeat question while the
	// lifecycle lock was busy. They are applied when the lock is free, and
	// only if that question is still current.
	deferredAnswer    string
	deferredAnswerSet bool
}

func newClassicSessionReports(lifecycle *inputLifecycle, dialog audioDialogRunner, runtime *agent.Runtime, sigChan chan os.Signal, events chan voiceEvent) *classicSessionReports {
	if lifecycle == nil {
		return nil
	}
	return &classicSessionReports{lifecycle: lifecycle, dialog: dialog, runtime: runtime, sigChan: sigChan, events: events}
}

// reader returns the delivery reader for the current queue. The caller holds
// c.mu.
func (s *classicSessionReports) reader(slot **realtimeTaskEvents) *realtimeTaskEvents {
	c := s.lifecycle
	if c.tasks == nil {
		return nil
	}
	delivery := c.classicDelivery
	if delivery == nil || delivery.tasks != c.tasks || delivery.queue != c.tasks.DeliveryQueue() {
		delivery = followDeliveryQueue(delivery, c.tasks)
		c.classicDelivery = delivery
	}
	*slot = delivery
	return delivery
}

// refresh rearms the queue change signal. Take it before checking for
// results, so a result queued in between still wakes the listen.
func (s *classicSessionReports) refresh() {
	s.changed = nil
	c := s.lifecycle
	if !c.mu.TryLock() {
		return
	}
	defer c.mu.Unlock()
	if c.tasks != nil {
		if queue := c.tasks.DeliveryQueue(); queue != nil {
			s.changed = queue.Subscribe()
		}
	}
}

// ready reports whether a result could be told now.
func (s *classicSessionReports) ready() bool {
	c := s.lifecycle
	if !c.mu.TryLock() {
		return false
	}
	defer c.mu.Unlock()
	if c.tasks == nil {
		return false
	}
	delivery := followDeliveryQueue(nil, c.tasks)
	return len(delivery.pending()) != 0
}

// due reports whether a telling could start now: a result is pending, its
// retry delay has passed, and the batching window has closed. The listen asks
// while it waits, so a result is told soon after it is ready rather than at
// the end of the listen window.
func (s *classicSessionReports) due() bool {
	if s == nil {
		return false
	}
	if time.Now().Before(s.dueCheck) {
		return false
	}
	s.dueCheck = time.Now().Add(200 * time.Millisecond)
	c := s.lifecycle
	if !c.mu.TryLock() {
		return false
	}
	defer c.mu.Unlock()
	s.told = false
	if c.tasks == nil || c.cfg.InputModeOrDefault() == "realtime" || s.dialog.VoiceSession().SpeakerMuted() {
		return false
	}
	s.applyDeferredAnswerLocked()
	reports := c.classicReportState()
	reports.settleBatchTimer()
	delivery := s.reader(&s.delivery)
	if delivery == nil {
		return false
	}
	now := time.Now()
	waiting := false
	reserved := make(map[string]struct{})
	for _, task := range c.classicTelling() {
		reserved[deliveryEventID(task)] = struct{}{}
	}
	for _, task := range delivery.pending() {
		// A result already chosen for playback stays pending until it settles.
		// Ending the listen for it would restart the microphone and drop the
		// pre-speech buffer, while prepareClassicReports would offer nothing.
		if _, speaking := reserved[deliveryEventID(task)]; speaking {
			continue
		}
		if attempt := reports.attempts[deliveryEventID(task)]; attempt != nil && now.Before(attempt.retryAt) {
			continue
		}
		if reports.retelling[task.ID] == classicAwaitingAnswer {
			continue
		}
		if realtimeTaskAwaitsUserAction(task) || reports.batch.deadline == nil {
			s.told = true
			return true
		}
		waiting = true
	}
	s.told = waiting && reports.batch.ready
	return s.told
}

// readyToTell reports whether the last due check found a result to tell.
func (s *classicSessionReports) readyToTell() bool {
	return s != nil && s.told
}

// tell speaks every result that is ready, one telling at a time, and returns
// once none is. The session goroutine calls it while idle and listening.
func (s *classicSessionReports) tell(ctx context.Context) classicReportOutcome {
	c := s.lifecycle
	reports := c.classicReportState()
	if s.dialog.CanSpeakReport() {
		s.setSpeaker(s.dialog.SpeakReport)
		defer s.setSpeaker(nil)
	}
	for {
		if !c.mu.TryLock() {
			return classicReportOutcome{}
		}
		s.applyDeferredAnswerLocked()
		reader := s.reader(&s.delivery)
		if reader == nil || c.cfg.InputModeOrDefault() == "realtime" {
			c.mu.Unlock()
			return classicReportOutcome{}
		}
		reader.reconcile()
		next := c.prepareClassicReports(ctx, reader, reports)
		c.mu.Unlock()
		if next == nil {
			return classicReportOutcome{}
		}
		outcome := s.play(ctx, c, reports, next)
		if outcome.exit || outcome.ended || outcome.hold || len(outcome.utterance) != 0 {
			return outcome
		}
	}
}

// play speaks one telling while watching the microphone for the user, then
// settles it.
func (s *classicSessionReports) play(ctx context.Context, c *inputLifecycle, reports *classicReports, next *classicSpokenReport) classicReportOutcome {
	delivery := s.delivery
	dialog := s.dialog
	if dialog.VoiceSession().SpeakerMuted() {
		// Nothing was heard. Leave the result queued and return to listening.
		c.endClassicTelling(next.tasks)
		return classicReportOutcome{hold: true}
	}
	speakCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	spoken := make(chan error, 1)
	dialog.ReportVoiceActivity(streamcontract.EventResponseStarted)
	go func() { spoken <- dialog.SpeakReport(speakCtx, next.text) }()
	audible := false

	frameSamples := dialog.VADFrameSamples()
	pending := make([]int16, 0, frameSamples*4)
	var pendingByte bool
	var oddByte byte
	speechFrames := 0
	armedAt := time.Now().Add(250 * time.Millisecond)
	stopRequested := dialog.VoiceSession().StopRequested()
	muteChanged := dialog.VoiceSession().MuteChanged()
	var err error
	interrupted := false
	outcome := classicReportOutcome{}
speaking:
	for {
		select {
		case <-s.sigChan:
			dialog.InterruptOutput()
			cancel()
			waitForSpeakCancel(spoken)
			outcome.exit = true
			break speaking
		case <-stopRequested:
			dialog.InterruptOutput()
			cancel()
			waitForSpeakCancel(spoken)
			outcome.ended = true
			break speaking
		case <-muteChanged:
			if dialog.VoiceSession().SpeakerMuted() {
				logging.Infof("agent", "session", "speaker muted during a task report, keeping it queued")
				dialog.InterruptOutput()
				cancel()
				waitForSpeakCancel(spoken)
				outcome.hold = true
				break speaking
			}
		case <-s.events:
			// As while listening idle, a wakeup during a telling ends the
			// session; the untold result stays queued.
			logging.Infof("agent", "session", "wakeup during a task report, closing voice session")
			dialog.InterruptOutput()
			cancel()
			waitForSpeakCancel(spoken)
			outcome.ended = true
			break speaking
		case err = <-spoken:
			break speaking
		default:
			if !dialog.RecordingActive() || frameSamples <= 0 {
				time.Sleep(10 * time.Millisecond)
				continue
			}
			chunk, readErr := dialog.ReadRecordChunkMonitor(50)
			if readErr != nil || chunk == nil || len(chunk.PCM) == 0 {
				time.Sleep(10 * time.Millisecond)
				continue
			}
			if time.Now().Before(armedAt) {
				continue
			}
			audible = audible || dialog.TTSOutputActive()
			agent.AppendPCM16Samples(chunk.PCM, &pending, &pendingByte, &oddByte)
			for len(pending) >= frameSamples {
				frame := append([]int16(nil), pending[:frameSamples]...)
				pending = pending[frameSamples:]
				if countVoiceBargeInFrame(dialog, frame, true, &speechFrames) {
					logging.Infof("agent", "interrupt", "voice barge-in during a task report, stopping playback")
					dialog.InterruptOutput()
					cancel()
					waitForSpeakCancel(spoken)
					interrupted = audible
					if !interrupted {
						// Nothing had played yet: the result is simply told
						// later, and the user's words run as the next turn.
						err = errClassicReportUnplayed
					}
					break speaking
				}
			}
		}
	}
	dialog.ReportVoiceActivity(streamcontract.EventStreamDiscontinuity)
	if outcome.exit || outcome.ended || outcome.hold {
		// Nothing is settled: the result stays queued.
		c.endClassicTelling(next.tasks)
		return outcome
	}

	if interrupted || errors.Is(err, errClassicReportUnplayed) {
		// The user is mid-sentence: keep the captured speech and let the
		// listen finish it, so their words both answer the interruption and
		// run as the next turn. The words are recognized once, by the
		// session, which then settles the telling.
		var listened captureOutcome
		outcome.utterance, listened = listenOneUtteranceInSession(dialog, s.sigChan, s.events, s.lifecycle.cfg.VoiceFollowupTimeoutOrDefault(), false, nil)
		outcome.exit = listened == captureShutdown
		// Only speech over audible playback answers this telling. Speech that
		// arrived before playback can still answer an earlier repeat question.
		s.spokenOver = interrupted
		if interrupted {
			s.interrupted = next
			if len(outcome.utterance) == 0 && !outcome.exit {
				// No usable words: count this as an unclear interruption
				// before another result is chosen.
				s.settleSpokenOver(ctx, "")
				s.spokenOver = false
			}
			return outcome
		}
		// Nothing played. The result stays queued, and the user's words run
		// as the next turn. A barge-in before playback is not a failed telling.
		c.endClassicTelling(next.tasks)
		return outcome
	}
	if ctx.Err() != nil || errors.Is(err, agent.ErrSpeakerBusy) {
		// Shutdown, or another output was playing and nothing was tried.
		c.endClassicTelling(next.tasks)
		outcome.hold = true
		return outcome
	}
	if err != nil {
		logging.Warnf("agent", "user_agent", "Task report playback failed: %v", err)
	}
	c.settleClassicReport(ctx, delivery, reports, next, err, false, "")
	return outcome
}

// setSpeaker publishes the session speaker. It does not take c.mu: Close
// holds that lock while it waits for this session to return.
func (s *classicSessionReports) setSpeaker(speak func(context.Context, string) error) {
	c := s.lifecycle
	c.sessionSpeakerMu.Lock()
	c.sessionSpeaker = speak
	c.sessionSpeakerMu.Unlock()
}

// settleSpokenOver settles the telling the user spoke over, from the words
// the session recognized. It runs once per interruption, before the words run
// as a turn.
func (s *classicSessionReports) settleSpokenOver(ctx context.Context, words string) {
	next := s.interrupted
	s.interrupted = nil
	if next == nil {
		return
	}
	c := s.lifecycle
	c.settleClassicReport(ctx, s.delivery, c.classicReportState(), next, nil, true, words)
}

// spokenOverPending reports and clears whether the next utterance interrupted
// a telling.
func (s *classicSessionReports) takeSpokenOver() bool {
	spoken := s.spokenOver
	s.spokenOver = false
	return spoken
}

// answer settles results whose question the user has now answered.
func (s *classicSessionReports) answer(words string) {
	c := s.lifecycle
	if !c.mu.TryLock() {
		s.deferredAnswer = words
		s.deferredAnswerSet = true
		return
	}
	defer c.mu.Unlock()
	s.applyDeferredAnswerLocked()
	c.answerClassicReports(c.classicReportState(), words)
}

// applyDeferredAnswerLocked applies words saved while the lock was busy. The
// caller holds c.mu. The answer is dropped if its question is no longer current.
func (s *classicSessionReports) applyDeferredAnswerLocked() {
	if !s.deferredAnswerSet {
		return
	}
	words := s.deferredAnswer
	s.deferredAnswer = ""
	s.deferredAnswerSet = false
	reports := s.lifecycle.classicReportState()
	for id := range reports.awaiting {
		if reports.retelling[id] == classicAwaitingAnswer {
			s.lifecycle.answerClassicReports(reports, words)
			return
		}
	}
}

// errClassicReportUnplayed marks a telling the user spoke over before any of
// it played.
var errClassicReportUnplayed = errors.New("the user spoke before the task report played")

// changedOrNil is the queue change signal, or nil without reports, which
// never fires.
func (s *classicSessionReports) changedOrNil() <-chan struct{} {
	if s == nil {
		return nil
	}
	return s.changed
}

// finish settles questions the session never got an answer to, as unclear
// answers, and releases the session speaker.
func (s *classicSessionReports) finish() {
	// Close holds c.mu while it waits for this session. Blocking here would
	// deadlock shutdown, including when no report has played.
	if s.lifecycle.quiescing.Load() {
		// Shutdown skips settlement, so an interrupted telling would stay
		// marked as in flight. Release it without taking c.mu.
		if s.interrupted != nil {
			s.lifecycle.endClassicTelling(s.interrupted.tasks)
			s.interrupted = nil
		}
		return
	}
	s.finishCleanup()
}

// finishCleanup settles session-end answers. A busy lifecycle lock leaves the
// cleanup for the idle report loop, which runs it before choosing another
// result. Shutdown stays nonblocking.
func (s *classicSessionReports) finishCleanup() {
	c := s.lifecycle
	if c.quiescing.Load() {
		if s.interrupted != nil {
			c.endClassicTelling(s.interrupted.tasks)
			s.interrupted = nil
		}
		return
	}
	if !c.mu.TryLock() {
		c.noteSessionFinish(s)
		return
	}
	reports := c.classicReportState()
	s.applyDeferredAnswerLocked()
	if len(reports.awaiting) != 0 {
		c.answerClassicReports(reports, "")
	}
	c.clearSessionFinish(s)
	c.mu.Unlock()
	if s.interrupted != nil {
		s.settleSpokenOver(context.Background(), "")
	}
}
