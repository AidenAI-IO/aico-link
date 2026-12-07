package main

import (
	"context"
	"os"
	"strings"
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

func TestUserAgentUsesExistingQueueAndActionSchemaInBothModes(t *testing.T) {
	cfg := agent.DefaultConfig()
	cfg.ConfigDir = t.TempDir()
	cfg.Model.Provider = "fake"
	cfg.Model.Model = "fake"
	cfg.QuickCapture.Enabled = new(bool)
	runtime, err := agent.NewUserAgent(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer runtime.Close()
	server := agent.NewServer(runtime, ":0")
	defer server.Close()
	lifecycle := newInputLifecycle(runtime, server)
	lifecycle.classicVoiceDisabled = true
	lifecycle.runVoice = func(_ agent.Config, _ *agent.AudioDialog, shutdown chan os.Signal, stop <-chan struct{}) {
		select {
		case <-shutdown:
		case <-stop:
		}
	}
	if err := lifecycle.Start(cfg); err != nil {
		t.Fatal(err)
	}
	defer lifecycle.Close()
	tasks := lifecycle.tasks
	queue := tasks.DeliveryQueue()
	if queue == nil {
		t.Fatal("daemon did not reuse the existing EventQueue")
	}
	for _, mode := range []string{"stt", "realtime"} {
		next := cfg
		next.InputMode = mode
		next.VoiceModel.UseBackendAgent = false
		definitions := realtimeVoiceToolDefinitions(next, runtime)
		var action bool
		for _, definition := range definitions {
			if definition.Name != realtimeResponseUserActionTool {
				continue
			}
			action = true
			if !strings.Contains(string(definition.Parameters), "action_id") || !strings.Contains(string(definition.Parameters), "goal_revision") {
				t.Fatalf("%s created a different confirmation protocol: %s", mode, definition.Parameters)
			}
		}
		if !action {
			t.Fatalf("%s foreground omitted the existing task tools", mode)
		}
	}
	if lifecycle.tasks != tasks || tasks.DeliveryQueue() != queue {
		t.Fatal("engine selection replaced the task queue")
	}
}
