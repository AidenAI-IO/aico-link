package agent

import (
	"fmt"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"aico-agent/internal/agent/contextmanager"
	"aico-agent/internal/agent/messages"
	"aico-agent/internal/agenttask"
	"aico-agent/internal/useragent"
)

type workerDeliveryStore struct {
	inbox *useragent.Inbox[agenttask.Task]
}

func WorkerEventID(task agenttask.Task) string {
	id := fmt.Sprintf("worker:%s:%d:%s:%s", task.ID, task.GoalRevision, task.Status, task.UpdatedAt.UTC().Format(time.RFC3339Nano))
	if task.PendingUserAction != nil {
		id += ":" + task.PendingUserAction.ConfirmationToken
	}
	return id
}

func WorkerNoticeMetadata(task agenttask.Task) []messages.NoticeEvent {
	class, token := string(useragent.UserNotice), ""
	if task.PendingUserAction != nil {
		class = string(useragent.UserConfirm)
		token = task.PendingUserAction.ConfirmationToken
	}
	return []messages.NoticeEvent{{EventID: WorkerEventID(task), DeliveryClass: class, TaskID: task.ID, GoalRevision: task.GoalRevision, ConfirmationToken: token}}
}

func (s workerDeliveryStore) Prepare(task agenttask.Task) error {
	class, kind := useragent.UserNotice, "task."+string(task.Status)
	token := ""
	if !isWorkerTerminal(task.Status) && task.PendingUserAction == nil {
		class = useragent.AgentNotice
	}
	if task.PendingUserAction != nil {
		class = useragent.UserConfirm
		kind = "task.user_action"
		token = task.PendingUserAction.ConfirmationToken
		if token == "" {
			token = WorkerEventID(task)
		}
	}
	return s.inbox.Replace(useragent.DomainEvent[agenttask.Task]{ID: WorkerEventID(task), OccurredAt: task.UpdatedAt, Source: "worker", Type: kind, Class: class, Payload: task, ConfirmationToken: token, GoalRevision: task.GoalRevision}, func(event useragent.DomainEvent[agenttask.Task]) bool {
		return event.Payload.ID == task.ID && event.ID != WorkerEventID(task)
	})
}

func (s workerDeliveryStore) Complete(task agenttask.Task) error {
	id := WorkerEventID(task)
	if err := s.inbox.CommitContext(id); err != nil {
		return err
	}
	// The manager calls this only after the channel-specific completion rule:
	// context append for text, response + playback drain for audio.
	return s.inbox.Complete(id, false, false)
}

func (s workerDeliveryStore) Suppress(taskID string) error {
	for _, event := range s.inbox.Pending() {
		if event.Payload.ID == taskID {
			if err := s.inbox.Dismiss(event.ID); err != nil {
				return err
			}
		}
	}
	return s.inbox.Sync()
}

func (r *Runtime) ConfigureWorkerDelivery(tasks *agenttask.Manager) error {
	inbox, err := useragent.OpenInbox[agenttask.Task](filepath.Join(r.ConfigSnapshot().ConfigDir, "sessions", "user", "inbox.json"))
	if err != nil {
		return err
	}
	store := workerDeliveryStore{inbox: inbox}
	r.userInbox = inbox
	var recovered []agenttask.Task
	latest := make(map[string]useragent.DomainEvent[agenttask.Task])
	for _, event := range inbox.Pending() {
		previous, ok := latest[event.Payload.ID]
		if !ok || event.OccurredAt.After(previous.OccurredAt) {
			latest[event.Payload.ID] = event
		}
	}
	for _, event := range latest {
		task := workerEventTask(event)
		if !isWorkerTerminal(task.Status) {
			// Execution state is volatile. Retain the obligation to report the
			// loss, but never resume external actions using a recovered token.
			task.PendingUserAction = nil
			task.Status = agenttask.StatusFailed
			task.Error = "The Agent restarted while this task was unfinished. Its execution was interrupted; inspect the device before retrying."
			task.UpdatedAt = time.Now().UTC()
			task.CompletedAt = &task.UpdatedAt
			if err := store.Prepare(task); err != nil {
				return err
			}
		}
		recovered = append(recovered, task)
	}
	tasks.SetDeliveryStore(store, recovered)
	return nil
}

// AppendWorkerReport is idempotent across engine replacement and process
// recovery. The ledger checkpoint follows the synced transcript append.
func (r *Runtime) AppendWorkerReport(manager *contextmanager.ContextManager, ids []string, content string) error {
	seen := make(map[string]bool)
	for _, message := range manager.CloneMessageList() {
		for _, id := range message.EventIDs {
			seen[id] = true
		}
		if message.EventID != "" {
			seen[message.EventID] = true
		}
	}
	if r.userInbox != nil {
		for _, event := range r.userInbox.Pending() {
			if event.ContextCommitted {
				seen[event.ID] = true
			}
		}
	}
	var missing []string
	for _, id := range ids {
		if !seen[id] {
			missing = append(missing, id)
		}
	}
	if len(missing) > 0 {
		var notices []messages.NoticeEvent
		if r.userInbox != nil {
			for _, event := range r.userInbox.Pending() {
				for _, id := range missing {
					if event.ID == id {
						notices = append(notices, WorkerNoticeMetadata(workerEventTask(event))...)
					}
				}
			}
		}
		if err := manager.AppendMessage(messages.Message{Role: messages.MessageRoleNotice, Content: content, EventIDs: missing, Notices: notices}); err != nil {
			return err
		}
	}
	if r.userInbox != nil {
		for _, id := range ids {
			if err := r.userInbox.CommitContext(id); err != nil {
				return err
			}
		}
	}
	return nil
}

func isWorkerTerminal(status agenttask.Status) bool {
	return status == agenttask.StatusCompleted || status == agenttask.StatusFailed || status == agenttask.StatusCancelled
}

func workerEventTask(event useragent.DomainEvent[agenttask.Task]) agenttask.Task {
	task := event.Payload
	task.GoalRevision = event.GoalRevision
	if task.GoalRevision == 0 {
		// Version-1 inboxes encoded the revision in the stable event ID only.
		parts := strings.SplitN(event.ID, ":", 4)
		if len(parts) == 4 && parts[0] == "worker" && parts[1] == task.ID {
			task.GoalRevision, _ = strconv.ParseUint(parts[2], 10, 64)
		}
	}
	return task
}
