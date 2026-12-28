package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"aico-agent/internal/agent"
	"aico-agent/internal/agent/agentpath"
	"aico-agent/internal/agenttask"
	"aico-agent/internal/eventqueue"
)

type userAgentRunnerFunc func(context.Context, string) (string, error)

func (f userAgentRunnerFunc) Run(ctx context.Context, _ agenttask.Task, input string) (string, error) {
	return f(ctx, input)
}

func TestUserAgentModeSwitchPreservesRunningWorker(t *testing.T) {
	cfg := agent.DefaultConfig()
	cfg.ConfigDir = t.TempDir()
	cfg.InputMode = "stt"
	cfg.Model.Provider, cfg.Model.Model = "fake", "fake"
	cfg.QuickCapture.Enabled = new(bool)
	r, err := agent.NewUserAgent(cfg)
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
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("Worker did not start")
	}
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
	cfg.Model.Provider, cfg.Model.Model = "fake", "fake"
	cfg.QuickCapture.Enabled = new(bool)
	r, err := agent.NewUserAgent(cfg)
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

func TestUserAgentRealtimeToolOwnership(t *testing.T) {
	cfg := agent.DefaultConfig()
	cfg.ConfigDir = t.TempDir()
	cfg.InputMode = "realtime"
	cfg.Model.Provider = "fake"
	cfg.VoiceModel.Provider = "Voice"
	cfg.VoiceModelProviders = map[string]agent.VoiceModelProvider{"Voice": {Type: "moss"}}
	r, err := agent.NewUserAgent(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	if _, err := r.PrepareRoutines(); err != nil {
		t.Fatal(err)
	}
	tasks := agenttask.NewManager(staticTaskRunner{result: "report ready"})
	defer tasks.Close()
	r.SetWorkerTasks(tasks, classicTaskTools(r, tasks)...)
	bridge := &realtimeChatBridge{delivery: newRealtimeTaskEvents(tasks)}

	t.Run("skydive", func(t *testing.T) {
		sky := cfg
		sky.InputMode = "skydive"
		sky.VoiceModel.APIKey = "unused"
		for _, textOnly := range []bool{false, true} {
			session, executor := realtimeSessionSetup(sky, r, tasks, textOnly)
			if executor.runtime != nil || executor.tasks != nil || executor.clientDelegation || len(session.Tools) != 0 {
				t.Fatal("Skydive must not have a delegation path")
			}
			if delivery := executor.taskDelivery(bridge); delivery.tasks != nil || delivery.initialSignal() != nil {
				t.Fatal("Skydive inherited Worker delivery from the chat bridge")
			}
			if session.APIKey != "" || sky.RealtimeVoiceOnly() || session.ScreenVideo == textOnly {
				t.Fatal("Skydive must ignore stored voice credentials and share video only for live voice")
			}
		}
	})

	for _, provider := range []string{"moss", "qwen", "openai", "gemini", "speko", "xai", "volcengine", "stepfun", "openrouter"} {
		t.Run(provider, func(t *testing.T) {
			cfg.VoiceModelProviders = map[string]agent.VoiceModelProvider{"Voice": {Type: provider}}
			session, executor := realtimeSessionSetup(cfg, r, tasks, false)
			if session.InputSampleRate != 0 || session.OutputSampleRate != 0 || session.Voice != cfg.VoiceModel.Voice {
				t.Fatal("provider adapters own the default audio rates and voice")
			}
			if executor.tasks != tasks || executor.taskDelivery(bridge) != bridge.delivery {
				t.Fatal("lost the shared Worker manager")
			}
			switch provider {
			case "moss", "qwen", "openai":
				if !executor.clientDelegation || len(session.Tools) != 0 {
					t.Fatal("Live must use delegation without registering any foreground tools")
				}
			default:
				if executor.clientDelegation || len(session.Tools) != 1 || session.Tools[0].Name != realtimeDelegateTool {
					t.Fatalf("expected only the delegation function, got %+v", session.Tools)
				}
			}
			for _, name := range []string{"get_current_time", "recall_memory", "end_conversation", realtimeCreateTaskTool, realtimeQueryTaskTool, realtimeUpdateTaskTool, realtimeCancelTaskTool} {
				if strings.Contains(session.Instructions, name) {
					t.Fatalf("instructions refer to unavailable tool %s", name)
				}
			}
		})
	}

	t.Run("openrouter_gpt_live", func(t *testing.T) {
		cfg.VoiceModelProviders = map[string]agent.VoiceModelProvider{"Voice": {Type: "openai"}}
		nativeSession, _ := realtimeSessionSetup(cfg, r, tasks, false)
		cfg.VoiceModelProviders = map[string]agent.VoiceModelProvider{"Voice": {Type: "openrouter"}}
		gaSession, _ := realtimeSessionSetup(cfg, r, tasks, false)

		cfg.VoiceModelProviders = map[string]agent.VoiceModelProvider{
			"Voice": {Type: "openrouter", Model: "openai/gpt-live-1.2"},
		}
		session, executor := realtimeSessionSetup(cfg, r, tasks, false)
		if !executor.clientDelegation || len(session.Tools) != 0 {
			t.Fatalf("OpenRouter GPT-Live must use native client delegation without tools: clientDelegation=%v tools=%+v", executor.clientDelegation, session.Tools)
		}
		if session.Instructions != nativeSession.Instructions || session.Instructions == gaSession.Instructions {
			t.Fatalf("OpenRouter GPT-Live instructions must use client delegation rather than function delegation")
		}
	})
}

func TestUserAgentTaskDeliveryRecoversAfterReopenFailure(t *testing.T) {
	for _, reset := range []bool{false, true} {
		t.Run(map[bool]string{false: "history clear", true: "failed reset"}[reset], func(t *testing.T) {
			cfg := agent.DefaultConfig()
			cfg.ConfigDir = t.TempDir()
			cfg.InputMode = "realtime"
			cfg.Model.Provider, cfg.Model.Model = "fake", "fake"
			cfg.QuickCapture.Enabled = new(bool)
			r, err := agent.NewUserAgent(cfg)
			if err != nil {
				t.Fatal(err)
			}
			defer r.Close()
			s := agent.NewServer(r, ":0")
			defer s.Close()
			c := newInputLifecycle(r, s)
			c.newDialog = func(agent.Config) (*agent.AudioDialog, error) { return nil, nil }
			started := make(chan struct{}, 3)
			c.runVoice = func(_ agent.Config, _ *agent.AudioDialog, shutdown chan os.Signal, _ <-chan struct{}) {
				started <- struct{}{}
				<-shutdown
			}
			if err := c.Start(cfg); err != nil {
				t.Fatal(err)
			}
			defer c.Close()
			select {
			case <-started:
			case <-time.After(time.Second):
				t.Fatal("input did not start")
			}
			old := c.tasks
			path := agentpath.RealtimeEventQueueFile(cfg.ConfigDir)
			failed := errors.New("reset incomplete")
			breakReopen := func(context.Context) error {
				if err := os.WriteFile(path, []byte("invalid queue"), 0600); err != nil {
					t.Fatal(err)
				}
				if reset {
					return failed
				}
				return nil
			}
			if reset {
				err = c.handoffReset(context.Background(), breakReopen)
			} else {
				err = c.clearHistory(context.Background(), breakReopen)
			}
			if err == nil {
				t.Fatal("reopen failure was hidden")
			}
			if reset && !errors.Is(err, failed) {
				t.Fatalf("reset error lost: %v", err)
			}
			c.mu.Lock()
			stale := c.tasks != nil || r.WorkerTasks() != nil
			c.mu.Unlock()
			if stale {
				t.Fatal("closed task manager remains installed")
			}
			if err := os.Remove(path); err != nil {
				t.Fatal(err)
			}
			select {
			case <-started:
			case <-time.After(3 * time.Second):
				t.Fatal("input did not recover automatically")
			}
			// The process-lifetime manager is rebound with a reopened queue.
			c.mu.Lock()
			recovered := c.tasks == old && c.tasks.DeliveryQueue() != nil && r.WorkerTasks() == c.tasks
			c.mu.Unlock()
			if !recovered {
				t.Fatal("task service was not rebound")
			}
		})
	}
}

func TestClassicTaskReportRetriesAckWithoutDuplicatingNotice(t *testing.T) {
	cfg := agent.DefaultConfig()
	cfg.ConfigDir = t.TempDir()
	cfg.InputMode = "stt"
	cfg.Model.Provider, cfg.Model.Model = "fake", "fake"
	r, err := agent.NewUserAgent(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	s := agent.NewServer(r, ":0")
	defer s.Close()
	directory := filepath.Join(t.TempDir(), "queue")
	path := filepath.Join(directory, "events.json")
	q, err := eventqueue.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	tasks := agenttask.NewManager(staticTaskRunner{result: "unique report"})
	defer tasks.Close()
	if err := tasks.SetDeliveryQueue(q); err != nil {
		t.Fatal(err)
	}
	changed := q.Subscribe()
	if _, err := tasks.Create("report"); err != nil {
		t.Fatal(err)
	}
	select {
	case <-changed:
	case <-time.After(time.Second):
		t.Fatal("task did not finish")
	}
	if err := os.Rename(directory, directory+"-saved"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(directory, []byte("block ACK writes"), 0600); err != nil {
		t.Fatal(err)
	}
	c := newInputLifecycle(r, s)
	c.cfg, c.tasks = cfg, tasks
	voice := s.ClaimRealtimeVoiceSession(cfg, agent.RealtimeAudioRouteDevice)
	voice.MarkReady()
	defer s.EndRealtimeVoiceSession(voice, "")
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); c.runClassicTextReports(ctx) }()
	defer func() { cancel(); <-done }()
	// Keep the ACK fault across several delivery ticks.
	deadline := time.Now().Add(1800 * time.Millisecond)
	for time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	c.mu.Lock()
	notices := 0
	for _, message := range r.UserContextDump().Messages {
		if message.Role == "notice" && strings.Contains(message.Content, "unique report") {
			notices++
		}
	}
	c.mu.Unlock()
	if notices != 1 || len(q.ListPending()) != 1 {
		t.Fatalf("notices=%d pending=%d", notices, len(q.ListPending()))
	}
	if err := os.Remove(directory); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(directory+"-saved", directory); err != nil {
		t.Fatal(err)
	}
	deadline = time.Now().Add(2 * time.Second)
	for len(q.ListPending()) != 0 && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	if len(q.ListPending()) != 0 {
		t.Fatal("ACK retry did not settle event")
	}
}

// Clearing history suspends and reattaches the process-lifetime task manager
// that memory maintenance shares, instead of closing it.
func TestHistoryClearKeepsTheSharedTaskManagerOpen(t *testing.T) {
	cfg := agent.DefaultConfig()
	cfg.ConfigDir = t.TempDir()
	cfg.InputMode = "realtime"
	cfg.Model.Provider, cfg.Model.Model = "fake", "fake"
	cfg.QuickCapture.Enabled = new(bool)
	r, err := agent.NewUserAgent(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	s := agent.NewServer(r, ":0")
	defer s.Close()
	c := newInputLifecycle(r, s)
	c.newDialog = func(agent.Config) (*agent.AudioDialog, error) { return nil, nil }
	c.runVoice = func(_ agent.Config, _ *agent.AudioDialog, shutdown chan os.Signal, _ <-chan struct{}) { <-shutdown }
	if err := c.Start(cfg); err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if c.tasks != r.TaskManager() {
		t.Fatal("the daemon does not use the runtime's shared task manager")
	}
	// Previews of recovered tasks rely on every recovery record being gone
	// before the conversation is cleared.
	const continuation = "task-continuation/v1"
	if err := c.tasks.DeliveryQueue().SaveCheckpoint(continuation, []byte(`{}`)); err != nil {
		t.Fatal(err)
	}
	if err := c.clearHistory(context.Background(), func(context.Context) error {
		queue, err := eventqueue.Open(agentpath.RealtimeEventQueueFile(cfg.ConfigDir))
		if err == nil && queue.Checkpoints()[continuation] != nil {
			err = errors.New("conversation cleared before the recovery record")
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
	c.mu.Lock()
	tasks := c.tasks
	c.mu.Unlock()
	if tasks != r.TaskManager() || tasks.DeliveryQueue() == nil {
		t.Fatal("history clear did not reattach the shared manager")
	}
	if _, err := r.TaskManager().Submit(agenttask.Request{Kind: agenttask.KindRecap, Prompt: "recap", Silent: true}); err != nil {
		t.Fatalf("shared manager rejects memory recaps after a history clear: %v", err)
	}
}

// History clear reattaches the same manager to a reopened queue; the classic
// report loop must read the new queue, not the detached one.
func TestClassicReportsFollowTheQueueAfterHistoryClear(t *testing.T) {
	cfg := agent.DefaultConfig()
	cfg.ConfigDir = t.TempDir()
	cfg.InputMode = "stt"
	cfg.Model.Provider, cfg.Model.Model = "fake", "fake"
	cfg.QuickCapture.Enabled = new(bool)
	r, err := agent.NewUserAgent(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	s := agent.NewServer(r, ":0")
	defer s.Close()
	c := newInputLifecycle(r, s)
	c.classicVoiceDisabled = true
	if err := c.Start(cfg); err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	// Let the report loop (500 ms ticks) bind to the first queue.
	time.Sleep(1200 * time.Millisecond)
	if err := c.clearHistory(context.Background(), func(context.Context) error { return nil }); err != nil {
		t.Fatal(err)
	}
	c.mu.Lock()
	tasks := c.tasks
	c.mu.Unlock()
	tasks.SetRunner(staticTaskRunner{result: "report after clear"})
	if _, err := tasks.Create("work"); err != nil {
		t.Fatal(err)
	}
	// A disconnected phone must not turn an idle Classic queue into a
	// delivered text notice. Only the next activation may consume it.
	queue := tasks.DeliveryQueue()
	deadline := time.Now().Add(3 * time.Second)
	for len(queue.ListPending()) == 0 && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	time.Sleep(1100 * time.Millisecond)
	if len(queue.ListPending()) != 1 {
		t.Fatal("idle Classic discarded the result before activation")
	}
	voice := s.ClaimRealtimeVoiceSession(cfg, agent.RealtimeAudioRouteDevice)
	voice.MarkReady()
	defer s.EndRealtimeVoiceSession(voice, "")
	deadline = time.Now().Add(3 * time.Second)
	for {
		c.mu.Lock()
		reported := false
		for _, message := range r.UserContextDump().Messages {
			if message.Role == "notice" && strings.Contains(message.Content, "report after clear") {
				reported = true
			}
		}
		c.mu.Unlock()
		if reported {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("result finished after a history clear was never reported")
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// A notice already committed to the conversation but not yet acknowledged
// stays suppressed when the reader follows a reopened queue that still holds
// its event, as after a failed handoff reset, and the reader then settles it.
func TestReaderKeepsOwedAcksAcrossAReopenedQueue(t *testing.T) {
	path := filepath.Join(t.TempDir(), "events.json")
	first, err := eventqueue.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	tasks := agenttask.NewManager(staticTaskRunner{result: "report"})
	defer tasks.Close()
	if err := tasks.SetDeliveryQueue(first); err != nil {
		t.Fatal(err)
	}
	changed := first.Subscribe()
	task, err := tasks.Create("report")
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-changed:
	case <-time.After(time.Second):
		t.Fatal("task did not finish")
	}
	reader := newRealtimeTaskEvents(tasks)
	// The notice was committed, but its ACK is still owed.
	reader.acking = map[string]struct{}{agenttask.FinishedEventID(task.ID): {}}
	tasks.Suspend()
	reopened, err := eventqueue.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := tasks.SetDeliveryQueue(reopened); err != nil {
		t.Fatal(err)
	}
	next := followDeliveryQueue(reader, tasks)
	if pending := next.pending(); len(pending) != 0 {
		t.Fatalf("a committed notice is offered again: %+v", pending)
	}
	next.reconcile()
	if pending := reopened.ListPending(); len(pending) != 0 {
		t.Fatalf("the owed ACK was not settled: %+v", pending)
	}
}

// classicReportFixture is a Classic lifecycle with a queue-backed task
// manager and a scripted speaker.
type classicReportFixture struct {
	c     *inputLifecycle
	r     *agent.Runtime
	q     *eventqueue.Queue
	tasks *agenttask.Manager
}

func stopTestVoiceSession(t *testing.T, sigChan chan os.Signal, stopped <-chan struct{}) {
	t.Helper()
	select {
	case <-stopped:
		return
	default:
	}
	select {
	case sigChan <- os.Interrupt:
	default:
	}
	select {
	case <-stopped:
	case <-time.After(3 * time.Second):
		t.Error("voice session did not stop")
	}
}

func newClassicReportFixture(t *testing.T, runner agenttask.Runner) *classicReportFixture {
	t.Helper()
	cfg := agent.DefaultConfig()
	cfg.ConfigDir = t.TempDir()
	cfg.InputMode = "stt"
	cfg.Model.Provider, cfg.Model.Model = "fake", "fake"
	r, err := agent.NewUserAgent(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { r.Close() })
	s := agent.NewServer(r, ":0")
	t.Cleanup(func() { s.Close() })
	q, err := eventqueue.Open(filepath.Join(t.TempDir(), "events.json"))
	if err != nil {
		t.Fatal(err)
	}
	tasks := agenttask.NewManager(runner)
	t.Cleanup(tasks.Close)
	if err := tasks.SetDeliveryQueue(q); err != nil {
		t.Fatal(err)
	}
	c := newInputLifecycle(r, s)
	c.cfg, c.tasks = cfg, tasks
	return &classicReportFixture{c: c, r: r, q: q, tasks: tasks}
}

// create starts a task and waits until its outcome is queued.
func (f *classicReportFixture) create(t *testing.T, prompt string) {
	t.Helper()
	want := len(f.q.ListPending()) + 1
	if _, err := f.tasks.Create(prompt); err != nil {
		t.Fatal(err)
	}
	f.waitPending(t, want)
}

func (f *classicReportFixture) waitPending(t *testing.T, want int) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for len(f.q.ListPending()) != want && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if got := len(f.q.ListPending()); got != want {
		t.Fatalf("pending events = %d, want %d", got, want)
	}
}

// run starts the report loop and returns a stop function.
func (f *classicReportFixture) run(t *testing.T) func() {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); f.c.runClassicTextReports(ctx) }()
	return func() { cancel(); <-done }
}

func (f *classicReportFixture) notices(text string) int {
	f.c.mu.Lock()
	defer f.c.mu.Unlock()
	notices := 0
	for _, message := range f.r.UserContextDump().Messages {
		if message.Role == "notice" && strings.Contains(message.Content, text) {
			notices++
		}
	}
	return notices
}

func shortenClassicReportRetries(t *testing.T) {
	t.Helper()
	retry := classicReportRetryDelay
	classicReportRetryDelay = 10 * time.Millisecond
	t.Cleanup(func() { classicReportRetryDelay = retry })
}

// With a speaker, a Classic result is delivered only after it played: it
// stays in the queue while it plays and after a failed attempt, and a fault
// that never clears stops repeating it after realtimeTaskUpdateTellings.
func TestClassicReportIsDeliveredOnlyAfterPlayback(t *testing.T) {
	for _, tc := range []struct {
		name     string
		failures int
		err      error
		calls    int
	}{
		{"plays at once", 0, nil, 1},
		{"retries a failed attempt", 1, errors.New("playback failed"), 2},
		{"gives up after repeated failures", 100, errors.New("playback failed"), realtimeTaskUpdateTellings},
		{"a busy speaker is not a failed attempt", realtimeTaskUpdateTellings + 1, agent.ErrSpeakerBusy, realtimeTaskUpdateTellings + 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			shortenClassicReportRetries(t)
			f := newClassicReportFixture(t, staticTaskRunner{result: "unique report"})
			f.create(t, "report")
			var mu sync.Mutex
			var spoken []string
			ackedEarly := false
			f.c.speakReport = func(_ context.Context, text string) error {
				mu.Lock()
				defer mu.Unlock()
				spoken = append(spoken, text)
				if len(f.q.ListPending()) != 1 {
					ackedEarly = true
				}
				if len(spoken) <= tc.failures {
					return tc.err
				}
				return nil
			}
			defer f.run(t)()
			deadline := time.Now().Add(8 * time.Second)
			for len(f.q.ListPending()) != 0 && time.Now().Before(deadline) {
				time.Sleep(20 * time.Millisecond)
			}
			if len(f.q.ListPending()) != 0 {
				t.Fatal("result was never settled")
			}
			time.Sleep(100 * time.Millisecond)
			mu.Lock()
			defer mu.Unlock()
			if ackedEarly {
				t.Fatal("result left the queue before it played")
			}
			if len(spoken) != tc.calls || !strings.Contains(spoken[0], "unique report") {
				t.Fatalf("spoken=%q, want %d attempts of the report", spoken, tc.calls)
			}
			if notices := f.notices("unique report"); notices != 1 {
				t.Fatalf("notices=%d, want the text notice written once", notices)
			}
		})
	}
}

// Playback runs outside the lifecycle lock, so the mode can change meanwhile.
// A result that finishes playing after the switch to Realtime is left in the
// queue for Realtime, not acknowledged by Classic.
func TestClassicReportPlaybackFinishingAfterModeSwitchIsNotAcknowledged(t *testing.T) {
	f := newClassicReportFixture(t, staticTaskRunner{result: "unique report"})
	f.create(t, "report")
	playing, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	f.c.speakReport = func(ctx context.Context, _ string) error {
		once.Do(func() { close(playing) })
		select {
		case <-release:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	defer f.run(t)()
	select {
	case <-playing:
	case <-time.After(3 * time.Second):
		t.Fatal("result was not played")
	}
	f.c.mu.Lock()
	f.c.cfg.InputMode = "realtime"
	f.c.mu.Unlock()
	close(release)
	time.Sleep(1200 * time.Millisecond)
	if len(f.q.ListPending()) != 1 {
		t.Fatal("Classic acknowledged a result after the switch to Realtime")
	}
}

// Results that finish close together are told in one telling, and a result
// the user speaks over steps down as in Realtime: told again, then only asked
// about, then dropped. A clear "I don't want it" drops it at once.
func TestClassicReportsBatchAndStepDownWhenSpokenOver(t *testing.T) {
	verdict := agent.InterruptedReportUnsure
	original := decideClassicInterruptedResult
	decideClassicInterruptedResult = func(context.Context, *agent.Runtime, string, string) agent.InterruptedReportVerdict { return verdict }
	defer func() { decideClassicInterruptedResult = original }()

	f := newClassicReportFixture(t, staticTaskRunner{result: "unique report"})
	c := f.c
	reports := c.classicReportState()
	delivery := followDeliveryQueue(nil, f.tasks)
	task := func(id string) agenttask.Task {
		return agenttask.Task{ID: id, Status: agenttask.StatusCompleted, Result: "r " + id}
	}
	tell := func(tasks ...agenttask.Task) *classicSpokenReport {
		return &classicSpokenReport{tasks: tasks, told: tasks, text: classicReportTelling(tasks, nil)}
	}

	// Spoken over with unclear words, a result is only asked about; spoken
	// over with words that want it, it is told again.
	c.interruptClassicReport(reports, tell(task("a")), "wait")
	if reports.retelling["a"] != realtimeAskToRetell {
		t.Fatalf("unclear interruption: retelling=%v, want a question", reports.retelling["a"])
	}
	verdict = agent.InterruptedReportWanted
	c.interruptClassicReport(reports, tell(task("b")), "go on")
	if reports.retelling["b"] != realtimeRetell {
		t.Fatalf("wanted interruption: retelling=%v, want told again", reports.retelling["b"])
	}
	// Spoken over again with unclear words, it is dropped.
	verdict = agent.InterruptedReportUnsure
	c.interruptClassicReport(reports, tell(task("a")), "wait")
	if _, still := reports.retelling["a"]; still {
		t.Fatal("a result spoken over again was not dropped")
	}
	previousLocale := askedLocale
	askedLocale = "zh-CN"
	t.Cleanup(func() { askedLocale = previousLocale })
	if got := classicReportTelling(nil, []agenttask.Task{task("a")}); got != classicAskToRetell("zh-CN") {
		t.Fatalf("question telling = %q", got)
	}
	// The question played; an answer that does not want it drops it, and one
	// that wants it brings it back.
	reports.retelling["a"], reports.retelling["b"] = classicAwaitingAnswer, classicAwaitingAnswer
	reports.awaiting["a"], reports.awaiting["b"] = task("a"), task("b")
	verdict = agent.InterruptedReportWanted
	c.answerClassicReports(reports, "yes")
	if reports.retelling["a"] != realtimeRetell {
		t.Fatalf("wanted answer: retelling=%v", reports.retelling["a"])
	}
	reports.retelling["a"] = classicAwaitingAnswer
	reports.awaiting["a"] = task("a")
	verdict = agent.InterruptedReportUnwanted
	c.answerClassicReports(reports, "no thanks")
	if _, still := reports.retelling["a"]; still {
		t.Fatal("unwanted answer did not drop the result")
	}

	// A clear refusal drops at once.
	verdict = agent.InterruptedReportUnwanted
	c.interruptClassicReport(reports, tell(task("d")), "stop")
	if _, still := reports.retelling["d"]; still {
		t.Fatal("a clear refusal did not drop the result")
	}
	_ = delivery
}

// Two results that finish within the batching window are spoken in one
// telling.
func TestClassicReportsFinishingTogetherAreToldOnce(t *testing.T) {
	shortenClassicReportRetries(t)
	f := newClassicReportFixture(t, staticTaskRunner{result: "shared outcome"})
	f.create(t, "first")
	f.create(t, "second")
	var mu sync.Mutex
	var spoken []string
	f.c.speakReport = func(_ context.Context, text string) error {
		mu.Lock()
		defer mu.Unlock()
		spoken = append(spoken, text)
		return nil
	}
	defer f.run(t)()
	deadline := time.Now().Add(4 * time.Second)
	for len(f.q.ListPending()) != 0 && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	if len(f.q.ListPending()) != 0 {
		t.Fatal("results were never settled")
	}
	mu.Lock()
	defer mu.Unlock()
	if len(spoken) != 1 || strings.Count(spoken[0], "shared outcome") != 2 {
		t.Fatalf("spoken=%q, want both results in one telling", spoken)
	}
}

// A result reserved for idle playback stays pending, but the session listen
// must keep waiting instead of restarting every readiness check.
func TestClassicDueSkipsResultAlreadyBeingSpoken(t *testing.T) {
	f := newClassicReportFixture(t, staticTaskRunner{result: "Please sign in."})
	f.create(t, "log in")
	f.c.speakReport = func(context.Context, string) error { return nil }
	reports := f.c.classicReportState()
	delivery := followDeliveryQueue(nil, f.tasks)
	reports.batch.collect(delivery)
	reports.batch.expire()
	f.c.mu.Lock()
	next := f.c.prepareClassicReports(context.Background(), delivery, reports)
	f.c.mu.Unlock()
	if next == nil {
		t.Fatal("action request was not prepared")
	}

	dialog := &fakeAudioDialog{}
	dialog.SetVoiceSession(&agent.RealtimeVoiceSession{})
	session := newClassicSessionReports(f.c, dialog, f.r, make(chan os.Signal, 1), make(chan voiceEvent, 1))
	if session.due() {
		t.Fatal("listen ended for an action request that was already being spoken")
	}
	f.c.endClassicTelling(next.tasks)
	session.dueCheck = time.Time{}
	if !session.due() {
		t.Fatal("action request was not ready after its telling was released")
	}
	f.c.beginClassicTelling(next.tasks)
	f.c.settleClassicReport(context.Background(), delivery, reports, next, nil, false, "")
}

// Recognition that fails after the user speaks over a result settles that
// interruption, so the session can tell the result again.
func TestClassicInterruptedResultIsToldAgainAfterRecognitionFails(t *testing.T) {
	f := newClassicReportFixture(t, staticTaskRunner{result: "Please sign in."})
	f.create(t, "log in")
	vad := newTestAudioVAD(t, nil)
	frame := make([]int16, vad.FrameSamples())
	speech := &agent.AudioChunkResult{PCM: pcm16BytesFromSamples(frame...)}
	silence := &agent.AudioChunkResult{PCM: pcm16BytesFromSamples(make([]int16, vad.FrameSamples())...)}
	chunks := make([]*agent.AudioChunkResult, 0, 40)
	probabilities := make([]float64, 0, 40)
	for i := 0; i < 28; i++ {
		chunks = append(chunks, speech)
		probabilities = append(probabilities, 0.9)
	}
	for i := 0; i < 8; i++ {
		chunks = append(chunks, silence)
		probabilities = append(probabilities, 0)
	}
	var speaks atomic.Int32
	dialog := &fakeAudioDialog{
		chunks:         chunks,
		repeatEmpty:    true,
		readDelay:      40 * time.Millisecond,
		canSpeakReport: true,
		vad:            newTestAudioVAD(t, probabilities),
		speak: func(ctx context.Context) error {
			if speaks.Add(1) == 1 {
				<-ctx.Done()
				return ctx.Err()
			}
			return nil
		},
		prepareTurnInput: func([]int16) (agent.TurnInput, error) {
			return agent.TurnInput{}, errors.New("recognition failed")
		},
	}
	sigChan := make(chan os.Signal, 1)
	reports := newClassicSessionReports(f.c, dialog, f.r, sigChan, make(chan voiceEvent, 1))
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		runVoiceSessionWithReports(agent.Config{VoiceFollowupTimeoutMs: 800, VoiceFirstTurnTimeoutMs: 800}, dialog, f.r, sigChan, make(chan voiceEvent, 1), reports)
	}()
	t.Cleanup(func() { stopTestVoiceSession(t, sigChan, stopped) })
	deadline := time.Now().Add(8 * time.Second)
	for speaks.Load() < 2 && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	if speaks.Load() < 2 {
		t.Fatalf("speaks=%d, want the interrupted action request told again", speaks.Load())
	}
	select {
	case <-stopped:
	case <-time.After(3 * time.Second):
		t.Fatal("session did not finish after the repeated telling")
	}
}

// A result that arrives while a Classic voice session is listening is told
// inside the session, and the session keeps listening afterwards.
func TestClassicSessionTellsAResultWhileListening(t *testing.T) {
	f := newClassicReportFixture(t, staticTaskRunner{result: "session outcome"})
	dialog := &fakeAudioDialog{frameSamples: 2, repeatEmpty: true, readDelay: 5 * time.Millisecond, canSpeakReport: true}
	sigChan := make(chan os.Signal, 1)
	events := make(chan voiceEvent, 1)
	reports := newClassicSessionReports(f.c, dialog, f.r, sigChan, events)
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		runVoiceSessionWithReports(agent.Config{VoiceFollowupTimeoutMs: 1500, VoiceFirstTurnTimeoutMs: 1500}, dialog, f.r, sigChan, events, reports)
	}()
	t.Cleanup(func() { stopTestVoiceSession(t, sigChan, stopped) })
	time.Sleep(200 * time.Millisecond)
	f.create(t, "work")
	select {
	case <-stopped:
	case <-time.After(5 * time.Second):
		t.Fatal("session did not end")
	}
	dialog.opsMu.Lock()
	spoken := append([]string(nil), dialog.spoken...)
	dialog.opsMu.Unlock()
	if len(spoken) != 1 || !strings.Contains(spoken[0], "session outcome") {
		t.Fatalf("spoken=%q, want the result told inside the session", spoken)
	}
	if len(f.q.ListPending()) != 0 {
		t.Fatal("result told in the session was not settled")
	}
}

// Speaking before a task report starts is the next user turn. It leaves the
// result queued and does not spend the playback-failure budget.
func TestClassicSessionBargeInBeforePlaybackKeepsResultQueued(t *testing.T) {
	f := newClassicReportFixture(t, staticTaskRunner{result: "queued report"})
	f.create(t, "work")
	f.c.cfg.VoiceFollowupTimeoutMs = 300
	vad := newTestAudioVAD(t, nil)
	frame := make([]int16, vad.FrameSamples())
	chunks := make([]*agent.AudioChunkResult, 0, 16)
	probabilities := make([]float64, 0, 16)
	for i := 0; i < 16; i++ {
		chunks = append(chunks, &agent.AudioChunkResult{PCM: pcm16BytesFromSamples(frame...)})
		probabilities = append(probabilities, 0.9)
	}
	dialog := &fakeAudioDialog{
		chunks:         chunks,
		repeatEmpty:    true,
		readDelay:      40 * time.Millisecond,
		canSpeakReport: true,
		vad:            newTestAudioVAD(t, probabilities),
		speak: func(ctx context.Context) error {
			<-ctx.Done()
			return ctx.Err()
		},
	}
	if err := dialog.StartRecording(); err != nil {
		t.Fatal(err)
	}
	dialog.SetVoiceSession(&agent.RealtimeVoiceSession{})
	session := newClassicSessionReports(f.c, dialog, f.r, make(chan os.Signal, 1), make(chan voiceEvent, 1))
	session.delivery = followDeliveryQueue(nil, f.tasks)
	pending := session.delivery.pending()
	if len(pending) != 1 {
		t.Fatalf("pending results = %d, want 1", len(pending))
	}
	next := &classicSpokenReport{tasks: pending, told: pending, text: "queued report"}
	reports := f.c.classicReportState()
	for i := 0; i < realtimeTaskUpdateTellings; i++ {
		outcome := session.play(context.Background(), f.c, reports, next)
		if outcome.hold || outcome.exit || outcome.ended {
			t.Fatalf("barge-in %d ended playback: %+v", i+1, outcome)
		}
		if len(f.q.ListPending()) != 1 {
			t.Fatalf("barge-in %d settled the result without playback", i+1)
		}
		if attempt := reports.attempts[deliveryEventID(pending[0])]; attempt != nil && attempt.tellings != 0 {
			t.Fatalf("barge-in %d counted as a playback failure: %+v", i+1, attempt)
		}
		dialog.chunks = append([]*agent.AudioChunkResult(nil), chunks...)
		dialog.vad = newTestAudioVAD(t, probabilities)
	}
}

// A session that ends while the lifecycle lock is busy still settles an
// unanswered question on the next idle poll.
func TestClassicSessionEndSettlesQuestionAfterBusyLock(t *testing.T) {
	f := newClassicReportFixture(t, staticTaskRunner{result: "queued report"})
	reports := f.c.classicReportState()
	task := agenttask.Task{ID: "asked", Status: agenttask.StatusCompleted, Result: "queued report"}
	reports.retelling[task.ID] = classicAwaitingAnswer
	reports.awaiting[task.ID] = task
	session := newClassicSessionReports(f.c, &fakeAudioDialog{}, f.r, make(chan os.Signal, 1), make(chan voiceEvent, 1))

	f.c.mu.Lock()
	done := make(chan struct{})
	go func() {
		session.finish()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(time.Second):
		f.c.mu.Unlock()
		t.Fatal("session end waited for the lifecycle lock")
	}
	f.c.mu.Unlock()

	stop := f.run(t)
	defer stop()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		f.c.mu.Lock()
		waiting := len(reports.awaiting)
		f.c.mu.Unlock()
		if waiting == 0 {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("unanswered question stayed blocked after the session ended")
}

// Close waits for the voice session while holding the lifecycle lock. The
// session must be able to clear its speaker without taking that lock.
func TestClassicCloseReturnsWhileTaskReportIsSpeaking(t *testing.T) {
	cfg := agent.DefaultConfig()
	cfg.ConfigDir = t.TempDir()
	cfg.InputMode = "stt"
	cfg.Model.Provider, cfg.Model.Model = "fake", "fake"
	cfg.QuickCapture.Enabled = new(bool)
	r, err := agent.NewUserAgent(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { r.Close() })
	s := agent.NewServer(r, ":0")
	t.Cleanup(func() { s.Close() })
	q, err := eventqueue.Open(filepath.Join(t.TempDir(), "events.json"))
	if err != nil {
		t.Fatal(err)
	}
	tasks := agenttask.NewManager(staticTaskRunner{result: "queued report"})
	t.Cleanup(tasks.Close)
	if err := tasks.SetDeliveryQueue(q); err != nil {
		t.Fatal(err)
	}
	c := newInputLifecycle(r, s)
	c.cfg, c.tasks = cfg, tasks
	c.newDialog = func(agent.Config) (*agent.AudioDialog, error) { return nil, nil }
	speaking := make(chan struct{})
	c.runVoice = func(_ agent.Config, _ *agent.AudioDialog, shutdown chan os.Signal, _ <-chan struct{}) {
		dialog := &fakeAudioDialog{frameSamples: 2, repeatEmpty: true, canSpeakReport: true}
		dialog.SetVoiceSession(&agent.RealtimeVoiceSession{})
		dialog.speak = func(ctx context.Context) error {
			select {
			case <-speaking:
			default:
				close(speaking)
			}
			<-ctx.Done()
			return ctx.Err()
		}
		if err := dialog.StartRecording(); err != nil {
			return
		}
		reports := newClassicSessionReports(c, dialog, r, shutdown, make(chan voiceEvent, 1))
		for {
			outcome := reports.tell(context.Background())
			if outcome.exit {
				return
			}
			select {
			case <-shutdown:
				return
			default:
			}
		}
	}
	if _, err := tasks.Create("work"); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(2 * time.Second)
	for len(q.ListPending()) == 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if len(q.ListPending()) == 0 {
		t.Fatal("result was not queued")
	}
	if err := c.Start(cfg); err != nil {
		t.Fatal(err)
	}
	select {
	case <-speaking:
	case <-time.After(3 * time.Second):
		c.Close()
		t.Fatal("task report did not start speaking")
	}
	closed := make(chan struct{})
	go func() {
		c.Close()
		close(closed)
	}()
	select {
	case <-closed:
	case <-time.After(2 * time.Second):
		t.Fatal("Close hung while a task report was speaking")
	}
}
