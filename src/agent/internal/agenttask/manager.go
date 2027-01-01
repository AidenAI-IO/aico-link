package agenttask

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"aico-agent/internal/eventqueue"
	"aico-agent/internal/logging"
	"aico-agent/internal/stream"
)

type Status string

const (
	StatusCreated    Status = "created"
	StatusQueued     Status = "queued"
	StatusRunning    Status = "running"
	StatusCancelling Status = "cancelling"
	StatusCancelled  Status = "cancelled"
	StatusFailed     Status = "failed"
	StatusCompleted  Status = "completed"
)

const (
	defaultQueueSize = 64
	maxResultRunes   = 8000

	// Each task keeps a short, bounded timeline for observers such as the Web
	// UI. Timelines of finished tasks are kept only for the most recent ones.
	maxTimelineSteps           = 40
	maxTimelineDetailRunes     = 400
	maxTimelineToolResultRunes = 4000
	maxProgressRunes           = 2000
	maxFinishedTaskTimelines   = 16
	// Terminal tasks are evicted once delivered and outside this window so a
	// process-lifetime manager does not grow unboundedly across idle recaps.
	maxRetainedTerminalTasks = 256
)

// ErrStaleOrder reports a reorder request whose task list no longer matches
// the queued work, for example because a task started or was cancelled after
// the caller read the queue.
var ErrStaleOrder = errors.New("queued tasks changed; refresh and try again")

// ErrTaskReplaced means recovery installed a new execution for the same ID.
var ErrTaskReplaced = errors.New("agent task replaced during recovery")

// ErrTaskNotFound means the requested ID is unknown to the operation.
var ErrTaskNotFound = errors.New("agent task not found")

// ErrTaskFinished rejects an update after the target reached a terminal state.
var ErrTaskFinished = errors.New("agent task is already finished")

// ErrTaskTimeout is the context cause attached when a task's execution timeout
// expires after dispatch. Waiting in the queue while suspended or behind
// another task does not consume that budget.
var ErrTaskTimeout = errors.New("task exceeded its execution timeout")

// terminal reports whether the task has finished and will not change state
// again. cancelling is not terminal: the runtime still owns the task until it
// returns from context cancellation.
func (s Status) terminal() bool {
	switch s {
	case StatusCancelled, StatusFailed, StatusCompleted:
		return true
	default:
		return false
	}
}

// Kind selects the executor and scheduling compatibility. An empty kind means gui.
// The system prompt, tool names, and task description live on the task.
// The worker starts a new agent from those fields.
type Kind string

const (
	KindRecap      Kind = "recap"
	KindBackground Kind = "background"
	KindGUI        Kind = "gui"
)

func normalizeKind(kind Kind) (Kind, error) {
	switch kind {
	case "", KindGUI:
		return KindGUI, nil
	case KindBackground, KindRecap:
		return kind, nil
	default:
		return "", fmt.Errorf("unknown task kind %q", kind)
	}
}

// ScheduleReceipt is produced only when saving one schedule completes the goal.
// Keep it with the terminal result so a replay can omit the future instruction.
type ScheduleReceipt struct {
	RunAt          time.Time `json:"run_at"`
	TimerConfirmed bool      `json:"timer_confirmed"`
}

type scheduleReceiptKey struct{}

func RecordScheduleReceipt(ctx context.Context, receipt ScheduleReceipt) {
	if dest, ok := ctx.Value(scheduleReceiptKey{}).(*ScheduleReceipt); ok {
		*dest = receipt
	}
}

type scheduleCheckKey struct{}

// Observe saves independently of the delegation scope. The ID is diagnostic
// only and never becomes part of the task or the delivery payload.
type scheduleCheck struct {
	routineID string
	excluded  bool
}

func RecordOneShotCreation(ctx context.Context, routineID string) {
	if check, ok := ctx.Value(scheduleCheckKey{}).(*scheduleCheck); ok {
		if check.routineID != "" {
			check.excluded = true
		}
		check.routineID = routineID
	}
}

// A mixed goal may legitimately finish without a setup receipt.
func ExcludeFromScheduleReceiptCheck(ctx context.Context) {
	if check, ok := ctx.Value(scheduleCheckKey{}).(*scheduleCheck); ok {
		check.excluded = true
	}
}

func (check *scheduleCheck) report(task Task, singleSchedule bool) {
	if check.routineID == "" || check.excluded || task.ScheduleReceipt != nil || task.GoalRevision != 1 || task.Takeover != nil {
		return
	}
	level, scope, reason := logging.Info, "unspecified", "missing_scope"
	if singleSchedule {
		level, scope, reason = logging.Warn, "single_schedule", "missing_receipt"
	}
	_ = logging.LogEvent(level, "agent", "tasks", "schedule_receipt_missing",
		logging.Field{Key: "task_id", Value: task.ID},
		logging.Field{Key: "routine_id", Value: check.routineID},
		logging.Field{Key: "scope", Value: scope},
		logging.Field{Key: "reason", Value: reason})
}

type Task struct {
	Request
	ID       string `json:"id"`
	Status   Status `json:"status"`
	Result   string `json:"result,omitempty"`
	Progress string `json:"progress,omitempty"`
	Error    string `json:"error,omitempty"`
	// AnnounceProgress distinguishes a spoken milestone from quiet context.
	AnnounceProgress bool `json:"-"`
	// Takeover is set when the run completed by handing over to the user.
	Takeover        *Takeover        `json:"takeover,omitempty"`
	ScheduleReceipt *ScheduleReceipt `json:"schedule_receipt,omitempty"`
	// Err keeps the runner's error so in-process producers can classify a
	// failure. Error is its text for observers.
	Err          error      `json:"-"`
	CreatedAt    time.Time  `json:"created_at"`
	UpdatedAt    time.Time  `json:"updated_at"`
	StartedAt    *time.Time `json:"started_at,omitempty"`
	CompletedAt  *time.Time `json:"completed_at,omitempty"`
	GoalRevision uint64     `json:"-"` // Snapshot identity for observer-side result correlation.
}

// Step is one entry in a task's observer timeline. Tool steps are keyed by
// their call ID so a result updates the step that announced the call.
type Step struct {
	ID       string    `json:"id,omitempty"`
	At       time.Time `json:"at"`
	Kind     string    `json:"kind"`
	Title    string    `json:"title"`
	Detail   string    `json:"detail,omitempty"`
	Status   string    `json:"status,omitempty"`
	IsError  bool      `json:"is_error,omitempty"`
	Announce bool      `json:"-"`
}

// ProgressStep bounds the same user-facing text for live and saved timelines.
func ProgressStep(text string) Step {
	return Step{Kind: "progress", Title: "Progress", Detail: limitText(text, maxProgressRunes)}
}

// Timeline is a bounded copy of a task's recent steps. Omitted counts older
// steps dropped to keep the timeline short.
type Timeline struct {
	Steps   []Step `json:"steps"`
	Omitted int    `json:"omitted,omitempty"`
}

type stepRecorderContextKey struct{}

// StepRecorderFromContext returns the hook a runner uses to add steps to the
// running task's timeline, or nil outside a managed task.
func StepRecorderFromContext(ctx context.Context) func(Step) {
	recorder, _ := ctx.Value(stepRecorderContextKey{}).(func(Step))
	return recorder
}

type steerControlContextKey struct{}

type SteerMessage struct {
	ID        string
	Content   string
	Timestamp time.Time
	Revision  uint64
}

