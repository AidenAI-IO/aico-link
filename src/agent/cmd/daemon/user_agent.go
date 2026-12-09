package main

import (
	"context"
	"time"

	"aico-agent/internal/agent"
	"aico-agent/internal/agenttask"
	"aico-agent/internal/logging"
)

// Classic consumes the same persisted task events as Realtime. The input
// lifecycle serializes mode replacement with this local text projection.
func (c *inputLifecycle) runClassicTextReports(ctx context.Context) {
	ticker := time.NewTicker(500 * time.Millisecond)
	defer ticker.Stop()
	var delivery *realtimeTaskEvents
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
		if c.tasks == nil || c.cfg.InputModeOrDefault() == "realtime" || c.server.RealtimeVoiceStatus().State != "idle" {
			c.mu.Unlock()
			continue
		}
		// History clear and a failed handoff reset reattach the same manager
		// to a reopened queue, so the reader follows the queue too.
		if delivery == nil || delivery.tasks != c.tasks || delivery.queue != c.tasks.DeliveryQueue() {
			delivery = followDeliveryQueue(delivery, c.tasks)
		}
		delivery.reconcile()
		for _, task := range delivery.pending() {
			commitCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
			committed, err := c.runtime.AppendUserTaskNotice(commitCtx, c.tasks, task, formatRealtimeTaskUpdates([]agenttask.Task{task}, nil), func() {
				content := task.Result
				if task.Error != "" {
					content = task.Error
				}
				if task.PendingUserAction != nil {
					content = task.PendingUserAction.Reason + "\n" + task.PendingUserAction.Details
				}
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
