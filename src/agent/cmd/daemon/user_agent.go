package main

import (
	"context"
	"encoding/json"
	"strings"
	"time"

	"aico-agent/internal/agent"
	"aico-agent/internal/agent/realtimevoice"
	"aico-agent/internal/agenttask"
	"aico-agent/internal/logging"
	langtools "github.com/tmc/langchaingo/tools"
)

// Classic uses the provider-neutral schemas and executor already exposed by
// Realtime. Neither foreground engine can acquire unrestricted device tools.
type userAgentTool struct {
	definition realtimevoice.Tool
	executor   realtimeVoiceToolExecutor
	runtime    *agent.Runtime
}

func (t userAgentTool) Name() string        { return t.definition.Name }
func (t userAgentTool) Description() string { return t.definition.Description }
func (t userAgentTool) ArgsSchema() map[string]any {
	var schema map[string]any
	_ = json.Unmarshal(t.definition.Parameters, &schema)
	return schema
}
func (t userAgentTool) Call(ctx context.Context, input string) (string, error) {
	if t.Name() == realtimeEndConversationTool {
		t.runtime.EndUserInteraction()
	}
	return t.executor.call(ctx, t.Name(), input), nil
}

func configureClassicUserAgent(runtime *agent.Runtime, cfg agent.Config, tasks *agenttask.Manager) {
	executor := newRealtimeVoiceToolExecutor(runtime, tasks)
	definitions := realtimeVoiceToolDefinitions(cfg, runtime)
	tools := make([]langtools.Tool, 0, len(definitions))
	for _, definition := range definitions {
		tools = append(tools, userAgentTool{definition: definition, executor: executor, runtime: runtime})
	}
	// Realtime language guidance is provider-independent. The foreground must
	// describe acceptance honestly and await Worker results before claiming done.
	prompt := strings.Join([]string{agent.DefaultRealtimeVoiceInstructions, cfg.Prompt, agent.RealtimeResponseLanguageGuidance(cfg.LocaleOrDefault())}, "\n\n")
	runtime.ConfigureUserAgent(tools, prompt)
}

func hasPendingUserAgentReports(tasks *agenttask.Manager) bool {
	if tasks == nil {
		return false
	}
	return tasks.HasPendingReports()
}

func classicTaskWakeNotifications(runtime *agent.Runtime) <-chan struct{} {
	if runtime == nil || !runtime.UnifiedUserAgent() {
		return nil
	}
	return runtime.WorkerTasks().WakeNotifications()
}

// Text-only Classic sessions have no voice loop to consume results. Commit
// notices at the idle runtime boundary; audio sessions retain playback-based
// acknowledgement in their existing media loop.
func (c *inputLifecycle) runClassicTextReports(ctx context.Context) {
	retryAfter := make(map[string]time.Time)
	retryDelay := make(map[string]time.Duration)
	ticker := time.NewTicker(500 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		if !c.mu.TryLock() {
			continue
		}
		if c.cfg.InputModeOrDefault() == "realtime" || c.server.RealtimeVoiceStatus().State != "idle" {
			c.mu.Unlock()
			continue
		}
		if c.runtime.LastUserInteractionAudio() && !c.classicVoiceGated(c.cfg) {
			c.mu.Unlock()
			continue
		}
		pending := append(c.tasks.DrainTerminalTasks(), c.tasks.DrainUserActionTasks()...)
		batch := c.tasks.BeginTaskUpdateDelivery(pending)
		for _, task := range batch {
			if time.Now().Before(retryAfter[task.ID]) {
				restoreRealtimeTaskUpdates(c.tasks, []agenttask.Task{task})
				continue
			}
			commitCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
			committed, err := c.runtime.AppendUserTaskNotice(commitCtx, c.tasks, task, formatRealtimeTaskUpdates([]agenttask.Task{task}, nil), func() {
				content := task.Result
				if task.Error != "" {
					content = task.Error
				}
				if task.PendingUserAction != nil {
					content = task.PendingUserAction.Reason + "\n" + task.PendingUserAction.Details
				}
				c.server.BroadcastMessage(agent.Message{Type: "notice", RequestID: agent.WorkerEventID(task), Content: content, Status: string(task.Status), Source: "worker", Timestamp: time.Now(), Notices: agent.WorkerNoticeMetadata(task)})
			})
			cancel()
			if err != nil {
				delay := retryDelay[task.ID] * 2
				if delay < time.Second {
					delay = time.Second
				}
				if delay > 30*time.Second {
					delay = 30 * time.Second
				}
				retryDelay[task.ID] = delay
				retryAfter[task.ID] = time.Now().Add(delay)
				logging.Warnf("agent", "user_agent", "Worker report context commit failed: task_id=%s retry_in=%s error=%v", task.ID, delay, err)
				restoreRealtimeTaskUpdates(c.tasks, []agenttask.Task{task})
				continue
			}
			delete(retryAfter, task.ID)
			delete(retryDelay, task.ID)

			if !committed {
				continue
			}
			c.tasks.CompleteTaskUpdateDelivery([]agenttask.Task{task})
		}
		c.mu.Unlock()
	}
}
