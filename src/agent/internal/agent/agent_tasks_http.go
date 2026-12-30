package agent

import (
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"sync"

	"aico-agent/internal/agenttask"
)

// AgentTaskController is the background task manager as seen by the HTTP API.
type AgentTaskController interface {
	Active() []agenttask.Task
	CancelAll() []agenttask.Task
	CancelUnfinished(taskID string) (agenttask.Task, error)
	Query(taskID string) (agenttask.Task, bool)
	Timeline(taskID string) (agenttask.Timeline, bool)
	Cancel(taskID string) (agenttask.Task, bool, error)
	Reorder(taskIDs []string) error
	Takeovers() []agenttask.Task
	ResolveTakeover(taskID, optionID string, build func(agenttask.Kind, string) agenttask.Request) (*agenttask.Task, error)
}

type agentTaskRegistry struct {
	historyMutation sync.Mutex
	mu              sync.RWMutex
	controller      AgentTaskController
	replaced        chan struct{} // Closed when the controller is replaced.
}

// SetAgentTasks installs the background task manager, or removes it with nil.
func (s *Server) SetAgentTasks(controller AgentTaskController) {
	s.agentTasks.mu.Lock()
	if s.agentTasks.replaced != nil {
		close(s.agentTasks.replaced)
		s.agentTasks.replaced = nil
	}
	s.agentTasks.controller = controller
	var replaced chan struct{}
	if controller != nil {
		replaced = make(chan struct{})
		s.agentTasks.replaced = replaced
	}
	s.agentTasks.mu.Unlock()
	if controller != nil {
		s.followTakeovers(controller, replaced)
		s.followResultCards(controller, replaced)
	}
}

func (s *Server) agentTaskController() AgentTaskController {
	s.agentTasks.mu.RLock()
	defer s.agentTasks.mu.RUnlock()
	return s.agentTasks.controller
}

type agentTaskListResponse struct {
	Enabled    bool             `json:"enabled"`
	Tasks      []agenttask.Task `json:"tasks"`
	HasHistory *bool            `json:"has_history,omitempty"`
	// Takeovers are finished tasks waiting for the user to act or decide.
	Takeovers []agenttask.Task `json:"takeovers,omitempty"`
}

type agentTaskDetailResponse struct {
	Task     agenttask.Task     `json:"task"`
	Timeline agenttask.Timeline `json:"timeline"`
}

type takeoverResponse struct {
	// Task continues the work; absent when the user declined.
	Task *agenttask.Task `json:"task,omitempty"`
}

func approvalOptions(locale string) []agenttask.TakeoverOption {
	return []agenttask.TakeoverOption{
		{ID: agenttask.TakeoverApprove, Label: liveActivityCopy{"批准", "Approve"}.in(locale)},
		{ID: agenttask.TakeoverReject, Label: liveActivityCopy{"取消", "Cancel"}.in(locale)},
	}
}

// takeoverViews adds the approval buttons in the Agent language, so clients
// render options the same way for every decision and hold no copy.
func (s *Server) takeoverViews(tasks []agenttask.Task) []agenttask.Task {
	var locale string
	if s.runtime != nil {
		locale = liveActivityLocale(s.runtime.ConfigSnapshot().LocaleOrDefault())
	}
	for i, task := range tasks {
		if task.Takeover.Type != agenttask.TakeoverApproval {
			continue
		}
		view := *task.Takeover
		view.Options = approvalOptions(locale)
		tasks[i].Takeover = &view
	}
	return tasks
}

