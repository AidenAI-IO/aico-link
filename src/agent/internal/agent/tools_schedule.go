package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"aico-agent/internal/agent/contextmanager"
	"aico-agent/internal/agenttask"
	"aico-agent/internal/mcu"
	"aico-agent/internal/routines"
)

// StartRoutines starts scheduling immediately for runtimes whose dependencies
// are already installed. The daemon prepares the tool before starting inputs.
func (r *Runtime) StartRoutines() error {
	start, err := r.PrepareRoutines()
	if start != nil {
		start()
	}
	return err
}

// PrepareRoutines installs the schedule tool before the daemon accepts requests.
// Call the returned start function once the event queue is attached. A second
// preparation does not start another MCU consumer.
func (r *Runtime) PrepareRoutines() (func(), error) {
	if r.routines != nil {
		return nil, nil
	}
	cfg := r.ConfigSnapshot()
	if cfg.ConfigDir == "" || r.tools == nil {
		return nil, errors.New("routines require a configured runtime directory and tools")
	}
	m, err := routines.Open(filepath.Join(cfg.ConfigDir, "routines", "state.json"),
		mcu.Client{Socket: strings.TrimSpace(os.Getenv("AICO_MCU_SERVICE_SOCKET"))},
		r.runRoutine)
	if err != nil {
		return nil, err
	}
	r.routines = m
	r.tools.tools["schedule"] = &ScheduleTool{manager: m, runtime: r, now: time.Now}
	return m.Start, nil
}

// scheduledTaskPromptPattern matches the start of scheduledTaskPrompt. Stored
// conversations keep that message, so the pattern must still match the old
// wording after a change.
var scheduledTaskPromptPattern = regexp.MustCompile(`^\s*Scheduled task \S+ is due \(scheduled for \d{4}-\d{2}-\d{2}T[^)]+\)\. `)

// scheduledTaskPrompt is the user-role message a due routine adds to the
// conversation.
func scheduledTaskPrompt(routine routines.Routine) string {
	return fmt.Sprintf("Scheduled task %s is due (scheduled for %s). Execute only this occurrence now, using prior results as context. Do not create another schedule for it.\n\n%s", routine.ID, routine.RunAt.Format(time.RFC3339), routine.Task)
}

// isScheduledTaskPrompt tells a due routine's message from the user's words.
func isScheduledTaskPrompt(text string) bool {
	return scheduledTaskPromptPattern.MatchString(text)
}

func (r *Runtime) runRoutine(ctx context.Context, routine routines.Routine) (string, error) {
	prompt := scheduledTaskPrompt(routine)
	if r.userController == nil && routine.Kind == agenttask.KindGUI {
		result, err := r.Run(ctx, RunRequest{Input: prompt, WaitForIdle: true, ResumeSessionID: routine.SessionID, AsyncEpisodeMaintenance: true})
		return result.Output, err
	}
	tasks := r.WorkerTasks()
	queue := tasks.DeliveryQueue()
	result, err := r.runScheduledWorker(ctx, routine, prompt)
	if queue != nil && ctx.Err() == nil {
		tasks.PublishScheduledResult(queue, scheduledOutcome(routine, result.Output, err))
	}
	return result.Output, err
}

// Each occurrence has one stable delivery ID, even when the same Worker
// executes a repeating schedule. Publish the same written result as the routine history.
func scheduledOutcome(r routines.Routine, output string, runErr error) agenttask.Task {
	now := time.Now().UTC()
	task := agenttask.Task{
		Request:      agenttask.Request{Kind: r.Kind, Prompt: r.Task},
		ID:           fmt.Sprintf("scheduled-%s-%d", r.ID, r.RunAt.UnixNano()),
		CreatedAt:    r.RunAt,
		StartedAt:    &r.LastRunAt,
		UpdatedAt:    now,
		CompletedAt:  &now,
		GoalRevision: 1,
		Status:       agenttask.StatusCompleted,
		Result:       output,
	}
	if runErr != nil {
		task.Status, task.Error = agenttask.StatusFailed, runErr.Error()
	}
	return task
}

type ScheduleTool struct {
	manager          *routines.Manager
	runtime          *Runtime
	now              func() time.Time
	backgroundWorker bool
}

func (t *ScheduleTool) Name() string { return "schedule" }

func (t *ScheduleTool) Description() string {
	return `Create, list, update, pause, resume, stop, or cancel controller-scheduled tasks and repeating routines. The MCU wakes the Aico Link controller and the task resumes in this conversation.
Create requires kind, task and either delay_s or run_at. Choose kind for the work when due, not the current turn: background for reminders, calculations and device-free lookups; gui for phone, app or connected-device operations.
Write task as a direct instruction for the Worker that receives it when the timer fires. Put the trigger and repetition only in the timing fields. For "remind me to drink water in ten minutes", use {"action":"create","kind":"background","task":"Remind the user to drink water.","delay_s":600}.
Results go to the active conversation, or by app notification in standby if available, otherwise at the next activation. Do not promise an audible alarm in standby. Do not use this to schedule a local notification on the user's phone; use phone notification capabilities for that.
Use delay_s for up to 7 days (604800s) or run_at (RFC3339 with timezone) for any future deadline. interval_s=0 runs once; a positive interval (up to 604800s) repeats from run_at, skipping missed occurrences. Use update with id and the complete replacement task and timing. List before creating to avoid duplicates. Check timer_error: a saved routine is not armed while that field is nonempty. Pause keeps a schedule without running it until resume; a repeating one resumes at its next occurrence. Stop ends only the active run and leaves later repetitions scheduled. Cancel stops future occurrences and requests cancellation of an active run.`
}

