package main

import (
	"context"
	"os"
	"testing"
	"time"

	"aico-agent/internal/agent"
	"aico-agent/internal/agenttask"
)

type userAgentRunnerFunc func(context.Context, string) (string, error)

func (f userAgentRunnerFunc) Run(ctx context.Context, input string) (string, error) {
	return f(ctx, input)
}

func TestUserAgentModeSwitchPreservesRunningWorker(t *testing.T) {
	cfg := agent.DefaultConfig()
	cfg.ConfigDir = t.TempDir()
	cfg.InputMode = "stt"
	cfg.UserAgentEnabled = true
	cfg.Model.Provider, cfg.Model.Model = "fake", "fake"
	cfg.QuickCapture.Enabled = new(bool)
	r, err := agent.NewRuntime(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	s := agent.NewServer(r, ":0")
	defer s.Close()
	started, release := make(chan struct{}), make(chan struct{})
	tasks := agenttask.NewManager(userAgentRunnerFunc(func(ctx context.Context, _ string) (string, error) {
		close(started)
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-release:
			return "completed after switch", nil
		}
	}))
	c := newInputLifecycle(r, s)
	c.classicVoiceDisabled = true
	c.tasks = tasks
	r.SetWorkerTasks(tasks)
	s.SetAgentTasks(tasks)
	c.runVoice = func(_ agent.Config, _ *agent.AudioDialog, shutdown chan os.Signal, stop <-chan struct{}) {
		select {
		case <-shutdown:
		case <-stop:
		}
	}
	if err := c.Start(cfg); err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	r.SetConfigPreparer(c.Prepare)
	task, err := tasks.Create("independent work")
	if err != nil {
		t.Fatal(err)
	}
	<-started
	next := cfg
	next.InputMode = "realtime"
	next.VoiceModel.Provider = "openai"
	if err := r.ApplyConfigSnapshot(next); err != nil {
		t.Fatal(err)
	}
	if current, ok := tasks.Query(task.ID); !ok || current.Status != agenttask.StatusRunning {
		t.Fatalf("Worker ended with old input loop: %#v", current)
	}
	if c.tasks != tasks || r.WorkerTasks() != tasks {
		t.Fatal("mode switch replaced Worker service")
	}
	close(release)
	deadline := time.After(time.Second)
	for {
		current, _ := tasks.Query(task.ID)
		if current.Status == agenttask.StatusCompleted {
			if current.Result != "completed after switch" {
				t.Fatal(current.Result)
			}
			break
		}
		select {
		case <-deadline:
			t.Fatalf("Worker did not complete: %#v", current)
		case <-time.After(time.Millisecond):
		}
	}
}

func TestUserAgentModeSwitchReleasesIdleRealtimeTextConnection(t *testing.T) {
	cfg := agent.DefaultConfig()
	cfg.ConfigDir = t.TempDir()
	cfg.InputMode = "realtime"
	cfg.UserAgentEnabled = true
	cfg.Model.Provider, cfg.Model.Model = "fake", "fake"
	cfg.QuickCapture.Enabled = new(bool)
	r, err := agent.NewRuntime(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	s := agent.NewServer(r, ":0")
	defer s.Close()
	c := newInputLifecycle(r, s)
	c.classicVoiceDisabled = true
	started := make(chan *agent.RealtimeVoiceSession, 1)
	c.runVoice = func(_ agent.Config, _ *agent.AudioDialog, shutdown chan os.Signal, _ <-chan struct{}) {
		voice := s.ClaimRealtimeVoiceSession(cfg, agent.RealtimeAudioRouteText)
		defer s.EndRealtimeVoiceSession(voice, "")
		started <- voice
		select {
		case <-voice.StopRequested():
		case <-shutdown:
		}
	}
	if err := c.Start(cfg); err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("text provider connection did not start")
	}
	next := cfg
	next.InputMode = "stt"
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	finish, err := c.Prepare(ctx, next)
	if err != nil {
		t.Fatal(err)
	}
	finish(true)
	if c.cfg.InputModeOrDefault() != "stt" {
		t.Fatal("replacement Classic loop was not published")
	}
}