// handleAgentTasks serves the background task queue:
//
//	GET  /api/agent-tasks                 unfinished tasks in execution order
//	PUT  /api/agent-tasks/order           {"task_ids": [...]} reorders queued tasks
//	GET  /api/agent-tasks/{id}            one task with its recent timeline
//	DELETE /api/agent-tasks/{id}          cancels queued or running work
//	POST /api/agent-tasks/{id}/takeover   {"option_id": "..."} answers a takeover
func (s *Server) handleAgentTasks(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	s.agentTasks.mu.RLock()
	tasks, replaced := s.agentTasks.controller, s.agentTasks.replaced
	s.agentTasks.mu.RUnlock()
	rest := strings.Trim(strings.TrimPrefix(r.URL.Path, "/api/agent-tasks"), "/")
	switch {
	case rest == "":
		if r.Method != http.MethodGet {
			w.Header().Set("Allow", http.MethodGet)
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
			return
		}
		response := agentTaskListResponse{Enabled: tasks != nil, Tasks: []agenttask.Task{}}
		if tasks != nil {
			response.Tasks = append(response.Tasks, tasks.Active()...)
			response.Takeovers = s.takeoverViews(tasks.Takeovers())
		}
		response.HasHistory = s.episodeStore.taskHistoryAvailability(taskHistoryActiveIDs(response.Tasks))
		writeJSON(w, response)
	case rest == "order":
		if r.Method != http.MethodPut {
			w.Header().Set("Allow", http.MethodPut)
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
			return
		}
		if tasks == nil {
			http.Error(w, "Background agent is not running", http.StatusServiceUnavailable)
			return
		}
		var request struct {
			TaskIDs []string `json:"task_ids"`
		}
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&request); err != nil {
			http.Error(w, "Invalid request", http.StatusBadRequest)
			return
		}
		if err := tasks.Reorder(request.TaskIDs); err != nil {
			status := http.StatusInternalServerError
			if errors.Is(err, agenttask.ErrStaleOrder) {
				status = http.StatusConflict
			}
			http.Error(w, err.Error(), status)
			return
		}
		writeJSON(w, agentTaskListResponse{Enabled: true, Tasks: tasks.Active()})
	case strings.HasSuffix(rest, "/takeover"):
		if r.Method != http.MethodPost {
			w.Header().Set("Allow", http.MethodPost)
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
			return
		}
		if tasks == nil {
			http.Error(w, "Background agent is not running", http.StatusServiceUnavailable)
			return
		}
		var request struct {
			OptionID string `json:"option_id"`
		}
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<10)).Decode(&request); err != nil {
			http.Error(w, "Invalid request", http.StatusBadRequest)
			return
		}
		taskID := strings.TrimSuffix(rest, "/takeover")
		store := s.rawConversation()
		store.mu.Lock()
		sessionID := store.sessionID
		store.mu.Unlock()
		// ResolveTakeover withdraws the durable request, including on decline.
		pending := s.takeoverViews(tasks.Takeovers())
		next, err := tasks.ResolveTakeover(taskID, request.OptionID, s.runtime.TaskRequest)
		switch {
		case errors.Is(err, agenttask.ErrTakeoverSettled):
			http.Error(w, err.Error(), http.StatusConflict)
		case errors.Is(err, agenttask.ErrTakeoverOption):
			http.Error(w, err.Error(), http.StatusBadRequest)
		case err != nil:
			http.Error(w, err.Error(), http.StatusServiceUnavailable)
		default:
			s.agentTasks.mu.RLock()
			if s.agentTasks.replaced == replaced {
				for _, task := range pending {
					if task.ID == taskID {
						store.answerTakeover(sessionID, task, request.OptionID)
						break
					}
				}
			}
			s.agentTasks.mu.RUnlock()
			writeJSON(w, takeoverResponse{Task: next})
		}
	case !strings.Contains(rest, "/"):
		if tasks == nil {
			http.NotFound(w, r)
			return
		}
		switch r.Method {
		case http.MethodGet:
			task, ok := tasks.Query(rest)
			if !ok || task.Silent {
				http.NotFound(w, r)
				return
			}
			timeline, _ := tasks.Timeline(rest)
			writeJSON(w, agentTaskDetailResponse{Task: task, Timeline: timeline})
		case http.MethodDelete:
			if existing, ok := tasks.Query(rest); !ok || existing.Silent {
				http.NotFound(w, r)
				return
			}
			task, _, err := tasks.Cancel(rest)
			if err != nil {
				http.NotFound(w, r)
				return
			}
			writeJSON(w, task)
		default:
			w.Header().Set("Allow", "GET, DELETE")
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		}
	default:
		http.NotFound(w, r)
	}
}