func (t *ScheduleTool) ArgsSchema() map[string]any {
	fields := map[string]any{
		"action":     stringArgSchema("Required: create, list, update, pause, resume, stop, or cancel."),
		"id":         stringArgSchema("Routine ID for update, pause, resume, stop, or cancel."),
		"kind":       stringEnumArgSchema("Required on create. background has no device access; gui requires exclusive device access. Omit on update to keep the current kind.", string(agenttask.KindBackground), string(agenttask.KindGUI)),
		"task":       stringArgSchema("Required on create and update. Give a self-contained instruction for one occurrence, including the target, constraints and what to report. Do not repeat the scheduling request, wait or reschedule."),
		"run_at":     stringArgSchema("First execution time in RFC3339 with timezone; use either run_at or delay_s."),
		"delay_s":    minIntegerArgSchema("Seconds from now until first execution; use either delay_s or run_at. Maximum 604800.", 1),
		"interval_s": minIntegerArgSchema("Repeat interval in seconds (1..604800), or 0/omitted for one execution.", 0),
	}
	if t.backgroundWorker {
		fields["more_work"] = boolArgSchema("One-off create ends this task with a confirmation. Set true only for other work the user requested now, such as setting another timer. Never wait for or report the future result.")
	}
	return objectArgsSchema(fields, "action")
}

type scheduleArgs struct {
	Action    string         `json:"action"`
	ID        string         `json:"id"`
	Kind      agenttask.Kind `json:"kind"`
	Task      string         `json:"task"`
	RunAt     string         `json:"run_at"`
	DelayS    int64          `json:"delay_s"`
	IntervalS int64          `json:"interval_s"`
	MoreWork  *bool          `json:"more_work"`
}

func (t *ScheduleTool) Call(ctx context.Context, input string) (string, error) {
	var args scheduleArgs
	decoder := json.NewDecoder(bytes.NewBufferString(input))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&args); err != nil {
		return "", err
	}
	if err := decoder.Decode(new(any)); err != io.EOF {
		return "", errors.New("expected one JSON object")
	}
	if args.MoreWork != nil && (!t.backgroundWorker || args.Action != "create" || args.IntervalS != 0) {
		return "", errors.New("more_work applies only to one-off creation by a background Worker")
	}
	if t.manager == nil {
		return "", errors.New("routines are unavailable")
	}
	var result any
	switch args.Action {
	case "list":
		rows, _ := t.manager.List()
		previewSchedule(ctx, rows, t.runtime.userTimezone())
		result = rows
	case "cancel":
		r, err := t.manager.Cancel(ctx, args.ID)
		if err != nil {
			return "", err
		}
		result = r
	case "pause", "resume", "stop":
		change := map[string]func() (routines.Routine, error){
			"pause":  func() (routines.Routine, error) { return t.manager.Pause(ctx, args.ID) },
			"resume": func() (routines.Routine, error) { return t.manager.Resume(ctx, args.ID) },
			"stop":   func() (routines.Routine, error) { return t.manager.StopRun(args.ID) },
		}[args.Action]
		r, err := change()
		if err != nil {
			return "", err
		}
		result = r
	case "create", "update":
		if (args.Action == "create" && args.ID != "") || (args.Action == "update" && args.ID == "") {
			return "", errors.New("do not provide id for create; update requires it")
		}
		if args.DelayS < 0 || args.DelayS > 604800 || (args.DelayS == 0) == (args.RunAt == "") {
			return "", errors.New("provide exactly one of delay_s (1..604800) or run_at")
		}
		at := t.now().Add(time.Duration(args.DelayS) * time.Second)
		if args.RunAt != "" {
			var err error
			at, err = time.Parse(time.RFC3339, args.RunAt)
			if err != nil {
				return "", fmt.Errorf("run_at must include a timezone: %w", err)
			}
		}
		sessionID := contextmanager.CurrentSessionID(t.runtime.executionSessionFolder())
		r, err := t.manager.Save(ctx, routines.Routine{ID: args.ID, Kind: args.Kind, Task: args.Task, SessionID: sessionID, RunAt: at, IntervalS: args.IntervalS})
		if err != nil {
			return "", err
		}
		result = r
	default:
		return "", errors.New("action must be create, list, update, pause, resume, stop, or cancel")
	}
	_, timerErr := t.manager.List()
	return encodeToolJSON(map[string]any{"result": result, "timer_error": timerErr})
}

// A delegated creator must not wait for the occurrence or report its answer.
// Use the actual save result, even when the timer could not be armed.
func scheduleCreationAnswer(execution *ToolCallExecutionResult) string {
	t, ok := execution.Call.Spec.Tool.(*ScheduleTool)
	if !ok || !t.backgroundWorker || execution.Result.IsError() {
		return ""
	}
	var args scheduleArgs
	if json.Unmarshal([]byte(execution.Call.Input), &args) != nil || args.Action != "create" || args.IntervalS != 0 || (args.MoreWork != nil && *args.MoreWork) {
		return ""
	}
	var saved struct {
		Result     routines.Routine `json:"result"`
		TimerError string           `json:"timer_error"`
	}
	if json.Unmarshal([]byte(execution.Result.Output), &saved) != nil || saved.Result.ID == "" {
		return ""
	}
	zh := strings.HasPrefix(strings.ToLower(t.runtime.ConfigSnapshot().LocaleOrDefault()), "zh")
	if saved.TimerError != "" {
		if zh {
			return "任务已保存，但尚未确认能否按时唤醒。"
		}
		return "Task saved, but I couldn't confirm the wakeup timer."
	}
	if zh {
		return "已创建一次性定时任务。"
	}
	return "One-time task scheduled."
}
