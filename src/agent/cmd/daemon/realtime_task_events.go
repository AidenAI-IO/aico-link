package main

import (
	"encoding/json"

	"aico-agent/internal/agenttask"
	"aico-agent/internal/eventqueue"
	"aico-agent/internal/logging"
)

// realtimeTaskEvents owns only the current delivery attempts. The queue owns
// all pending outcomes and retains them across provider and process restarts.
type realtimeTaskEvents struct {
	queue  *eventqueue.Queue
	acking map[string]struct{}
}

func (e *realtimeTaskEvents) pending() (out []agenttask.Task, sequence uint64) {
	if e.queue == nil {
		return nil, 0
	}
	for _, record := range e.queue.ListPending() {
		if _, settling := e.acking[record.ID]; settling {
			continue
		}
		if record.Kind != agenttask.EventFinished || record.Version != 1 {
			continue
		}
		var payload agenttask.FinishedEvent
		if err := json.Unmarshal(record.Payload, &payload); err != nil || record.ID != agenttask.FinishedEventID(payload.Task.ID) {
			continue
		}
		payload.Task.GoalRevision = payload.Revision
		out = append(out, payload.Task)
		sequence = max(sequence, record.Sequence)
	}
	return out, sequence
}

func (e *realtimeTaskEvents) settle(updates []agenttask.Task) {
	if e.queue == nil {
		return
	}
	for _, task := range updates {
		if task.PendingUserAction == nil {
			if e.acking == nil {
				e.acking = make(map[string]struct{})
			}
			e.acking[agenttask.FinishedEventID(task.ID)] = struct{}{}
		}
	}
	e.flushAcks()
}

func (e *realtimeTaskEvents) flushAcks() {
	for id := range e.acking {
		if err := e.queue.Ack(id); err != nil {
			logging.Warnf("agent", "realtime", "Persist acknowledgement for %s: %v", id, err)
			continue
		}
		delete(e.acking, id)
	}
}

func (e *realtimeTaskEvents) resolve(updates []agenttask.Task) []agenttask.Task {
	live, _ := e.pending()
	ids := make(map[string]bool, len(live))
	for _, task := range live {
		ids[task.ID] = true
	}
	out := updates[:0]
	for _, task := range updates {
		if task.PendingUserAction != nil || ids[task.ID] {
			out = append(out, task)
		}
	}
	return out
}