type steerControl struct {
	provider    func(context.Context) (SteerMessage, bool)
	interrupt   func() <-chan struct{}
	acknowledge func(SteerMessage)
}

func withSteerControl(
	ctx context.Context,
	provider func(context.Context) (SteerMessage, bool),
	interrupt func() <-chan struct{},
	acknowledge func(SteerMessage),
) context.Context {
	return context.WithValue(ctx, steerControlContextKey{}, steerControl{
		provider:    provider,
		interrupt:   interrupt,
		acknowledge: acknowledge,
	})
}

func SteerProviderFromContext(ctx context.Context) func(context.Context) (SteerMessage, bool) {
	if ctx == nil {
		return nil
	}
	control, _ := ctx.Value(steerControlContextKey{}).(steerControl)
	return control.provider
}

func SteerInterruptFromContext(ctx context.Context) func() <-chan struct{} {
	if ctx == nil {
		return nil
	}
	control, _ := ctx.Value(steerControlContextKey{}).(steerControl)
	return control.interrupt
}

func SteerAcknowledgerFromContext(ctx context.Context) func(SteerMessage) {
	if ctx == nil {
		return nil
	}
	control, _ := ctx.Value(steerControlContextKey{}).(steerControl)
	return control.acknowledge
}

// Runner is the narrow boundary between task orchestration and an agent
// implementation. The manager does not depend on the legacy agent package.
// A run stopped by cancellation may still return text, normally from
// CancelledResult, describing work it completed before stopping.
type Runner interface {
	Run(context.Context, Task, string) (string, error)
}

// CompletedStep is one successful tool call made by a run.
type CompletedStep struct {
	Tool   string
	Input  string
	Output string
}

const (
	maxCancelledSteps     = 20
	maxCancelledStepRunes = 300
)

// CancelledResult describes the successful steps a cancelled run completed,
// so the user can be told which effects already happened. It returns an empty
// string when nothing completed.
func CancelledResult(steps []CompletedStep) string {
	if len(steps) == 0 {
		return ""
	}
	var out strings.Builder
	out.WriteString("Stopped before finishing. These steps had already completed and were not undone:")
	if omitted := len(steps) - maxCancelledSteps; omitted > 0 {
		fmt.Fprintf(&out, "\n- (%d earlier steps omitted)", omitted)
		steps = steps[omitted:]
	}
	for _, step := range steps {
		fmt.Fprintf(&out, "\n- %s", step.Tool)
		if input := limitText(step.Input, maxCancelledStepRunes); input != "" {
			fmt.Fprintf(&out, " input=%s", input)
		}
		if output := limitText(step.Output, maxCancelledStepRunes); output != "" {
			fmt.Fprintf(&out, " output=%s", output)
		}
	}
	return out.String()
}

type Observation struct {
	Task            Task
	Phase           string
	GoalRevision    uint64
	AppliedRevision uint64
	Sequence        uint64
	StreamSink      stream.EventSink
	Cause           Cause
}

type Cause struct {
	TurnID     string
	ResponseID string
	ItemID     string
	CallID     string
}

type causeContextKey struct{}

func WithCause(ctx context.Context, cause Cause) context.Context {
	return context.WithValue(ctx, causeContextKey{}, cause)
}

func CauseFromContext(ctx context.Context) Cause {
	cause, _ := ctx.Value(causeContextKey{}).(Cause)
	return cause
}

type taskContextKey struct{}

func TaskObservationFromContext(ctx context.Context) (Observation, bool) {
	snapshot, ok := ctx.Value(taskContextKey{}).(func() Observation)
	if !ok {
		return Observation{}, false
	}
	return snapshot(), true
}

// ObservationSnapshot is read-only and never claims a result notification.
func (m *Manager) ObservationSnapshot(taskID string) Observation {
	m.mu.RLock()
	defer m.mu.RUnlock()
	item := m.tasks[taskID]
	if item == nil {
		return Observation{}
	}
	return Observation{Task: item.task, GoalRevision: item.goalRevision,
		AppliedRevision: item.appliedRevision, StreamSink: m.streamSink}
}

type entry struct {
	done   chan struct{}
	task   Task
	cancel context.CancelFunc
	// silent marks a task the user stopped as a whole: its cancellation
	// is not announced to the foreground.
	silent   bool
	claiming bool
	// suspended marks a task stopped by Suspend, not by the user.
	suspended       bool
	finishing       bool
	inFlight        bool
	goalRevision    uint64
	appliedRevision uint64
	progressID      string
	commentaryIDs   map[string]bool
	pendingSteer    *SteerMessage
	steerSignal     chan struct{}
	previews        []Preview // Result cards, until the finish is queued.
	sensitive       bool      // A run read sensitive data; holds for later runs.
}

type terminalNotificationState uint8

const (
	terminalNotificationQueued terminalNotificationState = iota + 1
	terminalNotificationClaimed
	terminalNotificationDelivering
)

// Manager schedules background work by task kind and keeps create, cancel,
// and query operations independent from task execution latency.
type Manager struct {
	runner        Runner
	deliveryQueue *eventqueue.Queue
	now           func() time.Time

	ctx       context.Context
	cancel    context.CancelFunc
	queueSize int
	// pending holds queued task IDs in start order. The scheduler starts the
	// earliest task whose kind is compatible with work that already holds a
	// slot. Queued tasks can be reordered.
	pending        []string
	pendingChanged chan struct{}
	wg             sync.WaitGroup
	// paused stops dispatch while Suspend releases the delivery queue.
	paused bool
	runs   sync.WaitGroup

	mu                    sync.RWMutex
	tasks                 map[string]*entry
	terminalNotifications map[string]terminalNotificationState
	terminalSeq           uint64
	terminalChanged       chan struct{}
	closed                bool
	observationSequence   uint64
	lastFinished          time.Time
	streamSink            stream.EventSink // Optional nonblocking observer; never a network sink.
	lifecycle             func(Task, string)
	timelines             map[string]*Timeline
	finishedTimelines     []string
	finishedTasks         []string
}

// SetEventSink installs a nonblocking in-process recorder before tasks are submitted.
// Emit must only copy/enqueue: it is invoked under the manager lock to preserve
// the state transition's observation time. The recorder owns overflow reporting.
func (m *Manager) SetEventSink(sink stream.EventSink) {
	m.mu.Lock()
	m.streamSink = sink
	m.mu.Unlock()
}

func (m *Manager) observeLocked(item *entry, phase string, cause ...Cause) {
	m.recordPhaseLocked(item, phase)
	m.observationSequence++
	observation := Observation{Task: item.task, Phase: phase, GoalRevision: item.goalRevision,
		AppliedRevision: item.appliedRevision, Sequence: m.observationSequence, StreamSink: m.streamSink}
	if len(cause) > 0 {
		observation.Cause = cause[0]
	}
	if m.lifecycle != nil {
		m.lifecycle(observation.Task, phase)
	}
	if observation.StreamSink == nil {
		return
	}
	payload := map[string]any{"phase": observation.Phase, "status": observation.Task.Status, "task": observation.Task}
	identity := stream.EventIdentity{ConversationID: "agent", SessionEpoch: 1, TaskID: observation.Task.ID,
		TurnID: observation.Cause.TurnID, ResponseID: observation.Cause.ResponseID,
		ItemID: observation.Cause.ItemID, CallID: observation.Cause.CallID}
	event := stream.NewEvent(identity, stream.EventTaskUpdated, payload)
	event.Origin = "task_manager"
	event.Visibility = stream.VisibilityDiagnostic
	event.Collaboration = &stream.Collaboration{Version: 1, SourceSequence: observation.Sequence,
		Actor: "task_manager", GoalRevision: observation.GoalRevision, AppliedRevision: observation.AppliedRevision}
	// The benchmark recorder only copies/enqueues here. Its queue owns overflow
	// reporting and draining; no I/O or subscriber callbacks run under this lock.
	_ = observation.StreamSink.Emit(context.Background(), event)
}

