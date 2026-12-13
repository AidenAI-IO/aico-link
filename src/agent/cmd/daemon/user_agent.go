package main

import (
	"context"
	"encoding/json"
	"time"

	"aico-agent/internal/agent"
	"aico-agent/internal/agent/realtimevoice"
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
// lifecycle serializes mode replacement with this local text projection.
func (c *inputLifecycle) runClassicTextReports(ctx context.Context) {
	ticker := time.NewTicker(500 * time.Millisecond)
	defer ticker.Stop()
	var reportedTurns uint64
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		if !c.mu.TryLock() {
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
		if voice.State == "idle" && !busy && reportedTurns == turns {
			c.classicStandby.poll(delivery, c.runtime.SendTaskNotification)
			c.mu.Unlock()
			continue
		}
		c.classicStandby.finish(delivery)
		if busy || voice.State == "connecting" {
			c.mu.Unlock()
			continue
		}
		reportedTurns = turns
		delivery.reconcile()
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
