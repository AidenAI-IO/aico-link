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
	maxFinishedTaskTimelines   = 16
	// Terminal tasks are evicted once delivered and outside this window so a
	// process-lifetime manager does not grow unboundedly across idle recaps.
	maxRetainedTerminalTasks = 256
)

// ErrStaleOrder reports a reorder request whose task list no longer matches
// the queued work, for example because a task started or was cancelled after
// the caller read the queue.
var ErrStaleOrder = errors.New("queued tasks changed; refresh and try again")

// ErrTaskNotFound means the requested ID is unknown to the operation.
var ErrTaskNotFound = errors.New("agent task not found")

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

type Task struct {
	Request
	ID     string `json:"id"`
	Status Status `json:"status"`
	Result string `json:"result,omitempty"`
	Error  string `json:"error,omitempty"`
	// Err keeps the runner's error so in-process producers can classify a
	// failure. Error is its text for observers.
	Err               error       `json:"-"`
	CreatedAt         time.Time   `json:"created_at"`
	UpdatedAt         time.Time   `json:"updated_at"`
	StartedAt         *time.Time  `json:"started_at,omitempty"`
	CompletedAt       *time.Time  `json:"completed_at,omitempty"`
	PendingUserAction *UserAction `json:"pending_user_action,omitempty"`
	GoalRevision      uint64      `json:"-"` // Snapshot identity for observer-side result correlation.
}

// Step is one entry in a task's observer timeline. Tool steps are keyed by
// their call ID so a result updates the step that announced the call.
type Step struct {
	ID      string    `json:"id,omitempty"`
	At      time.Time `json:"at"`
	Kind    string    `json:"kind"`
	Title   string    `json:"title"`
	Detail  string    `json:"detail,omitempty"`
	Status  string    `json:"status,omitempty"`
	IsError bool      `json:"is_error,omitempty"`
}

// Timeline is a bounded copy of a task's recent steps. Omitted counts older
// steps dropped to keep the timeline short.
type Timeline struct {
	Steps   []Step `json:"steps"`
	Omitted int    `json:"omitted,omitempty"`
}

type UserAction struct {
	// BackendSessionID names the conversation a resumed task continues: for a
	// GUI task, its private worker conversation.
	BackendSessionID string `json:"-"`
	ID               string `json:"action_id,omitempty"`
	Reason           string `json:"reason"`
	Details          string `json:"details"`
	SuggestedAction  string `json:"suggested_action,omitempty"`
}

type userActionHandlerContextKey struct{}
type stepRecorderContextKey struct{}

// StepRecorderFromContext returns the hook a runner uses to add steps to the
// running task's timeline, or nil outside a managed task.
func StepRecorderFromContext(ctx context.Context) func(Step) {
	recorder, _ := ctx.Value(stepRecorderContextKey{}).(func(Step))
	return recorder
}

type firstRunContextKey struct{}

type conversationContextKey struct{}

type taskConversation struct {
	id     string
	record func(string)
}

// ConversationFromContext returns the last backend conversation checkpoint and
// a recorder for the checkpoint produced by this run. It stays internal to the
// task entry rather than becoming part of the foreground task API.
func ConversationFromContext(ctx context.Context) (string, func(string)) {
	conversation, _ := ctx.Value(conversationContextKey{}).(taskConversation)
	return conversation.id, conversation.record
}