// SetRunner attaches the daemon's device execution and activity reporting to
// subsequent executions. Already dispatched work keeps its runner.
func (m *Manager) SetRunner(runner Runner) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.runner = runner
}

// SetLifecycleObserver installs a callback that sees every task transition
// (phase "running", "terminal", ...) once per manager state change, not once
// per runner call. It runs under the manager lock, so it must be quick and
// must not call back into the manager. Install it before tasks are submitted.
func (m *Manager) SetLifecycleObserver(observe func(task Task, phase string)) {
	m.mu.Lock()
	m.lifecycle = observe
	m.mu.Unlock()
}

func NewManager(runner Runner) *Manager {
	return newManager(runner, defaultQueueSize, time.Now)
}

func newManager(runner Runner, queueSize int, now func() time.Time) *Manager {
	if queueSize <= 0 {
		queueSize = defaultQueueSize
	}
	if now == nil {
		now = time.Now
	}
	ctx, cancel := context.WithCancel(context.Background())
	m := &Manager{
		runner:                runner,
		now:                   now,
		ctx:                   ctx,
		cancel:                cancel,
		queueSize:             queueSize,
		pendingChanged:        make(chan struct{}, 1),
		tasks:                 make(map[string]*entry),
		timelines:             make(map[string]*Timeline),
		terminalNotifications: make(map[string]terminalNotificationState),
		terminalChanged:       make(chan struct{}, 1),
	}
	m.wg.Add(1)
	go m.worker()
	return m
}

func (m *Manager) Create(prompt string) (Task, error) { return m.CreateWithCause(prompt, Cause{}) }

// CreateWithCause queues a gui task. create_agent_task does not send a kind.
func (m *Manager) CreateWithCause(prompt string, cause Cause) (Task, error) {
	return m.CreateKindWithCause(KindGUI, prompt, cause)
}

// CreateKind queues a task of the given kind. An empty kind is gui.
func (m *Manager) CreateKind(kind Kind, prompt string) (Task, error) {
	return m.CreateKindWithCause(kind, prompt, Cause{})
}

// DeviceStep is a prevalidated first input for a fresh GUI task. Check runs
// under device ownership, immediately before using the proposed command.
type DeviceStep struct {
	Command  string
	Check    func(context.Context) bool
	Continue bool
	// AnyScreen marks a complete command that means the same on every page,
	// such as opening an app. Back or a swipe refers to the page the user saw,
	// so it must never run later on whatever page other work left behind.
	AnyScreen bool
}

// Request is one task handed to the generic worker.
// SystemPrompt and Tools are the agent definition. Prompt is the task description.
type Request struct {
	FirstStep       *DeviceStep   `json:"-"`
	SingleSchedule  bool          `json:"-"` // The entire goal is one one-off schedule creation.
	Kind            Kind          `json:"kind,omitempty"`
	Material        string        `json:"-"`
	MaxIterations   int           `json:"-"`
	MaxTokens       int           `json:"-"`
	Timeout         time.Duration `json:"-"`
	SystemPrompt    string        `json:"-"`
	Tools           []Tool        `json:"tools,omitempty"`
	Prompt          string        `json:"prompt"`
	Cause           Cause         `json:"-"`
	Silent          bool          `json:"-"`
	AllowCommentary bool          `json:"-"` // The foreground accepts spoken intermediate updates.
	Resume          *Resume       `json:"resume,omitempty"`
}

func (m *Manager) Submit(req Request) (Task, error) {
	return m.ApplyTaskChanges(nil, "", &req)
}

// ErrKindBusy leaves the producer's material pending for a later submission.
var ErrKindBusy = errors.New("work of this kind is already outstanding")

// SubmitIfIdle enqueues only when this kind has no outstanding task.
func (m *Manager) SubmitIfIdle(req Request) (Task, error) {
	return m.applyTaskChanges(nil, "", &req, submitIfIdle)
}

func (m *Manager) prepareTask(req Request) (Task, error) {
	prompt := strings.TrimSpace(req.Prompt)
	if prompt == "" {
		return Task{}, errors.New("task is required")
	}
	kind, err := normalizeKind(req.Kind)
	if err != nil {
		return Task{}, err
	}
	now := m.now().UTC()
	req.Kind = kind
	if kind == KindRecap {
		req.Silent = true
	}
	req.SystemPrompt = strings.TrimSpace(req.SystemPrompt)
	req.Prompt = prompt
	req.Tools = slices.Clone(req.Tools)
	return Task{
		Request:      req,
		ID:           "task_" + uuid.NewString(),
		Status:       StatusCreated,
		GoalRevision: 1,
		CreatedAt:    now,
		UpdatedAt:    now,
	}, nil
}

func (m *Manager) CreateKindWithCause(kind Kind, prompt string, cause Cause) (Task, error) {
	return m.Submit(Request{Kind: kind, Prompt: prompt, Cause: cause})
}

var errQueueFull = errors.New("agent task queue is full")

// Callers check capacity under the same lock before committing changes.
func (m *Manager) enqueueLocked(task Task, recovered bool) Task {
	m.pending = append(m.pending, task.ID)
	m.signalPending()
	task.Status = StatusQueued
	if old := m.tasks[task.ID]; old != nil && old.done != nil {
		close(old.done)
		old.done = nil
	}
	m.tasks[task.ID] = &entry{task: task, goalRevision: 1, silent: task.Silent}
	// A recovered continuation re-enters the queue but is not a new task.
	if recovered {
		m.observeLocked(m.tasks[task.ID], "recovered", task.Cause)
	} else {
		m.observeLocked(m.tasks[task.ID], "created", task.Cause)
	}
	m.observeLocked(m.tasks[task.ID], "queued", task.Cause)
	return task
}

func (m *Manager) signalPending() {
	select {
	case m.pendingChanged <- struct{}{}:
	default:
	}
}

func (m *Manager) dequeueLocked(taskID string) {
	m.pending = slices.DeleteFunc(m.pending, func(id string) bool { return id == taskID })
}

// IdleSince includes silent work and tasks that finished between idle checks.
// A paused manager is in the middle of a queue reset, not idle.
func (m *Manager) IdleSince(since time.Time) bool {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if m.closed || m.paused || !m.lastFinished.Before(since) {
		return false
	}
	for _, item := range m.tasks {
		if !item.task.Status.terminal() {
			return false
		}
	}
	return true
}

