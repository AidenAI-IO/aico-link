package agent

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"aico-agent/internal/agent/contextmanager"
	"aico-agent/internal/agent/messages"
	"github.com/tmc/langchaingo/llms"
	langtools "github.com/tmc/langchaingo/tools"
)

func TestScheduleRuntimeRestoresTaskAcrossSwitches(t *testing.T) {
	for _, compact := range []bool{false, true} {
		for _, restart := range []bool{false, true} {
			t.Run(fmt.Sprintf("compact=%t/restart=%t", compact, restart), func(t *testing.T) {
				cfg := withTestConfigDir(t, Config{Model: ModelConfig{Provider: "fake"}, Instruction: "Answer directly."})
				model := &scriptedModel{responses: []*llms.ContentResponse{
					contentResponse("Shipment BLUE-4821 is pending."),
					contentResponse("Battery is 72%."),
					contentResponse("First scheduled check: shipment status is IN-TRANSIT."),
					contentResponse("Battery is 71%."),
					contentResponse("Second scheduled check completed."),
				}}
				makeRuntime := func() *Runtime {
					return NewRuntimeWithDeps(cfg, &testModelResolver{model: model}, NewMemoryManager(""), &ToolSet{tools: map[string]langtools.Tool{}}, NewSkillIndex())
				}
				runtime := makeRuntime()
				t.Cleanup(func() { _ = runtime.Close() })
				ctx := context.Background()
				if _, err := runtime.Run(ctx, RunRequest{Input: "Check shipment BLUE-4821 later."}); err != nil {
					t.Fatal(err)
				}
				// The schedule records the foreground conversation it was created in.
				origin := runtime.contextManager.GetSessionID()
				if compact {
					// The schedule still holds the pre-compaction ID. Only the new
					// revision knows this progress, so reopening origin is incorrect.
					list := runtime.contextManager.CloneMessageList()
					list = append(list[:1], messages.Message{Role: messages.MessageRoleUser, Content: "Compacted task: shipment BLUE-4821; tracking page is TRACKING-V2.", CompactionSummary: true})
					child, err := contextmanager.NewContextManagerRevisionFromMessageList(runtime.contextManager, list)
					if err != nil {
						t.Fatal(err)
					}
					if err := runtime.contextManager.Activate(child); err != nil {
						t.Fatal(err)
					}
				}
				for occurrence := 0; occurrence < 2; occurrence++ {
					// An intervening task runs in its own worker conversation.
					if _, err := runtime.Run(ctx, guiWorkerTestRequest("Unrelated task: read battery level.")); err != nil {
						t.Fatal(err)
					}
					if restart {
						if err := runtime.Close(); err != nil {
							t.Fatal(err)
						}
						runtime = makeRuntime()
					}
					if _, err := runtime.Run(ctx, RunRequest{Input: "Continue the scheduled shipment check.", WaitForIdle: true, ResumeSessionID: origin}); err != nil {
						t.Fatal(err)
					}
					input := model.messages[2+2*occurrence]
					if !runtimeModelCallContains(input, "BLUE-4821") || runtimeModelCallContains(input, "read battery level") {
						t.Fatal("scheduled run lost its task context or inherited the intervening task")
					}
					if compact && !runtimeModelCallContains(input, "TRACKING-V2") {
						t.Fatal("scheduled run reverted compaction")
					}
					if occurrence > 0 && !runtimeModelCallContains(input, "IN-TRANSIT") {
						t.Fatal("repeated schedule lost its previous occurrence's result")
					}
				}
				if err := runtime.ClearMemory(ctx); err != nil {
					t.Fatal(err)
				}
				if _, err := runtime.Run(ctx, RunRequest{Input: "Continue old schedule.", ResumeSessionID: origin}); err == nil || !strings.Contains(err.Error(), "session was cleared or replaced") {
					t.Fatalf("cleared schedule resumed: %v", err)
				}
			})
		}
	}
}

func TestScheduleRuntimeResumesPersistedSessionAndCompaction(t *testing.T) {
	originalNow := promptNow
	now := time.Date(2026, time.October, 22, 12, 0, 0, 0, time.UTC)
	promptNow = func() time.Time { return now }
	t.Cleanup(func() { promptNow = originalNow })
	config := Config{ConfigDir: t.TempDir(), Model: ModelConfig{Provider: "fake"}, Instruction: "Answer directly."}
	makeRuntime := func(model *interruptTestModel) *Runtime {
		r := NewRuntimeWithDeps(config, &testModelResolver{model: model}, NewMemoryManager(""), &ToolSet{tools: map[string]langtools.Tool{}}, NewSkillIndex())
		return r
	}
	r := makeRuntime(&interruptTestModel{generate: func(context.Context, []llms.MessageContent) (*llms.ContentResponse, error) {
		return contentResponse("I will check the blue shipment."), nil
	}})
	if _, err := r.Run(context.Background(), RunRequest{Input: "The shipment is blue; check it later."}); err != nil {
		t.Fatal(err)
	}
	sessionID := r.contextManager.GetSessionID()
	if err := r.Close(); err != nil {
		t.Fatal(err)
	}
	// A persisted schedule can be the first run after restarting on a new day.
	now = now.Add(24 * time.Hour)

	calls := 0
	r = makeRuntime(&interruptTestModel{generate: func(_ context.Context, input []llms.MessageContent) (*llms.ContentResponse, error) {
		calls++
		if !runtimeModelCallContains(input, "shipment is blue") {
			t.Error("scheduled execution lost original conversation")
		}
		if !runtimeModelCallContains(input, "controller_time: 2026-10-23") {
			t.Error("resumed conversation did not receive the current date")
		}
		return contentResponse("Checked the blue shipment."), nil
	}})
	defer r.Close()
	req := RunRequest{Input: "Continue the scheduled shipment check.", WaitForIdle: true, ResumeSessionID: sessionID}
	if _, err := r.Run(context.Background(), req); err != nil {
		t.Fatal(err)
	}
	if got := r.contextManager.GetSessionID(); got != sessionID {
		t.Fatalf("restarted run changed session: %s", got)
	}
	child, err := contextmanager.NewContextManagerRevisionFromMessageList(r.contextManager, r.contextManager.CloneMessageList())
	if err != nil {
		t.Fatal(err)
	}
	if err := r.contextManager.Activate(child); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Run(context.Background(), req); err != nil {
		t.Fatal(err)
	}
	if got := r.contextManager.GetSessionID(); got != child.GetSessionID() {
		t.Fatal("scheduled run reverted compaction")
	}

	fresh, err := contextmanager.NewContextManagerCandidate(r.contextManager.GetSessionFolder(), "new conversation")
	if err != nil {
		t.Fatal(err)
	}
	if err := r.contextManager.Activate(fresh); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Run(context.Background(), req); err == nil || !strings.Contains(err.Error(), "session was cleared or replaced") {
		t.Fatalf("cleared history error=%v", err)
	}
	if calls != 2 {
		t.Fatalf("wrong-session task reached model: %d calls", calls)
	}
}

func TestScheduleRuntimeWaitsWithoutPreemptingActiveRun(t *testing.T) {
	r := &Runtime{}
	unlock, err := r.lockRun(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	active, stop := context.WithCancelCause(context.Background())
	defer stop(nil)
	r.activeCancel = stop
	hookCalled := false
	r.RegisterPreemptHook(func() { hookCalled = true })
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	_, err = r.Run(ctx, RunRequest{Input: "scheduled", WaitForIdle: true})
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("error=%v", err)
	}
	if active.Err() != nil || hookCalled {
		t.Fatal("waiting schedule interrupted active work or playback")
	}
}