// FirstRunFromContext reports whether this is a task's first run. Reruns
// after a goal update or a user action continue the same task.
func FirstRunFromContext(ctx context.Context) bool {
	first, _ := ctx.Value(firstRunContextKey{}).(bool)
	return first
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

func UserActionHandlerFromContext(ctx context.Context) func(UserAction) {
	handler := UserActionPublisherFromContext(ctx)
	if handler == nil {
		return nil
	}
	return func(action UserAction) { _ = handler(action) }
}

func UserActionPublisherFromContext(ctx context.Context) func(UserAction) error {
	if ctx == nil {
		return nil
	}
	handler, _ := ctx.Value(userActionHandlerContextKey{}).(func(UserAction) error)
	return handler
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
	done           chan struct{}
	task           Task
	cancel         context.CancelFunc
	conversationID string
	// silent marks a task the user stopped as a whole: its cancellation
	// is not announced to the foreground.
	silent         bool
	finishing      bool
	action         *actionCheckpoint
	nextPrompt     string
	actionNotified bool
	resumeQueued   bool
	// inFlight covers dispatch through runner teardown, including a handoff
	// that has already been queued for continuation.
	inFlight        bool
	goalRevision    uint64
	appliedRevision uint64
	pendingSteer    *SteerMessage
	steerSignal     chan struct{}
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
	// slot. Queued tasks can be reordered; resumed tasks keep their position.
	pending        []string
	pendingChanged chan struct{}
	wg             sync.WaitGroup
	// paused stops dispatch while Suspend releases the delivery queue.
	paused bool
	// releasedWaits holds the completion channels of tasks left to their
	// checkpoints, so callers already waiting follow the restored task.
	releasedWaits map[string]chan struct{}
	runs          sync.WaitGroup

	mu                    sync.RWMutex
	tasks                 map[string]*entry
	terminalNotifications map[string]terminalNotificationState
	terminalSeq           uint64
	terminalChanged       chan struct{}
	actionChanged         chan struct{}
	closed                bool
	observationSequence   uint64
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
		TurnID: observation.Cause.TurnID, ResponseID: observation.Cause.ResponseID, CallID: observation.Cause.CallID}
	event := stream.NewEvent(identity, stream.EventTaskUpdated, payload)
	event.Origin = "task_manager"
	event.Visibility = stream.VisibilityDiagnostic
	event.Collaboration = &stream.Collaboration{Version: 1, SourceSequence: observation.Sequence,
		Actor: "task_manager", GoalRevision: observation.GoalRevision, AppliedRevision: observation.AppliedRevision}
	// The benchmark recorder only copies/enqueues here. Its queue owns overflow
	// reporting and draining; no I/O or subscriber callbacks run under this lock.
	_ = observation.StreamSink.Emit(context.Background(), event)
}

// SetRunner attaches the daemon's device handoff and activity reporting to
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
		actionChanged:         make(chan struct{}, 1),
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

// Request is one task handed to the generic worker.
// SystemPrompt and Tools are the agent definition. Prompt is the task description.
type Request struct {
	Kind          Kind          `json:"kind,omitempty"`
	Material      string        `json:"-"`
	MaxIterations int           `json:"-"`
	MaxTokens     int           `json:"-"`
	Timeout       time.Duration `json:"-"`
	SystemPrompt  string        `json:"-"`
	Tools         []Tool        `json:"tools,omitempty"`
	Prompt        string        `json:"prompt"`
	Cause         Cause         `json:"-"`
	Silent        bool          `json:"-"`
}

func (m *Manager) Submit(req Request) (Task, error) {
	return m.submit(req, false)
}

// ErrKindBusy leaves the producer's material pending for a later submission.
var ErrKindBusy = errors.New("work of this kind is already outstanding")

// SubmitIfIdle enqueues only when this kind has no outstanding task.
func (m *Manager) SubmitIfIdle(req Request) (Task, error) {
	return m.submit(req, true)
}

func (m *Manager) submit(req Request, coalesce bool) (Task, error) {
	if m == nil {
		return Task{}, errors.New("agent task manager is unavailable")
	}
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
	task := Task{
		Request:      req,
		ID:           "task_" + uuid.NewString(),
		Status:       StatusCreated,
		GoalRevision: 1,
		CreatedAt:    now,
		UpdatedAt:    now,
	}

	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return Task{}, errors.New("agent task manager is closed")
	}
	// Concurrent idle maintenance requests share one outstanding recap.
	if coalesce {
		for _, item := range m.tasks {
			if item.task.Kind == kind && !item.task.Status.terminal() {
				m.mu.Unlock()
				return Task{}, ErrKindBusy
			}
		}
	}
	if !m.enqueueLocked(task.ID) {
		m.mu.Unlock()
		return Task{}, errQueueFull
	}
	task.Status = StatusQueued
	m.tasks[task.ID] = &entry{task: task, goalRevision: 1, silent: req.Silent}
	m.observeLocked(m.tasks[task.ID], "created", req.Cause)
	m.observeLocked(m.tasks[task.ID], "queued", req.Cause)
	m.mu.Unlock()
	return task, nil
}