func TestUserAgentStreamedReportRequiresCompleteUnmutedPlayback(t *testing.T) {
	for _, test := range []struct {
		name            string
		completed, mute bool
		want            bool
	}{{"drained", true, false, true}, {"partial playback", false, false, false}, {"mute then unmute", true, true, false}} {
		t.Run(test.name, func(t *testing.T) {
			voice := agent.NewRealtimeVoiceSession(fakeRouteAudio(agent.RealtimeAudioRouteDevice))
			dialog := &fakeAudioDialog{voice: voice, runVoiceTurn: func(context.Context, agent.TurnInput, []int16) (agent.RunResult, error) {
				if test.mute {
					muted := true
					voice.SetMuted(nil, &muted)
					muted = false
					voice.SetMuted(nil, &muted)
				}
				return agent.RunResult{SpeechStreamed: true, SpeechPlaybackCompleted: test.completed}, nil
			}}
			result := runVoiceTurnWithInputContext(agent.Config{}, dialog, nil, agent.NewTextTurnInput("report", nil), nil, make(chan os.Signal, 1), make(chan voiceEvent), agent.VoiceTurnContext{}, true)
			if result.delivered != test.want {
				t.Fatalf("delivery=%t, want %t", result.delivered, test.want)
			}
		})
	}
}

