package main

import (
	"context"
	"sync"
	"time"

	"aico-agent/internal/agent/realtimevoice"
	"aico-agent/internal/agenttask"
)

// Explicit provider operations refer only to work from this connection.
// Never ask the helper to infer a target or expose other Workers to a query.
func (d *realtimeDelegations) replyToQuery(ctx context.Context, request *realtimevoice.Delegation) error {
	statuses := make(map[string]string)
	for _, id := range request.TargetIDs {
		statuses[id] = "unknown"
	}
	for id := range d.seen {
		if _, requested := statuses[id]; len(request.TargetIDs) != 0 && !requested {
			continue
		}
		statuses[id] = "closed"
		if status := d.terminal[id]; status != "" {
			statuses[id] = string(status)
		}
	}
	for _, p := range d.pending {
		id := p.Delegation.ID
		if _, requested := statuses[id]; requested && !d.closed[id] {
			statuses[id] = "pending"
		}
	}
	// A pending handoff can outlive the manager's terminal task history.
	waiting := make(map[string]string)
	for _, task := range d.executor.tasks.Takeovers() {
		waiting[task.ID] = task.Takeover.Instruction
	}
	for taskID, id := range d.byTask {
		if _, requested := statuses[id]; len(request.TargetIDs) != 0 && !requested {
			continue
		}
		if question := waiting[taskID]; question != "" {
			statuses[id] = "waiting_for_user: " + limitRealtimeTaskField(question, 500)
			continue
		}
		if task, ok := d.executor.tasks.Query(taskID); ok {
			statuses[id] = string(task.Status)
			if task.Status == agenttask.StatusRunning && task.Progress != "" {
				statuses[id] += ": " + limitRealtimeTaskField(task.Progress, 500)
			}
		}
	}
	// The query is complete even if the work it describes is still running.
	_, err := d.session.SendCommentary(ctx, realtimeToolJSON(statuses), "completed", request.ID)
	return err
}

type delegationStop struct {
	id       string
	outcomes map[string]string
}

func (d *realtimeDelegations) replyToStop(ctx context.Context, stop delegationStop) error {
	status := "completed"
	for _, outcome := range stop.outcomes {
		if outcome != string(agenttask.StatusCancelled) {
			status = "failed"
			break
		}
	}
	_, err := d.session.SendCommentary(ctx, realtimeToolJSON(stop.outcomes), status, stop.id)
	return err
}

// Withdraw a correction before its helper can dispatch it. Follow only
// pending corrections. Once applied, the new ID already owns the Worker.
func (d *realtimeDelegations) withdrawPending(id string) string {
	for i := len(d.pending) - 1; i >= 0; i-- {
		p := &d.pending[i]
		if p.Kind != realtimevoice.EventDelegationCreated || p.Delegation.ID != id {
			continue
		}
		d.closed[id] = true
		d.terminal[id] = agenttask.StatusCancelled
		if p.cancel != nil {
			p.cancel()
		}
		id = p.Delegation.TargetID
	}
	return id
}

func (d *realtimeDelegations) stopTargets(ctx context.Context, wg *sync.WaitGroup, request *realtimevoice.Delegation) error {
	stop := delegationStop{id: request.ID, outcomes: make(map[string]string)}
	wait := make(map[string]string)
	// Several targets may refer to the same Worker through pending updates.
	owners := make(map[string]string)
	tasks := d.executor.tasks
	for _, target := range request.TargetIDs {
		if target == "" {
			stop.outcomes[target] = "missing target"
			continue
		}
		id := d.withdrawPending(target)
		if owner, ok := owners[id]; ok {
			stop.outcomes[target] = stop.outcomes[owner]
			if taskID := wait[owner]; taskID != "" {
				wait[target] = taskID
			}
			continue
		}
		owners[id] = target
		taskID := d.boundTaskID(id)
		switch {
		case id == "":
			stop.outcomes[target] = string(agenttask.StatusCancelled)
		case taskID == "":
			stop.outcomes[target] = "no active task"
		case d.waitingTakeover(id):
			if _, err := tasks.ApplyDelegation(nil, "", nil, taskID); err != nil {
				stop.outcomes[target] = "could not dismiss handoff"
				continue
			}
			delete(d.byTask, taskID)
			d.closed[id] = true
			d.terminal[id] = agenttask.StatusCancelled
			stop.outcomes[target] = string(agenttask.StatusCancelled)
		default:
			// Do not retract a result if the task finished before the stop.
			task, err := tasks.CancelUnfinished(taskID)
			if err != nil {
				stop.outcomes[target] = "not stopped"
				continue
			}
			d.closed[id] = true
			stop.outcomes[target] = string(task.Status)
			// Even queued work can await a retry of the terminal queue write.
			if task.Status != agenttask.StatusCancelled {
				wait[target] = taskID
			}
		}
	}
	if len(wait) == 0 {
		return d.replyToStop(ctx, stop)
	}
	// Running Workers stop cooperatively. Wait off the audio loop under one
	// deadline for the batch. A timeout leaves the stop unconfirmed.
	wg.Go(func() {
		waitCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
		defer cancel()
		for target, taskID := range wait {
			if task, err := tasks.Wait(waitCtx, taskID); err == nil {
				stop.outcomes[target] = string(task.Status)
			}
		}
		select {
		case d.stopResults <- stop:
		case <-ctx.Done():
		}
	})
	return nil
}
