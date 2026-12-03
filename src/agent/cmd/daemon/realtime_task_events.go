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
	tasks  *agenttask.Manager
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
		if record.Version != 1 {
			continue
		}
		switch record.Kind {
		case agenttask.EventFinished:
			var payload agenttask.FinishedEvent
			if err := json.Unmarshal(record.Payload, &payload); err != nil || record.ID != agenttask.FinishedEventID(payload.Task.ID) {
				continue
			}
			payload.Task.GoalRevision = payload.Revision
			out = append(out, payload.Task)
		case agenttask.EventUserAction:
			var payload agenttask.UserActionEvent
			if err := json.Unmarshal(record.Payload, &payload); err != nil || payload.Task.PendingUserAction == nil || payload.Task.PendingUserAction.ID != record.ID {
				continue
			}
			switch e.tasks.ActionDelivery(payload.Task.ID, record.ID) {
			case agenttask.ActionObsolete:
				if err := e.queue.Withdraw(record.ID); err != nil {
					logging.Warnf("agent", "realtime", "Withdraw obsolete action %s: %v", record.ID, err)
				}
				continue
			case agenttask.ActionConfirmed:
				if err := e.queue.Ack(record.ID); err != nil {
					logging.Warnf("agent", "realtime", "Acknowledge confirmed action %s: %v", record.ID, err)
				}
				continue
			case agenttask.ActionAwaitingUser:
				continue
			}
			payload.Task.GoalRevision = payload.Revision
			out = append(out, payload.Task)
		default:
			continue
		}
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

func (e *realtimeTaskEvents) prompted(updates []agenttask.Task) {
	if e.queue == nil {
		return
	}
	for _, task := range updates {
		if action := task.PendingUserAction; action != nil {
			if err := e.tasks.MarkActionPrompted(task.ID, action.ID); err != nil {
				logging.Warnf("agent", "realtime", "Persist delivered action prompt %s: %v", action.ID, err)
			}
		}
	}
}

func deliveryEventID(task agenttask.Task) string {
	if action := task.PendingUserAction; action != nil {
		return action.ID
	}
	return agenttask.FinishedEventID(task.ID)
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
		ids[deliveryEventID(task)] = true
	}
	out := updates[:0]
	for _, task := range updates {
		if ids[deliveryEventID(task)] {
			out = append(out, task)
		}
	}
	return out
}