func TestUserAgentMutedReportAllowsClassicIdleExit(t *testing.T) {
	cfg := agent.DefaultConfig()
	cfg.ConfigDir = t.TempDir()
	cfg.UserAgentEnabled = true
	cfg.Model.Provider = "fake"
	cfg.Model.Model = "fake"
	cfg.VoiceFirstTurnTimeoutMs = 20
	r, err := agent.NewRuntime(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	tasks := agenttask.NewManager(userAgentRunnerFunc(func(context.Context, string) (string, error) { return "report", nil }))
	defer tasks.Close()
	r.SetWorkerTasks(tasks)
	if _, err := tasks.Create("work"); err != nil {
		t.Fatal(err)
	}
	select {
	case <-tasks.TerminalNotifications():
	case <-time.After(time.Second):
		t.Fatal("report did not complete")
	}
	voice := agent.NewRealtimeVoiceSession(fakeRouteAudio(agent.RealtimeAudioRouteDevice))
	muted := true
	voice.SetMuted(nil, &muted)
	dialog := &fakeAudioDialog{voice: voice, repeatEmpty: true}
	done := make(chan bool, 1)
	signal := make(chan os.Signal, 1)
	go func() { done <- runVoiceSession(cfg, dialog, r, signal, make(chan voiceEvent)) }()
	select {
	case exit := <-done:
		if exit {
			t.Fatal("idle timeout requested daemon exit")
		}
	case <-time.After(time.Second):
		signal <- os.Interrupt
		<-done
		t.Fatal("muted pending report prevented idle exit")
	}
	if !tasks.HasPendingReports() {
		t.Fatal("idle exit lost the unheard report")
	}
}

func TestUserAgentClassicConfirmationSignalsPendingAudioReport(t *testing.T) {
	tasks := agenttask.NewManager(userAgentRunnerFunc(func(ctx context.Context, _ string) (string, error) {
		agenttask.UserActionHandlerFromContext(ctx)(agenttask.UserAction{Reason: "confirm on device"})
		return "", nil
	}))
	defer tasks.Close()
	if _, err := tasks.Create("work"); err != nil {
		t.Fatal(err)
	}
	select {
	case <-tasks.WakeNotifications():
	case <-time.After(time.Second):
		t.Fatal("confirmation did not wake Classic")
	}
	if !hasPendingUserAgentReports(tasks) {
		t.Fatal("confirmation was rejected by the pending-report guard")
	}
	if terminal, _ := tasks.TerminalState(); len(terminal) != 0 {
		t.Fatal("confirmation incorrectly required a terminal result")
	}
}

// A pending report must not preempt audio already buffered by barge-in.
type reportAwareAudioDialog struct {
	*fakeAudioDialog
	speaking bool
}

func (d *reportAwareAudioDialog) VADSpeaking() bool          { return d.speaking }
func (d *reportAwareAudioDialog) UserAgentReportReady() bool { return true }
func (d *reportAwareAudioDialog) ProcessVADFrame(samples []int16) ([]int16, error) {
	utterance, err := d.fakeAudioDialog.ProcessVADFrame(samples)
	if utterance != nil {
		d.speaking = false
	}
	return utterance, err
}

func TestUserAgentPendingReportPreservesBargeInCaptureAndShutdown(t *testing.T) {
	for _, shutdown := range []bool{false, true} {
		t.Run(map[bool]string{false: "buffered speech", true: "shutdown"}[shutdown], func(t *testing.T) {
			signal := make(chan os.Signal, 1)
			dialog := &reportAwareAudioDialog{fakeAudioDialog: &fakeAudioDialog{frameSamples: 2, chunks: []*agent.AudioChunkResult{{PCM: pcm16BytesFromSamples(100, 200)}}, utterance: []int16{100, 200}}, speaking: true}
			if shutdown {
				signal <- os.Interrupt
			}
			utterance, exit := listenOneUtteranceInSession(dialog, signal, make(chan voiceEvent), time.Second, false, func() bool { return true })
			if shutdown {
				if !exit || len(dialog.frames) != 0 {
					t.Fatalf("pending report bypassed shutdown: exit=%t frames=%d", exit, len(dialog.frames))
				}
			} else if exit || len(utterance) != 2 || utterance[0] != 100 || len(dialog.frames) != 1 {
				t.Fatalf("pending report blocked buffered speech: utterance=%v exit=%t frames=%d", utterance, exit, len(dialog.frames))
			}
			if dialog.resets != 0 {
				t.Fatal("listening discarded the barge-in VAD state")
			}
		})
	}
}

func TestUserAgentSingleTurnWakeCapturesSpeechWithPendingReport(t *testing.T) {
	disabled := false
	cfg := agent.DefaultConfig()
	cfg.ConfigDir = t.TempDir()
	cfg.UserAgentEnabled = true
	cfg.InputMode = "stt"
	cfg.VoiceFollowupEnabled = &disabled
	cfg.Model.Provider = "fake"
	cfg.Model.Model = "fake"
	runtime, err := agent.NewRuntime(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer runtime.Close()
	tasks := agenttask.NewManager(userAgentRunnerFunc(func(context.Context, string) (string, error) { return "pending report", nil }))
	defer tasks.Close()
	runtime.SetWorkerTasks(tasks)
	if _, err := tasks.Create("work"); err != nil {
		t.Fatal(err)
	}
	select {
	case <-tasks.TerminalNotifications():
	case <-time.After(time.Second):
		t.Fatal("report did not become pending")
	}
	signal := make(chan os.Signal, 1)
	dialog := &reportAwareAudioDialog{fakeAudioDialog: &fakeAudioDialog{frameSamples: 2, chunks: []*agent.AudioChunkResult{{PCM: pcm16BytesFromSamples(100, 200)}}, utterance: []int16{100, 200}, runVoiceTurn: func(context.Context, agent.TurnInput, []int16) (agent.RunResult, error) {
		signal <- os.Interrupt
		return agent.RunResult{SpeechStreamed: true, SpeechPlaybackCompleted: true}, nil
	}}}
	watcher := &fakeWakeupWatcher{fireOnStart: true}
	done := make(chan struct{})
	go func() {
		defer close(done)
		runWakeupMode(cfg, dialog, runtime, signal, func(callback func()) (wakeupWatcher, error) { watcher.callback = callback; return watcher, nil })
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		signal <- os.Interrupt
		<-done
		t.Fatal("pending report prevented the wakeup's speech capture")
	}
	if len(dialog.utterances) != 1 || len(dialog.utterances[0]) != 2 || dialog.utterances[0][0] != 100 {
		t.Fatalf("speech was not captured: %v", dialog.utterances)
	}
	if !tasks.HasPendingReports() {
		t.Fatal("single-turn capture consumed the pending report")
	}
}