// TaskTimelineStep converts a backend run event into a task timeline step.
// Tool steps share the tool call ID so a result replaces its call. Output of
// tools that read private phone data is never copied into the timeline, even
// when the call failed.
func TaskTimelineStep(event RunEvent) (agenttask.Step, bool) {
	step := agenttask.Step{At: event.Timestamp, ID: event.ToolCallID}
	switch event.Type {
	case runEventToolCall:
		step.Kind, step.Title, step.Status = "tool", event.ToolName, "running"
		step.Detail = event.ToolInput
	case "tool_result":
		step.Kind, step.Title, step.Status = "tool", event.ToolName, "done"
		step.Detail = event.Content
		if event.IsError || event.ToolError != nil {
			step.Status, step.IsError = "failed", true
			if event.ToolError != nil && event.ToolError.Message != "" {
				step.Detail = event.ToolError.Message
			}
		}
	case "assistant_output":
		if strings.TrimSpace(event.Content) == "" {
			return agenttask.Step{}, false
		}
		step.ID, step.Kind, step.Title, step.Detail = "", "message", "Agent", event.Content
	default:
		return agenttask.Step{}, false
	}
	// A failed result still shows as failed through Status and IsError; its
	// text can carry the same private data as a successful one.
	if step.Kind == "tool" && step.Status != "running" && PrivateToolOutput(event.ToolName) {
		step.Detail = ""
	}
	return step, true
}

// PrivateToolOutput reports whether a tool's output holds private phone data
// (clipboard, calendar, contacts, notifications) that observers such as task
// timelines and cancelled-run summaries must not copy.
func PrivateToolOutput(toolName string) bool {
	return toolResultIsSensitive(toolName)
}

// BackgroundTaskActivity reports a background agent task's progress on the
// phone's Live Activity, as a chat run's progress is. The task ID is the
// Live Activity request ID, so the steps (checking the screen, tapping,
// opening an app) use the same wording as a chat run. It is nil when the
// Live Activity is disabled.
type BackgroundTaskActivity struct {
	server *Server
}

// BackgroundTaskActivity returns the reporter for background tasks, or nil
// when the Live Activity is disabled.
func (s *Server) BackgroundTaskActivity() *BackgroundTaskActivity {
	if s == nil || s.liveActivity == nil {
		return nil
	}
	return &BackgroundTaskActivity{server: s}
}

// Observe follows the task manager's lifecycle. A task can run the agent
// several times after a goal update, so the Live Activity starts on the
// first "running" and settles only on "terminal".
func (a *BackgroundTaskActivity) Observe(task agenttask.Task, phase string) {
	if a == nil || task.ID == "" || task.Silent || task.Kind == agenttask.KindRecap {
		return
	}
	live := a.server.liveActivity
	switch phase {
	case "cancelling":
		live.MarkTaskCanceling(task.ID)
	case "running":
		if state := live.Snapshot(task.ID); state != nil && state.EndedAt == nil {
			return
		}
		live.StartTask(task.ID, task.Prompt, a.server.liveActivityPhoneID(ChatRequest{}))
	case "terminal":
		switch task.Status {
		case agenttask.StatusCompleted:
			live.CompleteTask(task.ID, task.Result)
		case agenttask.StatusCancelled:
			live.CancelTask(task.ID)
		case agenttask.StatusFailed:
			live.FailTask(task.ID)
		}
	}
}

// Event advances the current step from one of the task's run events.
func (a *BackgroundTaskActivity) Event(taskID string, event RunEvent) {
	if a == nil || taskID == "" {
		return
	}
	a.server.liveActivity.UpdateFromRunEvent(taskID, event)
}