// Active returns unfinished user-visible tasks in execution order: work already
// started first, oldest start first, then waiting work in the order the worker
// will start it. Silent internal tasks (such as memory recaps) are excluded.
func (m *Manager) Active() []Task {
	if m == nil {
		return nil
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.activeLocked()
}

func (m *Manager) activeLocked() []Task {
	waiting := make(map[string]bool, len(m.pending))
	for _, id := range m.pending {
		waiting[id] = true
	}
	var started []Task
	for id, item := range m.tasks {
		if !waiting[id] && !item.task.Status.terminal() && !item.task.Silent {
			started = append(started, item.task)
		}
	}
	slices.SortFunc(started, func(a, b Task) int {
		if order := taskStartTime(a).Compare(taskStartTime(b)); order != 0 {
			return order
		}
		return strings.Compare(a.ID, b.ID)
	})
	result := started
	for _, id := range m.pending {
		if item, ok := m.tasks[id]; ok && !item.task.Status.terminal() && !item.task.Silent {
			result = append(result, item.task)
		}
	}
	return result
}

func taskStartTime(task Task) time.Time {
	if task.StartedAt != nil {
		return *task.StartedAt
	}
	return task.CreatedAt
}

// Reorder sets the order of queued tasks. taskIDs must name exactly the tasks
// that are queued now; otherwise ErrStaleOrder is returned and nothing
// changes. Silent maintenance tasks keep their positions.
func (m *Manager) Reorder(taskIDs []string) error {
	if m == nil {
		return errors.New("agent task manager is unavailable")
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	var slots []int
	queued := make(map[string]bool)
	for index, id := range m.pending {
		if item, ok := m.tasks[id]; ok && item.task.Status == StatusQueued && !item.task.Silent {
			slots = append(slots, index)
			queued[id] = true
		}
	}
	if len(taskIDs) != len(slots) {
		return ErrStaleOrder
	}
	seen := make(map[string]bool, len(taskIDs))
	for _, id := range taskIDs {
		if !queued[id] || seen[id] {
			return ErrStaleOrder
		}
		seen[id] = true
	}
	for position, index := range slots {
		m.pending[index] = taskIDs[position]
	}
	return nil
}

// Timeline returns a copy of a task's recent steps.
func (m *Manager) Timeline(taskID string) (Timeline, bool) {
	if m == nil {
		return Timeline{}, false
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	timeline, ok := m.timelines[strings.TrimSpace(taskID)]
	if !ok {
		return Timeline{Steps: []Step{}}, false
	}
	return Timeline{Steps: slices.Clone(timeline.Steps), Omitted: timeline.Omitted}, true
}

func (m *Manager) recordStep(taskID string, step Step) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if step.Kind == "progress" {
		item := m.tasks[taskID]
		if item == nil || item.task.Silent || item.finishing || item.task.Status != StatusRunning || item.appliedRevision != item.goalRevision {
			return
		}
		text := limitText(step.Detail, maxProgressRunes)
		announce := step.Announce && item.task.AllowCommentary
		duplicateQuiet := !announce && !item.task.AnnounceProgress && text == item.task.Progress
		if text == "" || duplicateQuiet {
			return
		}
		item.task.Progress = text
		item.task.AnnounceProgress = announce
		item.task.UpdatedAt = m.now().UTC()
		m.publishProgressLocked(item)
	}
	m.recordStepLocked(taskID, step)
}

// recordStepLocked appends step, or replaces the step with the same ID.
func (m *Manager) recordStepLocked(taskID string, step Step) {
	if _, ok := m.tasks[taskID]; !ok {
		return
	}
	if step.At.IsZero() {
		step.At = m.now().UTC()
	}
	step.Title = limitText(step.Title, 120)
	detailLimit := maxTimelineDetailRunes
	if step.Kind == "progress" {
		detailLimit = maxProgressRunes
	} else if step.Kind == "tool" && step.Status != "running" {
		detailLimit = maxTimelineToolResultRunes
	}
	step.Detail = limitText(step.Detail, detailLimit)
	if m.timelines == nil {
		m.timelines = make(map[string]*Timeline)
	}
	timeline := m.timelines[taskID]
	if timeline == nil {
		timeline = &Timeline{}
		m.timelines[taskID] = timeline
	}
	if step.ID != "" {
		for index := range timeline.Steps {
			if timeline.Steps[index].ID == step.ID {
				step.At = timeline.Steps[index].At
				timeline.Steps[index] = step
				return
			}
		}
	}
	timeline.Steps = append(timeline.Steps, step)
	if extra := len(timeline.Steps) - maxTimelineSteps; extra > 0 {
		timeline.Steps = slices.Delete(timeline.Steps, 0, extra)
		timeline.Omitted += extra
	}
}

func (m *Manager) recordPhaseLocked(item *entry, phase string) {
	step := Step{Kind: "status"}
	switch phase {
	case "queued":
		step.Title = "Queued"
	case "running":
		step.Title = "Started"
		if item.task.StartedAt != nil && item.task.UpdatedAt.After(*item.task.StartedAt) {
			step.Title = "Continued"
		}
	case "goal_updated":
		step.Title, step.Detail = "Goal updated", item.task.Prompt
	case "cancelling":
		step.Title = "Cancelling"
	case "terminal":
		step.Title = map[Status]string{StatusCompleted: "Completed", StatusFailed: "Failed", StatusCancelled: "Cancelled"}[item.task.Status]
		step.Detail = item.task.Result
		if item.task.Error != "" {
			step.Detail = item.task.Error
		}
		step.IsError = item.task.Status == StatusFailed
		m.recordStepLocked(item.task.ID, step)
		m.retireTimelineLocked(item.task.ID)
		return
	default:
		return
	}
	m.recordStepLocked(item.task.ID, step)
}

// retireTimelineLocked keeps timelines only for the most recently finished
// tasks so a long-running daemon does not accumulate them.
func (m *Manager) retireTimelineLocked(taskID string) {
	m.finishedTimelines = append(m.finishedTimelines, taskID)
	for len(m.finishedTimelines) > maxFinishedTaskTimelines {
		delete(m.timelines, m.finishedTimelines[0])
		m.finishedTimelines = m.finishedTimelines[1:]
	}
}

func (m *Manager) Query(taskID string) (Task, bool) {
	if m == nil {
		return Task{}, false
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	taskID = strings.TrimSpace(taskID)
	if item := m.tasks[taskID]; item != nil {
		return item.task, true
	}
	task, ok := m.pendingFinishes()[taskID]
	return task, ok
}

// Wait follows one execution and returns ErrTaskReplaced if recovery replaces it. Cancelling a wait leaves the task running.
func (m *Manager) Wait(ctx context.Context, taskID string) (Task, error) {
	if m == nil {
		return Task{}, errors.New("agent task manager is unavailable")
	}
	m.mu.Lock()
	item, ok := m.tasks[strings.TrimSpace(taskID)]
	if !ok {
		m.mu.Unlock()
		return Task{}, ErrTaskNotFound
	}
	if item.task.Status.terminal() {
		task := item.task
		m.mu.Unlock()
		return task, nil
	}
	if item.done == nil {
		item.done = make(chan struct{})
	}
	done := item.done
	m.mu.Unlock()
	select {
	case <-ctx.Done():
		return Task{}, ctx.Err()
	case <-done:
		m.mu.RLock()
		defer m.mu.RUnlock()
		if !item.task.Status.terminal() {
			return Task{}, ErrTaskReplaced
		}
		return item.task, nil
	}
}

// Outstanding returns the work a caller must consider before starting
// something new: tasks that have not finished, plus finished tasks whose result
// has not been delivered to the foreground yet. Finished tasks that were
// already delivered are left out because the foreground holds their result in
// its own context, so asking for the same work again is a genuine new request.
// Tasks are ordered newest first.
func (m *Manager) Outstanding() []Task {
	return m.outstanding(false)
}

// Updatable lists outstanding tasks that can still accept a new goal.
// Unlike query and cancel, update cannot act on a pending result.
func (m *Manager) Updatable() []Task {
	return m.outstanding(true)
}

func (m *Manager) outstanding(updatableOnly bool) []Task {
	if m == nil {
		return nil
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	var pending map[string]Task
	if !updatableOnly {
		pending = m.pendingFinishes()
	}
	var tasks []Task
	for id, item := range m.tasks {
		if item.task.Silent {
			continue
		}
		if updatableOnly {
			if item.finishing || item.task.Status == StatusCancelling || item.task.Status.terminal() {
				continue
			}
		} else if item.task.Status.terminal() {
			_, queued := pending[id]
			if _, waiting := m.terminalNotifications[id]; !waiting && !queued {
				continue
			}
		}
		tasks = append(tasks, item.task)
		delete(pending, id)
	}
	for _, task := range pending {
		tasks = append(tasks, task)
	}
	slices.SortFunc(tasks, func(a, b Task) int {
		if order := b.CreatedAt.Compare(a.CreatedAt); order != 0 {
			return order
		}
		return strings.Compare(b.ID, a.ID)
	})
	return tasks
}

func (m *Manager) Cancel(taskID string) (Task, bool, error) {
	if m == nil {
		return Task{}, false, errors.New("agent task manager is unavailable")
	}
	taskID = strings.TrimSpace(taskID)
	m.mu.Lock()
	item := m.tasks[taskID]
	var restored Task
	if item == nil {
		var ok bool
		restored, ok = m.pendingFinishes()[taskID]
		if !ok {
			restored, ok = m.pendingTakeovers()[taskID]
		}
		if !ok {
			m.mu.Unlock()
			return Task{}, false, ErrTaskNotFound
		}
		item = &entry{task: restored}
	}
	var notificationCleared bool
	var cancel context.CancelFunc
	if item.task.Status.terminal() {
		if m.deliveryQueue != nil {
			_, notificationCleared = m.pendingFinishes()[taskID]
			if err := m.settleTakeoversLocked(Task{}, taskID); err != nil {
				m.mu.Unlock()
				return Task{}, false, err
			}
		} else {
			notificationCleared = m.suppressTerminalNotificationLocked(taskID)
		}
	} else {
		cancel = m.cancelLocked(item)
	}
	task := item.task
	m.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	return task, notificationCleared, nil
}

// CancelUnfinished cancels a task only while it has not finished. The status
// check and the cancellation share the manager lock, so a task that finishes
// first keeps its pending announcement and the call reports an error.
func (m *Manager) CancelUnfinished(taskID string) (Task, error) {
	return m.ApplyTaskChanges([]string{strings.TrimSpace(taskID)}, "", nil)
}

// ApplyTaskChanges stops selected unfinished tasks and optionally submits or
// revises one goal. Check the whole plan before releasing any queue slots: a
// stale target must not cancel half a batch, or let a queued target start.
// Returns the new/revised task, or the last cancelled task for a stop-only plan.
func (m *Manager) ApplyTaskChanges(stopIDs []string, updateID string, next *Request) (Task, error) {
	return m.applyTaskChanges(stopIDs, updateID, next, submitNew)
}

// ApplyDelegation uses the current GUI Worker for additional Realtime goals.
// Classic submissions and independent background lookups keep their own IDs.
// settled names finished tasks whose wait for the user this plan ends, by
// continuing or by dropping their work.
func (m *Manager) ApplyDelegation(stopIDs []string, updateID string, next *Request, settled ...string) (Task, error) {
	policy := appendGUI
	// A continuation needs its own transcript and answer, not a goal revision.
	// A command that does not depend on the page can wait for the phone and
	// run as is. Any other step is dropped when its goal joins active work,
	// and the Worker plans it from the screen.
	if next != nil && (next.Resume != nil || next.FirstStep != nil && next.FirstStep.AnyScreen) {
		policy = submitNew
	}
	return m.applyTaskChanges(stopIDs, updateID, next, policy, settled...)
}

type submissionPolicy uint8

const (
	submitNew submissionPolicy = iota
	submitIfIdle
	appendGUI
)

func (m *Manager) applyTaskChanges(stopIDs []string, updateID string, next *Request, policy submissionPolicy, settled ...string) (Task, error) {
	if m == nil {
		return Task{}, errors.New("agent task manager is unavailable")
	}
	var task Task
	if next == nil {
		if len(stopIDs)+len(settled) == 0 || updateID != "" {
			return Task{}, errors.New("missing task request")
		}
	} else if updateID == "" {
		var err error
		task, err = m.prepareTask(*next)
		if err != nil {
			return Task{}, err
		}
	}
	var cancels []context.CancelFunc
	m.mu.Lock()
	defer func() {
		m.mu.Unlock()
		for _, cancel := range cancels {
			cancel()
		}
	}()
	if m.closed {
		return Task{}, errors.New("agent task manager is closed")
	}
	// Concurrent idle maintenance requests share one outstanding recap.
	if policy == submitIfIdle {
		for _, item := range m.tasks {
			if item.task.Kind == task.Kind && !item.task.Status.terminal() {
				return Task{}, ErrKindBusy
			}
		}
	}
	stopping := make(map[string]bool, len(stopIDs))
	for _, id := range stopIDs {
		item := m.tasks[id]
		if stopping[id] || id == updateID || item == nil || item.finishing || item.task.Status.terminal() {
			return Task{}, errors.New("no unfinished agent task")
		}
		stopping[id] = true
	}
	waiting := m.pendingTakeovers()
	for _, id := range settled {
		if _, ok := waiting[id]; !ok {
			return Task{}, ErrTakeoverSettled
		}
	}
	var update *entry
	var goal, addition string
	if updateID != "" {
		update = m.tasks[updateID]
		goal = strings.TrimSpace(next.Prompt)
		if err := validateUpdate(update, goal); err != nil {
			return Task{}, err
		}
	} else if policy == appendGUI && task.Kind == KindGUI {
		// The helper's snapshot may be stale. Append to the latest revision of
		// the last goal in execution order, under the same lock as the stops.
		for _, current := range m.activeLocked() {
			item := m.tasks[current.ID]
			if current.Kind != KindGUI || stopping[current.ID] || validateUpdate(item, task.Prompt) != nil {
				continue
			}
			update = item
			addition = "\n\nAdditional user goal:\n" + task.Prompt
			goal = current.Prompt + addition
		}
	}
	if update == nil && next != nil && len(m.pending) >= m.queueSize {
		if !slices.ContainsFunc(m.pending, func(id string) bool { return stopping[id] }) {
			return Task{}, errQueueFull
		}
	}
	// Settle first: a failed write must not leave a request that can start
	// the same work twice.
	if len(settled) > 0 {
		if err := m.settleTakeoversLocked(task, settled...); err != nil {
			return Task{}, err
		}
		if next == nil {
			task = waiting[settled[len(settled)-1]]
		}
	}
	for _, id := range stopIDs {
		item := m.tasks[id]
		if cancel := m.cancelLocked(item); cancel != nil {
			cancels = append(cancels, cancel)
		}
		if next == nil {
			task = item.task
		}
	}
	if update != nil {
		update.task.AllowCommentary = next.AllowCommentary
		task = m.updateLocked(update, goal, addition, next.Cause)
	} else if next != nil {
		task = m.enqueueLocked(task, false)
		if len(settled) > 0 && task.Resume != nil {
			m.claimContinuationLocked(m.tasks[task.ID])
		}
	}
	return task, nil
}

// cancelLocked finishes queued work immediately. For an active run it marks
// the task cancelling and returns a function to stop it after unlocking.
func (m *Manager) cancelLocked(item *entry) context.CancelFunc {
	if item.finishing {
		return nil
	}
	switch item.task.Status {
	case StatusCreated, StatusQueued:
		m.finishLocked(item, StatusCancelled, "", "")
	case StatusRunning:
		if item.cancel == nil {
			m.finishLocked(item, StatusCancelled, "", "")
			return nil
		}
		m.clearProgressLocked(item)
		item.task.Status = StatusCancelling
		item.task.UpdatedAt = m.now().UTC()
		m.observeLocked(item, "cancelling")
		return item.cancel
	}
	return nil
}

// CancelAll cancels every unfinished task: queued ones end at once and running
// ones stop at their next cancellation point. Every state change happens under
// one lock, so the worker cannot start a queued task halfway through. The user
// asked to stop all the work, so nothing is announced afterwards: neither the
// cancelled tasks nor results that already finished and still wait for the
// foreground. It returns the tasks it cancelled.
func (m *Manager) CancelAll() []Task {
	if m == nil {
		return nil
	}
	m.mu.Lock()
	var cancelled []Task
	var stops []context.CancelFunc
	for taskID := range m.pendingFinishes() {
		id := FinishedEventID(taskID)
		if err := m.deliveryQueue.Withdraw(id); err != nil {
			logSettlementFailure(id, err)
		}
	}
	for taskID := range m.pendingTakeovers() {
		id := TakeoverEventID(taskID)
		if err := m.deliveryQueue.Withdraw(id); err != nil {
			logSettlementFailure(id, err)
		}
	}
	for id, item := range m.tasks {
		if item.task.Silent {
			continue
		}
		// A finish still retrying its write has no queued result yet, but
		// its spoken findings must also be withdrawn on voice stop.
		m.clearProgressLocked(item)
		if item.suspended {
			// The next queue must not resume it either.
			item.suspended, item.silent = false, true
		}
		if !item.task.Status.terminal() {
			item.silent = true
			if stop := m.cancelLocked(item); stop != nil {
				stops = append(stops, stop)
			}
			cancelled = append(cancelled, item.task)
		}
		m.suppressTerminalNotificationLocked(id)
	}
	m.mu.Unlock()
	for _, stop := range stops {
		stop()
	}
	return cancelled
}

func (m *Manager) Update(taskID, prompt string) (Task, error) {
	return m.UpdateWithCause(taskID, prompt, Cause{})
}

func (m *Manager) UpdateWithCause(taskID, prompt string, cause Cause) (Task, error) {
	taskID = strings.TrimSpace(taskID)
	if taskID == "" {
		return Task{}, ErrTaskNotFound
	}
	return m.ApplyTaskChanges(nil, taskID, &Request{Prompt: prompt, Cause: cause})
}

func validateUpdate(item *entry, prompt string) error {
	if prompt == "" {
		return errors.New("task is required")
	}
	if item == nil {
		return ErrTaskNotFound
	}
	if item.finishing {
		return errors.New("task result is being saved")
	}
	if item.claiming {
		// A restart now would recover the goal saved with the answer.
		return errors.New("agent task is still being saved, try again")
	}
	switch item.task.Status {
	case StatusCreated, StatusQueued, StatusRunning:
		return nil
	case StatusCancelling:
		return errors.New("agent task is cancelling")
	case StatusCancelled, StatusFailed, StatusCompleted:
		return ErrTaskFinished
	default:
		return fmt.Errorf("agent task cannot be updated from status %q", item.task.Status)
	}
}

func (m *Manager) updateLocked(item *entry, prompt, addition string, cause Cause) Task {
	oldPrompt := item.task.Prompt
	m.updateGoalLocked(item, prompt, addition)
	// Between attempts the next run reads the latest goal directly.
	if item.task.Status == StatusRunning && item.cancel != nil {
		message := SteerMessage{
			ID:        fmt.Sprintf("%s_goal_%d", item.task.ID, item.goalRevision),
			Content:   formatUpdatedTaskPrompt(oldPrompt, prompt),
			Timestamp: item.task.UpdatedAt,
			Revision:  item.goalRevision,
		}
		if item.pendingSteer == nil && item.steerSignal != nil {
			close(item.steerSignal)
		}
		item.pendingSteer = &message
	}
	m.observeLocked(item, "goal_updated", cause)
	return item.task
}

func (m *Manager) TerminalNotifications() <-chan struct{} {
	if m == nil {
		return nil
	}
	return m.terminalChanged
}

// DrainTerminalTasks claims all queued terminal updates for one foreground
// session. A claim remains outstanding until CompleteTaskUpdateDelivery
// acknowledges it, and RestoreTerminalTasks releases it if the session ends.
func (m *Manager) DrainTerminalTasks() []Task {
	if m == nil {
		return nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	result := make([]Task, 0, len(m.terminalNotifications))
	for id, state := range m.terminalNotifications {
		if state != terminalNotificationQueued {
			continue
		}
		item, ok := m.tasks[id]
		if !ok || !item.task.Status.terminal() {
			delete(m.terminalNotifications, id)
			continue
		}
		m.terminalNotifications[id] = terminalNotificationClaimed
		result = append(result, item.task)
	}
	sortTerminalTasks(result)
	return result
}

// BeginTaskUpdateDelivery resolves claimed snapshots against current manager
// state immediately before the foreground injects them. Cancel and Update can
// invalidate a snapshot after it was drained, so callers must only format the
// returned tasks.
func (m *Manager) BeginTaskUpdateDelivery(tasks []Task) []Task {
	if m == nil || len(tasks) == 0 {
		return nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	result := make([]Task, 0, len(tasks))
	for _, snapshot := range tasks {
		item, ok := m.tasks[snapshot.ID]
		if !ok {
			continue
		}
		if snapshot.Status.terminal() {
			if m.terminalNotifications[snapshot.ID] != terminalNotificationClaimed {
				continue
			}
			m.terminalNotifications[snapshot.ID] = terminalNotificationDelivering
			result = append(result, item.task)
		}
	}
	return result
}

// CompleteTaskUpdateDelivery acknowledges updates after the foreground has
// successfully submitted the response request to its realtime provider.
func (m *Manager) CompleteTaskUpdateDelivery(tasks []Task) {
	if m == nil || len(tasks) == 0 {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, snapshot := range tasks {
		if snapshot.Status.terminal() {
			if m.terminalNotifications[snapshot.ID] == terminalNotificationDelivering {
				delete(m.terminalNotifications, snapshot.ID)
			}
		}
	}
	m.pruneTerminalTasksLocked()
}

// TerminalState returns queued legacy updates and their publication count.
func (m *Manager) TerminalState() ([]Task, uint64) {
	if m == nil {
		return nil, 0
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	result := make([]Task, 0, len(m.terminalNotifications))
	for id, state := range m.terminalNotifications {
		if state != terminalNotificationQueued {
			continue
		}
		if item, ok := m.tasks[id]; ok && item.task.Status.terminal() {
			result = append(result, item.task)
		}
	}
	sortTerminalTasks(result)
	return result, m.terminalSeq
}

// RestoreTerminalTasks makes updates claimable again when a foreground session
// ends before it can inject them.
func (m *Manager) RestoreTerminalTasks(tasks []Task) {
	if m == nil || len(tasks) == 0 {
		return
	}
	m.mu.Lock()
	restored := false
	for _, task := range tasks {
		state := m.terminalNotifications[task.ID]
		if state != terminalNotificationClaimed && state != terminalNotificationDelivering {
			continue
		}
		item, ok := m.tasks[task.ID]
		if !ok || !item.task.Status.terminal() {
			delete(m.terminalNotifications, task.ID)
			continue
		}
		m.terminalNotifications[task.ID] = terminalNotificationQueued
		restored = true
	}
	if restored {
		m.signalTerminalLocked()
	}
	m.mu.Unlock()
}

func (m *Manager) Close() {
	if m == nil {
		return
	}
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return
	}
	m.closed = true
	for _, item := range m.tasks {
		switch item.task.Status {
		case StatusCreated, StatusQueued:
			m.finishLocked(item, StatusCancelled, "", "")
		case StatusRunning:
			if item.cancel == nil {
				m.finishLocked(item, StatusCancelled, "", "")
				continue
			}
			m.clearProgressLocked(item)
			item.task.Status = StatusCancelling
			item.task.UpdatedAt = m.now().UTC()
			if item.cancel != nil {
				item.cancel()
			}
		}
	}
	m.mu.Unlock()
	m.cancel()
	m.wg.Wait()
}

func (m *Manager) worker() {
	defer m.wg.Done()
	for {
		if m.ctx.Err() != nil {
			m.runs.Wait()
			return
		}
		m.mu.Lock()
		if m.ctx.Err() != nil {
			m.mu.Unlock()
			m.runs.Wait()
			return
		}
		var taskIDs []string
		if !m.paused {
			taskIDs = m.takeRunnableLocked()
		}
		// Register runs before Suspend can pause dispatch. Even Add(0) can
		// race with the last Done releasing Suspend's Wait.
		if len(taskIDs) > 0 {
			m.runs.Add(len(taskIDs))
		}
		m.mu.Unlock()
		if len(taskIDs) == 0 {
			select {
			case <-m.ctx.Done():
				m.runs.Wait()
				return
			case <-m.pendingChanged:
			}
			continue
		}
		for _, taskID := range taskIDs {
			go func(taskID string) {
				defer m.runs.Done()
				m.runTask(taskID)
			}(taskID)
		}
	}
}

// takeRunnableLocked removes every queued task that can start now. gui blocks
// another gui. recap blocks
// another recap. background blocks nothing and is blocked by nothing.
func (m *Manager) takeRunnableLocked() []string {
	blocking := map[Kind]bool{}
	for _, item := range m.tasks {
		if item.inFlight || slotStatus(item.task.Status) {
			if kind := kindSlot(item.task.Kind); kind != "" {
				blocking[kind] = true
			}
		}
	}
	var start, rest []string
	for _, id := range m.pending {
		item := m.tasks[id]
		if item == nil || item.task.Status.terminal() || item.finishing {
			continue
		}
		kind := kindSlot(item.task.Kind)
		if item.claiming || item.inFlight || (kind != "" && blocking[kind]) {
			rest = append(rest, id)
			continue
		}
		if kind != "" {
			blocking[kind] = true
		}
		item.inFlight = true
		start = append(start, id)
	}
	m.pending = rest
	return start
}

// kindSlot reports the exclusive slot a kind holds. background shares its
// slot with every kind, including another background. An empty kind is gui,
// matching tasks created before a kind was recorded.
func kindSlot(kind Kind) Kind {
	switch kind {
	case KindBackground:
		return ""
	case KindRecap:
		return KindRecap
	default:
		return KindGUI
	}
}

func slotStatus(status Status) bool {
	return status == StatusRunning || status == StatusCancelling
}

func (m *Manager) runTask(taskID string) {
	defer func() {
		m.mu.Lock()
		if item := m.tasks[taskID]; item != nil {
			item.inFlight = false
		}
		m.mu.Unlock()
		m.signalPending()
	}()
	for {
		m.mu.Lock()
		item, ok := m.tasks[taskID]
		if !ok || m.closed || m.paused || item.finishing || (item.task.Status != StatusQueued && item.task.Status != StatusRunning) {
			m.mu.Unlock()
			return
		}
		runner := m.runner
		if runner == nil {
			m.finishLocked(item, StatusFailed, "", "background agent is unavailable")
			m.mu.Unlock()
			return
		}
		var taskCtx context.Context
		var cancel context.CancelFunc
		if item.task.Timeout > 0 {
			taskCtx, cancel = context.WithTimeoutCause(m.ctx, item.task.Timeout, ErrTaskTimeout)
		} else {
			taskCtx, cancel = context.WithCancel(m.ctx)
		}
		startedAt := m.now().UTC()
		item.cancel = cancel
		item.task.Status = StatusRunning
		alreadyStarted := item.task.StartedAt != nil
		if item.task.StartedAt == nil {
			item.task.StartedAt = &startedAt
		}
		item.task.UpdatedAt = startedAt
		task := item.task
		// Consume the proposed input on this run only, even on restart.
		item.task.FirstStep = nil
		item.task.SingleSchedule = false
		prompt := task.Prompt
		if alreadyStarted {
			prompt = formatUpdatedTaskPrompt("", task.Prompt)
		} else if task.Resume != nil {
			prompt = task.Resume.Answer
		}
		// A rerun that starts from a newer goal applies that revision just as a
		// steer would; observers waiting for goal_applied must see it.
		advanced := alreadyStarted && item.goalRevision > item.appliedRevision
		item.appliedRevision = item.goalRevision
		item.pendingSteer = nil
		item.steerSignal = make(chan struct{})
		previews := &PreviewBuffer{sensitive: item.sensitive}

		m.observeLocked(item, "running")
		if advanced {
			m.observeLocked(item, "goal_applied")
		}
		m.mu.Unlock()

		runCtx := context.WithValue(taskCtx, taskContextKey{}, func() Observation { return m.ObservationSnapshot(taskID) })
		runCtx = withSteerControl(runCtx, func(context.Context) (SteerMessage, bool) {
			return m.pendingSteerMessage(taskID)
		}, func() <-chan struct{} {
			return m.steerInterrupt(taskID)
		}, func(message SteerMessage) {
			m.acknowledgeSteer(taskID, message)
		})
		runCtx = context.WithValue(runCtx, stepRecorderContextKey{}, func(step Step) {
			m.recordStep(taskID, step)
		})
		runCtx = context.WithValue(runCtx, previewKey{}, previews)
		var takeover *Takeover
		runCtx = context.WithValue(runCtx, takeoverRecorderContextKey{}, func(declared Takeover) {
			takeover = &declared
		})
		var receipt ScheduleReceipt
		if task.SingleSchedule {
			runCtx = context.WithValue(runCtx, scheduleReceiptKey{}, &receipt)
		}
		var check scheduleCheck
		if task.Kind == KindBackground && !task.Silent && task.Resume == nil {
			runCtx = context.WithValue(runCtx, scheduleCheckKey{}, &check)
		}
		result, err := runner.Run(runCtx, task, prompt)
		cancel()

		m.mu.Lock()
		item, ok = m.tasks[taskID]
		if !ok {
			m.mu.Unlock()
			return
		}
		item.cancel = nil
		item.sensitive = previews.isSensitive()
		if item.task.Status == StatusCancelled || item.task.Status == StatusFailed || item.task.Status == StatusCompleted {
			m.mu.Unlock()
			return
		}
		if item.task.Status == StatusCancelling {
			m.finishLocked(item, StatusCancelled, limitText(result, maxResultRunes), "")
			m.mu.Unlock()
			return
		}
		if errors.Is(err, context.Canceled) {
			// Cancellation cannot undo side effects, so keep the runner's account
			// of what it already did for the foreground to report.
			m.finishLocked(item, StatusCancelled, limitText(result, maxResultRunes), "")
			m.mu.Unlock()
			return
		}
		if item.pendingSteer != nil || item.appliedRevision < item.goalRevision {
			item.pendingSteer = nil
			m.mu.Unlock()
			continue
		}
		if err != nil {
			item.task.Err = err
			m.finishLocked(item, StatusFailed, "", err.Error())
			m.mu.Unlock()
			return
		}
		if takeover == nil {
			item.previews = previews.snapshot()
		}
		item.task.Takeover = takeover
		if !receipt.RunAt.IsZero() {
			item.task.ScheduleReceipt = &receipt
		}
		check.report(item.task, task.SingleSchedule)
		m.finishLocked(item, StatusCompleted, limitText(result, maxResultRunes), "")
		m.mu.Unlock()
		return
	}
}

func (m *Manager) finishLocked(item *entry, status Status, result, taskError string) {
	// A finished task never runs again. Drop what only execution needs: the
	// material, the system prompt and the bound tool implementations.
	item.task.FirstStep = nil
	item.task.Material = ""
	item.task.SystemPrompt = ""
	names := slices.Clone(item.task.Tools)
	for i := range names {
		names[i].Implementation = nil
	}
	item.task.Tools = names
	m.dequeueLocked(item.task.ID)
	if item.finishing {
		return
	}
	// A fast finish must not overtake already queued spoken findings.
	if status == StatusCancelled || item.silent {
		m.clearProgressLocked(item)
	} else {
		m.clearQuietProgressLocked(item)
	}
	now := m.now().UTC()
	task := item.task
	task.Status = status
	task.Result = result
	task.Error = taskError
	task.UpdatedAt = now
	task.CompletedAt = &now
	if m.deliveryQueue != nil && (!item.silent || item.claiming) {
		m.persistFinishLocked(item, task)
		return
	}
	m.applyFinishLocked(item, task)
}

func (m *Manager) applyFinishLocked(item *entry, task Task) {
	m.lastFinished = m.now()
	item.task = task
	item.finishing = false
	item.pendingSteer = nil
	m.observeLocked(item, "terminal")
	if m.deliveryQueue == nil {
		m.terminalSeq++
		if !item.silent {
			m.terminalNotifications[item.task.ID] = terminalNotificationQueued
		}
		m.signalTerminalLocked()
	}
	// Waiters see the task only once it is terminal, which can be after a
	// retried persistence write.
	if item.done != nil {
		close(item.done)
		item.done = nil
	}
	m.finishedTasks = append(m.finishedTasks, item.task.ID)
	m.pruneTerminalTasksLocked()
	// The task's slot is free for queued work of the same kind.
	m.signalPending()
}

func (m *Manager) pruneTerminalTasksLocked() {
	if len(m.finishedTasks) <= maxRetainedTerminalTasks {
		return
	}
	excess := len(m.finishedTasks) - maxRetainedTerminalTasks
	kept := make([]string, 0, len(m.finishedTasks))
	// A result still in the delivery queue keeps its task and timeline.
	undelivered := m.pendingFinishes()
	for _, id := range m.finishedTasks {
		if excess <= 0 {
			kept = append(kept, id)
			continue
		}
		item, ok := m.tasks[id]
		if !ok {
			excess--
			continue
		}
		if !item.task.Status.terminal() || item.done != nil {
			kept = append(kept, id)
			continue
		}
		_, queued := undelivered[id]
		if _, waiting := m.terminalNotifications[id]; waiting || queued {
			kept = append(kept, id)
			continue
		}
		delete(m.tasks, id)
		delete(m.timelines, id)
		excess--
	}
	m.finishedTasks = kept
}

func (m *Manager) pendingSteerMessage(taskID string) (SteerMessage, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	item, ok := m.tasks[taskID]
	if !ok || item.task.Status != StatusRunning || item.pendingSteer == nil {
		return SteerMessage{}, false
	}
	return *item.pendingSteer, true
}

func (m *Manager) acknowledgeSteer(taskID string, message SteerMessage) {
	m.mu.Lock()
	defer m.mu.Unlock()
	item, ok := m.tasks[taskID]
	if !ok || item.task.Status != StatusRunning {
		return
	}
	if message.Revision > item.appliedRevision {
		item.appliedRevision = message.Revision
		m.observeLocked(item, "goal_applied")
	}
	if item.pendingSteer != nil && item.pendingSteer.ID == message.ID {
		item.pendingSteer = nil
		item.steerSignal = make(chan struct{})
	}
}

func (m *Manager) updateGoalLocked(item *entry, prompt, addition string) {
	item.task.Prompt = prompt
	item.task.FirstStep = nil
	item.task.SingleSchedule = false
	if resume := item.task.Resume; resume != nil && item.task.StartedAt == nil {
		// The first run reads the answer instead of the goal. Only an
		// explicit replacement supersedes the user's reply.
		revised := *resume
		if addition != "" {
			revised.Answer += addition
		} else {
			revised.Answer = prompt
		}
		item.task.Resume = &revised
	}
	m.clearProgressLocked(item)
	item.goalRevision++
	item.task.GoalRevision = item.goalRevision
	item.task.UpdatedAt = m.now().UTC()
}

func (m *Manager) steerInterrupt(taskID string) <-chan struct{} {
	m.mu.Lock()
	defer m.mu.Unlock()
	item, ok := m.tasks[taskID]
	if !ok || item.task.Status != StatusRunning {
		return nil
	}
	if item.steerSignal == nil {
		item.steerSignal = make(chan struct{})
	}
	return item.steerSignal
}

func (m *Manager) suppressTerminalNotificationLocked(taskID string) bool {
	state, ok := m.terminalNotifications[taskID]
	if !ok {
		return false
	}
	delete(m.terminalNotifications, taskID)
	m.pruneTerminalTasksLocked()
	return state == terminalNotificationQueued || state == terminalNotificationClaimed
}

func sortTerminalTasks(tasks []Task) {
	slices.SortFunc(tasks, func(a, b Task) int {
		if order := a.CompletedAt.Compare(*b.CompletedAt); order != 0 {
			return order
		}
		return strings.Compare(a.ID, b.ID)
	})
}

func formatUpdatedTaskPrompt(oldPrompt, newPrompt string) string {
	var output strings.Builder
	output.WriteString("The task goal has been updated. Replace the previous goal with this complete new goal:\n")
	output.WriteString(strings.TrimSpace(newPrompt))
	if oldPrompt = strings.TrimSpace(oldPrompt); oldPrompt != "" {
		fmt.Fprintf(&output, "\n\nPrevious goal (no longer authoritative):\n%s", oldPrompt)
	}
	return output.String()
}

func (m *Manager) signalTerminalLocked() {
	select {
	case m.terminalChanged <- struct{}{}:
	default:
	}
}

func limitText(value string, maxRunes int) string {
	value = strings.TrimSpace(value)
	if maxRunes <= 0 {
		return ""
	}
	runes := []rune(value)
	if len(runes) <= maxRunes {
		return value
	}
	return string(runes[:maxRunes]) + "…"
}

// CommitTaskUpdate prevents a stale snapshot from entering user history after
// cancellation or goal replacement while foreground admission was pending.
func (m *Manager) CommitTaskUpdate(task Task, commit func() error) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, pending := m.pendingFinishes()[task.ID]; !pending {
		return false, nil
	}
	return true, commit()
}