func (m *Manager) CreateKindWithCause(kind Kind, prompt string, cause Cause) (Task, error) {
	return m.Submit(Request{Kind: kind, Prompt: prompt, Cause: cause})
}

var errQueueFull = errors.New("agent task queue is full")

// enqueueLocked appends taskID to the work order, or reports false when the
// queue is full.
func (m *Manager) enqueueLocked(taskID string) bool {
	if len(m.pending) >= m.queueSize {
		return false
	}
	m.pending = append(m.pending, taskID)
	m.signalPending()
	return true
}

// enqueueFrontLocked places a resumed task ahead of waiting work so a user who
// just completed an interactive handoff is not preempted by a queued task.
func (m *Manager) enqueueFrontLocked(taskID string) bool {
	if len(m.pending) >= m.queueSize {
		return false
	}
	m.pending = append([]string{taskID}, m.pending...)
	m.signalPending()
	return true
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

// Active returns unfinished user-visible tasks in execution order: work already
// started first, oldest start first, then waiting work in the order the worker
// will start it. Silent internal tasks (such as memory recaps) are excluded.
func (m *Manager) Active() []Task {
	if m == nil {
		return nil
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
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
// changes. Resumed tasks waiting in the queue keep their positions.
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
	if step.Kind == "tool" && step.Status != "running" {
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
	case "user_action_required":
		step.Title = "Waiting for you"
		if action := item.task.PendingUserAction; action != nil {
			step.Detail = strings.TrimSpace(action.Reason + "\n" + action.SuggestedAction)
		}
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

// Wait returns the terminal snapshot. Cancelling a wait leaves the task running.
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
		// A task restored from its checkpoint is a new entry.
		if current, ok := m.tasks[item.task.ID]; ok {
			item = current
		}
		if !item.task.Status.terminal() {
			return Task{}, errors.New("agent task was discarded before it finished")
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
			if notificationCleared {
				if err := m.deliveryQueue.Withdraw(FinishedEventID(taskID)); err != nil {
					m.mu.Unlock()
					return Task{}, false, err
				}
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
	if m == nil {
		return Task{}, errors.New("agent task manager is unavailable")
	}
	taskID = strings.TrimSpace(taskID)
	m.mu.Lock()
	item, ok := m.tasks[taskID]
	if !ok || item.task.Status.terminal() {
		m.mu.Unlock()
		return Task{}, errors.New("no unfinished agent task")
	}
	cancel := m.cancelLocked(item)
	task := item.task
	m.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	return task, nil
}

// cancelLocked moves an unfinished task towards cancellation. A queued task, or
// one with no active run (it waits for the user after its run returned),
// finishes at once. A task with an active run is marked cancelling, even when it
// has just asked for the user, and the returned function, called after the lock
// is released, stops that run. A task already cancelling is left as it is.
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
	for id, item := range m.tasks {
		if item.task.Silent {
			continue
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
	if m == nil {
		return Task{}, errors.New("agent task manager is unavailable")
	}
	taskID, prompt = strings.TrimSpace(taskID), strings.TrimSpace(prompt)
	if prompt == "" {
		return Task{}, errors.New("task is required")
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	item, ok := m.tasks[taskID]
	if !ok {
		return Task{}, ErrTaskNotFound
	}
	if item.finishing {
		return Task{}, errors.New("task result is being saved")
	}
	oldPrompt := item.task.Prompt
	switch item.task.Status {
	case StatusCreated, StatusQueued:
		m.updateGoalLocked(item, prompt)
	case StatusRunning:
		if item.task.PendingUserAction != nil {
			if !m.enqueueLocked(taskID) {
				return Task{}, errQueueFull
			}
			if item.action != nil {
				if err := m.saveActionLocked(item, nil); err != nil {
					m.dequeueLocked(taskID)
					return Task{}, err
				}
			}
			m.updateGoalLocked(item, prompt)
			item.task.PendingUserAction = nil
			item.actionNotified = false
			item.nextPrompt = formatUpdatedTaskPrompt(oldPrompt, prompt)
			item.resumeQueued = true
			break
		}
		// A continuation already waiting to run carries the new goal in its
		// user message. An in-flight run receives it as a steer, appended to
		// that worker's own transcript, so the work done so far is kept.
		if item.resumeQueued || item.cancel == nil {
			nextPrompt := formatUpdatedTaskPrompt(oldPrompt, prompt)
			if item.nextPrompt != "" {
				nextPrompt = item.nextPrompt + "\n\n" + nextPrompt
			}
			if item.resumeQueued && item.action != nil && item.action.Reply != "" {
				next := *item.action
				next.ResumePrompt = nextPrompt
				next.ResumeRevision = item.goalRevision + 1
				next.Task.Prompt = prompt
				next.Task.UpdatedAt = m.now().UTC()
				if err := m.saveActionLocked(item, &next); err != nil {
					return Task{}, err
				}
				item.task.Prompt, item.task.UpdatedAt = next.Task.Prompt, next.Task.UpdatedAt
				item.goalRevision, item.task.GoalRevision = next.ResumeRevision, next.ResumeRevision
			} else {
				m.updateGoalLocked(item, prompt)
			}
			item.nextPrompt = nextPrompt
			break
		}
		m.updateGoalLocked(item, prompt)
		message := SteerMessage{
			ID:        fmt.Sprintf("%s_goal_%d", taskID, item.goalRevision),
			Content:   formatUpdatedTaskPrompt(oldPrompt, prompt),
			Timestamp: item.task.UpdatedAt,
			Revision:  item.goalRevision,
		}
		if item.pendingSteer == nil && item.steerSignal != nil {
			close(item.steerSignal)
		}
		item.pendingSteer = &message
	case StatusCancelling:
		return Task{}, errors.New("agent task is cancelling")
	case StatusCancelled, StatusFailed, StatusCompleted:
		return Task{}, errors.New("agent task is already finished")
	default:
		return Task{}, fmt.Errorf("agent task cannot be updated from status %q", item.task.Status)
	}
	m.observeLocked(item, "goal_updated", cause)
	return item.task, nil
}

func (m *Manager) Continue(taskID, userMessage string) (Task, error) {
	return m.ContinueAction(taskID, "", 0, userMessage)
}

func (m *Manager) ContinueAction(taskID, actionID string, revision uint64, userMessage string) (Task, error) {
	if m == nil {
		return Task{}, errors.New("agent task manager is unavailable")
	}
	taskID, userMessage = strings.TrimSpace(taskID), strings.TrimSpace(userMessage)
	if userMessage == "" {
		return Task{}, errors.New("user_message is required")
	}
	m.mu.Lock()
	item, ok := m.tasks[taskID]
	if !ok {
		m.mu.Unlock()
		return Task{}, ErrTaskNotFound
	}
	if item.action != nil && item.action.ActionID == actionID && item.action.Revision == revision && item.action.Reply != "" {
		task := item.task
		m.mu.Unlock()
		return task, nil
	}
	if item.finishing || item.task.Status != StatusRunning || item.task.PendingUserAction == nil {
		m.mu.Unlock()
		return Task{}, errors.New("agent task is not waiting for user action")
	}
	if !m.enqueueFrontLocked(taskID) {
		m.mu.Unlock()
		return Task{}, errQueueFull
	}
	if m.deliveryQueue != nil {
		if err := m.confirmActionLocked(item, actionID, revision, userMessage); err != nil {
			m.dequeueLocked(taskID)
			m.mu.Unlock()
			return Task{}, err
		}
	}
	item.task.PendingUserAction = nil
	item.actionNotified = false
	item.nextPrompt = userMessage
	item.resumeQueued = true
	item.task.UpdatedAt = m.now().UTC()
	m.observeLocked(item, "resumed")
	task := item.task
	m.mu.Unlock()
	return task, nil
}

func (m *Manager) TerminalNotifications() <-chan struct{} {
	if m == nil {
		return nil
	}
	return m.terminalChanged
}

func (m *Manager) UserActionNotifications() <-chan struct{} {
	if m == nil {
		return nil
	}
	return m.actionChanged
}

func (m *Manager) DrainUserActionTasks() []Task {
	if m == nil {
		return nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	var result []Task
	for _, item := range m.tasks {
		if item.task.Status == StatusRunning && item.task.PendingUserAction != nil && !item.actionNotified {
			item.actionNotified = true
			result = append(result, item.task)
		}
	}
	return result
}

// RestoreUserActionTasks makes user-action notifications eligible for delivery
// again when a foreground session ends before it could tell the user.
func (m *Manager) RestoreUserActionTasks(tasks []Task) {
	if m == nil || len(tasks) == 0 {
		return
	}
	ids := make(map[string]struct{}, len(tasks))
	for _, task := range tasks {
		ids[task.ID] = struct{}{}
	}
	m.mu.Lock()
	changed := false
	for id := range ids {
		if item, ok := m.tasks[id]; ok && item.task.Status == StatusRunning && item.task.PendingUserAction != nil {
			item.actionNotified = false
			changed = true
		}
	}
	if changed {
		select {
		case m.actionChanged <- struct{}{}:
		default:
		}
	}
	m.mu.Unlock()
}

// PendingUserActionTasks returns all running tasks waiting for user action and
// makes them eligible for notification in a future foreground session.
func (m *Manager) PendingUserActionTasks() []Task {
	if m == nil {
		return nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	var result []Task
	for _, item := range m.tasks {
		if item.task.Status == StatusRunning && item.task.PendingUserAction != nil {
			item.actionNotified = false
			result = append(result, item.task)
		}
	}
	return result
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
			continue
		}
		if item.task.Status == StatusRunning && item.task.PendingUserAction != nil && item.actionNotified {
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
			continue
		}
		// User-action updates remain marked as notified until the next session or
		// until the task changes state; they need no separate terminal-style ack.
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

// hasResumableAction reports whether shutdown can preserve a durable wait or
// confirmation that the worker has yet to resume.
func (item *entry) hasResumableAction() bool {
	return item.task.Status == StatusRunning && !item.finishing && item.action != nil &&
		(item.task.PendingUserAction != nil || (item.resumeQueued && item.action.Reply != ""))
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
		if item.hasResumableAction() {
			continue
		}
		switch item.task.Status {
		case StatusCreated, StatusQueued:
			m.finishLocked(item, StatusCancelled, "", "")
		case StatusRunning:
			if item.task.PendingUserAction != nil || item.cancel == nil {
				m.finishLocked(item, StatusCancelled, "", "")
				continue
			}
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
		// Runs are counted under the lock that took them, so Suspend's wait
		// covers every run dispatched before it paused the manager.
		m.runs.Add(len(taskIDs))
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
// another gui, including one that is waiting for the user. recap blocks
// another recap. background blocks nothing and is blocked by nothing.
func (m *Manager) takeRunnableLocked() []string {
	blocking := map[Kind]bool{}
	for _, item := range m.tasks {
		if item.inFlight || (!item.resumeQueued && slotStatus(item.task.Status)) {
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
		if item.inFlight || (kind != "" && blocking[kind]) {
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
		if !ok || m.closed || m.paused || item.finishing || (item.task.Status != StatusQueued && (item.task.Status != StatusRunning || item.task.PendingUserAction != nil)) {
			m.mu.Unlock()
			return
		}
		runner := m.runner
		if runner == nil {
			m.finishLocked(item, StatusFailed, "", "background agent is unavailable")
			m.mu.Unlock()
			return
		}
		if item.action != nil && item.action.Reply != "" && !item.action.Started {
			cp := *item.action
			cp.Started = true
			if err := m.saveActionLocked(item, &cp); err != nil {
				m.finishLocked(item, StatusFailed, "", fmt.Sprintf("save continuation: %v", err))
				m.mu.Unlock()
				return
			}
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
		item.resumeQueued = false
		item.task.Status = StatusRunning
		alreadyStarted := item.task.StartedAt != nil
		if item.task.StartedAt == nil {
			item.task.StartedAt = &startedAt
		}
		item.task.UpdatedAt = startedAt
		task := item.task
		prompt := item.nextPrompt
		if prompt == "" {
			prompt = item.task.Prompt
		}
		item.nextPrompt = ""
		// A rerun that starts from a newer goal applies that revision just as a
		// steer would; observers waiting for goal_applied must see it.
		advanced := alreadyStarted && item.goalRevision > item.appliedRevision
		item.appliedRevision = item.goalRevision
		item.pendingSteer = nil
		item.steerSignal = make(chan struct{})

		conversationID := item.conversationID
		m.observeLocked(item, "running")
		if advanced {
			m.observeLocked(item, "goal_applied")
		}
		m.mu.Unlock()

		runCtx := context.WithValue(taskCtx, taskContextKey{}, func() Observation { return m.ObservationSnapshot(taskID) })
		runCtx = context.WithValue(runCtx, conversationContextKey{}, taskConversation{
			id: conversationID,
			record: func(id string) {
				m.mu.Lock()
				defer m.mu.Unlock()
				if current := m.tasks[taskID]; current != nil {
					m.recordConversationLocked(current, id)
				}
			},
		})
		runCtx = context.WithValue(runCtx, userActionHandlerContextKey{}, func(action UserAction) error {
			m.mu.Lock()
			defer m.mu.Unlock()
			if current, exists := m.tasks[taskID]; exists && !m.closed && current.task.Status == StatusRunning && !current.resumeQueued {
				if m.deliveryQueue != nil {
					if current.appliedRevision != current.goalRevision {
						return errors.New("task goal changed before the user action request")
					}
					return m.publishActionLocked(current, action)
				}
				current.task.PendingUserAction = &action
				current.actionNotified = false
				current.task.UpdatedAt = m.now().UTC()
				m.observeLocked(current, "user_action_required")
				select {
				case m.actionChanged <- struct{}{}:
				default:
				}
			}
			return nil
		})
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
		// A rerun without a checkpoint (the first run failed before recording
		// one) must still leave the previous task's conversation.
		if !alreadyStarted || conversationID == "" {
			runCtx = context.WithValue(runCtx, firstRunContextKey{}, true)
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
		if (m.closed || m.paused) && item.hasResumableAction() {
			m.mu.Unlock()
			return
		}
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
		if item.resumeQueued {
			m.mu.Unlock()
			return
		}
		if item.pendingSteer != nil || item.appliedRevision < item.goalRevision {
			item.task.PendingUserAction = nil
			item.actionNotified = false
			item.pendingSteer = nil
			item.nextPrompt = formatUpdatedTaskPrompt("", item.task.Prompt)
			m.mu.Unlock()
			continue
		}
		if item.task.PendingUserAction != nil {
			m.mu.Unlock()
			return
		}
		if err != nil {
			item.task.Err = err
			m.finishLocked(item, StatusFailed, "", err.Error())
			m.mu.Unlock()
			return
		}
		m.finishLocked(item, StatusCompleted, limitText(result, maxResultRunes), "")
		m.mu.Unlock()
		return
	}
}

func (m *Manager) finishLocked(item *entry, status Status, result, taskError string) {
	// A finished task never runs again. Drop what only execution needs: the
	// material, the system prompt and the bound tool implementations.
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
	now := m.now().UTC()
	task := item.task
	task.Status = status
	task.Result = result
	task.Error = taskError
	task.UpdatedAt = now
	task.CompletedAt = &now
	task.PendingUserAction = nil
	if m.deliveryQueue != nil && (!item.silent || item.action != nil) {
		m.persistFinishLocked(item, task)
		return
	}
	m.applyFinishLocked(item, task)
}

func (m *Manager) applyFinishLocked(item *entry, task Task) {
	item.task = task
	item.finishing = false
	// A terminal task is never waiting for a user action. Clearing the field
	// keeps the snapshot honest in both directions: the foreground is not asked
	// to perform an action for work that already ended, and session teardown can
	// classify a restored update as terminal instead of dropping it as an
	// action request for a task that is no longer running.
	item.task.PendingUserAction = nil
	item.actionNotified = false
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

func (m *Manager) updateGoalLocked(item *entry, prompt string) {
	item.task.Prompt = prompt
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
	if action := task.PendingUserAction; action != nil {
		item := m.tasks[task.ID]
		if item == nil || item.finishing || item.task.Status != StatusRunning || item.task.PendingUserAction == nil || item.task.PendingUserAction.ID != action.ID || item.task.GoalRevision != task.GoalRevision {
			return false, nil
		}
	} else if _, pending := m.pendingFinishes()[task.ID]; !pending {
		return false, nil
	}
	return true, commit()
}
