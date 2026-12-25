package agent

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"aico-agent/internal/agent/agentpath"
	"aico-agent/internal/agent/contextmanager"
	"aico-agent/internal/agent/messages"
	"aico-agent/internal/agent/model"
	"aico-agent/internal/agent/screen"
	"aico-agent/internal/agenttask"
	"aico-agent/internal/routines"
	"aico-agent/internal/useragent"

	"github.com/google/uuid"
	langtools "github.com/tmc/langchaingo/tools"
)

// NewUserAgent is the daemon's foreground entry point. NewRuntime remains the
// execution engine reused by Worker sessions, embedders and component tests.
func NewUserAgent(cfg Config) (*Runtime, error) {
	return newRuntime(cfg, (*Runtime).initializeUserAgent)
}

type userSessionCapture struct {
	mu     sync.Mutex
	users  int
	cancel context.CancelFunc
}

// BeginUserCapture spans a conversation, not a provider connection or a GUI
// worker. A standalone Classic turn owns its session; turns inside a continuous
// voice conversation share the outer session's socket.
func (r *Runtime) BeginUserCapture() func() {
	if r == nil {
		return func() {}
	}
	cfg := r.ConfigSnapshot()
	if cfg.EnvironmentBridge.Enabled || cfg.Benchmark.RealtimeText {
		return func() {}
	}
	c := &r.userCapture
	c.mu.Lock()
	if c.users == 0 {
		ctx, cancel := context.WithCancel(context.Background())
		c.cancel = cancel
		go NewFrameServiceClient(cfg.HID.FrameSocketOrDefault()).MaintainCapture(ctx)
	}
	c.users++
	c.mu.Unlock()
	return sync.OnceFunc(func() {
		c.mu.Lock()
		defer c.mu.Unlock()
		c.users--
		if c.users == 0 {
			c.cancel()
			c.cancel = nil
		}
	})
}

func (r *Runtime) executionSessionFolder() string {
	if r.executionFolder != "" {
		return r.executionFolder
	}
	if r.userController != nil {
		return agentpath.UserContextManagerSessionFolder(r.ConfigSnapshot().ConfigDir)
	}
	return agentpath.ContextManagerSessionFolder(r.ConfigSnapshot().ConfigDir)
}

func (r *Runtime) conversationIdentity() string {
	if r.executionIdentity != "" {
		return r.executionIdentity
	}
	if r.userController != nil {
		return unifiedUserConversationIdentity
	}
	return modelConversationIdentity(r.ConfigSnapshot().Model)
}

// initializeUserAgent establishes the shared user conversation before accepting
// requests. Shared services remain owned by this Runtime; execution sessions
// only own their context, admission gate, and cancellation scope.
func (r *Runtime) initializeUserAgent() error {
	if r.userController != nil {
		return nil
	}
	if strings.TrimSpace(r.ConfigSnapshot().ConfigDir) == "" {
		return errors.New("unified User Agent requires a configuration directory")
	}
	if err := initializeUserConversation(r.ConfigSnapshot()); err != nil {
		return fmt.Errorf("initialize User Agent conversation: %w", err)
	}
	if err := recordConversationIdentity(filepath.Join(r.ConfigSnapshot().ConfigDir, "sessions", "user"), unifiedUserConversationIdentity); err != nil {
		return err
	}
	if err := r.loadUserConversationID(false); err != nil {
		return err
	}
	r.userEngineEpoch.Store(uint64(time.Now().UnixNano()))
	if manager, ok := r.models.(*ModelManager); ok {
		manager.SetSessionIDProvider(func() string { return contextmanager.CurrentSessionID(r.executionSessionFolder()) })
	}
	r.contextManager = nil
	r.userController = useragent.New[RunRequest, RunResult](userAgentMode(r.ConfigSnapshot()))
	r.userController.Bind(useragent.Classic, useragent.EngineFunc[RunRequest, RunResult](func(ctx context.Context, req RunRequest) (RunResult, error) {
		defer r.BeginUserCapture()()
		r.classicTurns.Add(1)
		defer r.classicTurns.Add(1)
		return r.runOwned(ctx, req)
	}))
	r.tools = r.executionTools(r.tools)
	return nil
}

func userAgentMode(cfg Config) useragent.Mode {
	switch cfg.InputModeOrDefault() {
	case "skydive":
		return useragent.Skydive
	case "realtime":
		return useragent.Realtime
	}
	return useragent.Classic
}

func (r *Runtime) SelectUserAgentMode(ctx context.Context, cfg Config) error {
	finish, err := r.PrepareUserAgentMode(ctx, cfg)
	if err != nil {
		return err
	}
	finish(true)
	return nil
}

func (r *Runtime) PrepareUserAgentMode(ctx context.Context, cfg Config) (func(bool), error) {
	if r.userController == nil {
		return func(bool) {}, nil
	}
	return r.userController.PrepareMode(ctx, userAgentMode(cfg))
}

// ClassicTurnActivity lets the report loop notice even a typed turn that
// finishes between ticks. The controller admits just one turn at a time.
func (r *Runtime) ClassicTurnActivity() (completed uint64, active bool) {
	turns := r.classicTurns.Load()
	return turns / 2, turns%2 != 0
}

// AppendUserTaskNotice waits for foreground admission, then validates the
// existing task snapshot before projecting it into the shared conversation.
func (r *Runtime) AppendUserTaskNotice(ctx context.Context, tasks *agenttask.Manager, task agenttask.Task, content string, publish func()) (bool, error) {
	unlock, err := r.lockRun(ctx)
	if err != nil {
		return false, err
	}
	defer unlock()
	return tasks.CommitTaskUpdate(task, func() error {
		if r.contextManager == nil {
			r.contextManager, err = r.initializeContextManager(r.ConfigSnapshot(), r.getSystemPrompt())
			if err != nil {
				return err
			}
		}
		if err := r.contextManager.AppendMessage(messages.Message{Role: messages.MessageRoleNotice, Content: content}); err != nil {
			return err
		}
		if publish != nil {
			publish()
		}
		return nil
	})
}

func validWorkerTaskID(taskID string) bool {
	return taskID != "" && filepath.Base(taskID) == taskID && taskID != "." && taskID != ".." && !strings.ContainsAny(taskID, `/\`)
}

func (r *Runtime) workerFolder(taskID string) string {
	return filepath.Join(r.ConfigSnapshot().ConfigDir, "sessions", "workers", taskID)
}

func (r *Runtime) WorkerSessionID(taskID string) string {
	return contextmanager.CurrentSessionID(r.workerFolder(taskID))
}

// workerTranscript returns a task's saved messages without the system prompt.
func (r *Runtime) workerTranscript(taskID string) []messages.Message {
	if !validWorkerTaskID(taskID) || r.WorkerSessionID(taskID) == "" {
		return nil
	}
	manager, err := contextmanager.LoadContextManagerFromCurrentSession(r.workerFolder(taskID))
	if err != nil {
		if r.logger != nil {
			r.logger.Warn("load conversation of task %s: %v", taskID, err)
		}
		return nil
	}
	return slices.DeleteFunc(manager.MessageListDump().Messages, func(m messages.Message) bool {
		return m.Role == messages.MessageRoleSystem
	})
}

func (r *Runtime) saveWorkerTranscript(taskID string, list []messages.Message) error {
	if !validWorkerTaskID(taskID) {
		return errors.New("invalid Worker task ID")
	}
	folder := r.workerFolder(taskID)
	if err := os.MkdirAll(folder, 0700); err != nil {
		return err
	}
	return contextmanager.SaveMessageList(folder, list)
}

func (r *Runtime) UserAgentStreamIdentity() (string, uint64) {
	r.userConfigMu.RLock()
	id := r.userConversationID
	r.userConfigMu.RUnlock()
	return id, r.userEngineEpoch.Load()
}

func (r *Runtime) NextUserAgentEngineEpoch() uint64 { return r.userEngineEpoch.Add(1) }

func (r *Runtime) FinishWorker(taskID string) {
	r.workerCleanup.Add(1)
	go func() { defer r.workerCleanup.Done(); r.ReleaseWorker(taskID) }()
}

// SetWorkerTasks attaches the manager and its Classic foreground adapters.
func (r *Runtime) SetWorkerTasks(tasks *agenttask.Manager, classicTools ...langtools.Tool) {
	r.userConfigMu.Lock()
	defer r.userConfigMu.Unlock()
	r.workerTasks = tasks
	r.classicTaskTools = nil
	if tasks != nil {
		r.classicTaskTools = append([]langtools.Tool(nil), classicTools...)
	}
}
func (r *Runtime) WorkerTasks() *agenttask.Manager {
	if r == nil {
		return nil
	}
	r.userConfigMu.RLock()
	defer r.userConfigMu.RUnlock()
	return r.workerTasks
}

// RunWorker isolates task history and cancellation without constructing a
// second service container. Goal changes keep the same execution session;
// unrelated tasks never inherit it. The scheduler still owns serialization.
//
// Recap and background work run in an in-memory conversation and do not take
// the Worker lane, which serializes device work. Only GUI work, or a request
// without a Worker definition, gets an execution session.
func (r *Runtime) RunWorker(ctx context.Context, taskID string, req RunRequest) (RunResult, error) {
	if req.Worker != nil && !req.Worker.Silent && req.Worker.Kind != agenttask.KindRecap {
		req.onWorkerTurn = func(turn workerProgressTurn) { r.workerProgress.set(taskID, turn) }
		defer r.workerProgress.retain(taskID)
	}
	resume := req.Worker != nil && req.Worker.Resume != nil
	if task := req.Worker; resume && len(r.workerTranscript(task.Resume.TaskID)) == 0 {
		resume = false
		// The conversation is gone, so the answer needs its goal back.
		req.Input = task.Prompt + "\n\n" + req.Input
		req.Turn = NewTextTurnInput(req.Input, nil)
	}
	if task := req.Worker; task != nil && (task.Kind == agenttask.KindRecap || task.Kind == agenttask.KindBackground) {
		req.Input = taskInput(req.Input, task.Material)
		req.Turn = NewTextTurnInput(req.Input, nil)
		req.MaxTokens = task.MaxTokens
		req.StreamScope.TaskID = taskID
		return r.runWorker(ctx, req)
	}
	if !validWorkerTaskID(taskID) {
		return RunResult{}, errors.New("invalid Worker task ID")
	}
	unlock, err := r.devicePermission.acquire(ctx, taskID)
	if err != nil {
		return RunResult{}, err
	}
	defer unlock()
	r.workerOperations.RLock()
	defer r.workerOperations.RUnlock()
	r.workerSessionsMu.Lock()
	if r.workerSessions == nil {
		r.workerSessions = make(map[string]*Runtime)
	}
	worker := r.workerSessions[taskID]
	resumed := worker != nil
	if worker == nil {
		var err error
		worker, err = r.newWorkerExecution(taskID)
		if err != nil {
			r.workerSessionsMu.Unlock()
			return RunResult{}, err
		}
		if resume {
			if err := r.resumeWorkerConversation(worker, req.Worker.Resume.TaskID); err != nil {
				r.workerSessionsMu.Unlock()
				return RunResult{}, err
			}
		}
		r.workerSessions[taskID] = worker
	}
	// A rerun can retain its model/context, but must use the current device backends.
	worker.tools = worker.executionTools(r.toolSnapshot())
	live := r.ConfigSnapshot()
	worker.configMu.Lock()
	worker.config.HID, worker.config.Device, worker.config.Audio, worker.config.Search = live.HID, live.Device, live.Audio, live.Search
	worker.configMu.Unlock()
	r.workerSessionsMu.Unlock()
	if r.logger != nil && req.Worker != nil {
		r.logger.Info("worker run: task=%s kind=%s conversation=%s resumed=%t tools=%d",
			taskID, req.Worker.Kind, filepath.Base(worker.executionFolder), resumed, len(req.Worker.Tools))
	}
	result, err := worker.runOwned(ctx, req)
	return result, err
}

// Both kinds resume the recorded conversation. Only GUI work may use the
// device, and it owns the device for the entire occurrence.
func (r *Runtime) runScheduledWorker(ctx context.Context, routine routines.Routine, prompt string) (RunResult, error) {
	switch routine.Kind {
	case agenttask.KindGUI:
		unlock, err := r.devicePermission.acquire(ctx, routine.ID)
		if err != nil {
			return RunResult{}, err
		}
		defer unlock()
	case agenttask.KindBackground:
		if err := ctx.Err(); err != nil {
			return RunResult{}, err
		}
	default:
		return RunResult{}, fmt.Errorf("unsupported schedule kind %q", routine.Kind)
	}
	r.workerOperations.RLock()
	defer r.workerOperations.RUnlock()
	cfg := r.ConfigSnapshot()
	var source string
	folders := []string{filepath.Join(cfg.ConfigDir, "sessions", "user"), filepath.Join(cfg.ConfigDir, "sessions", "backend")}
	workers, err := filepath.Glob(filepath.Join(cfg.ConfigDir, "sessions", "workers", "*"))
	if err != nil {
		return RunResult{}, err
	}
	folders = append(folders, workers...)
	for _, folder := range folders {
		if strings.HasPrefix(filepath.Base(folder), ".") {
			continue
		}
		matches, err := contextmanager.CurrentSessionHasAncestor(folder, routine.SessionID)
		if err != nil {
			return RunResult{}, err
		}
		if matches {
			source = folder
			break
		}
	}
	if source == "" {
		return RunResult{}, errors.New("scheduled task session was cleared or replaced; reschedule it in the current conversation")
	}
	worker, err := r.newWorkerExecution("scheduled-" + routine.ID)
	if err != nil {
		return RunResult{}, err
	}
	if err := worker.adoptConversation(source); err != nil {
		return RunResult{}, err
	}
	// As with FinishWorker, do not hold device permission during reflection.
	defer r.workerCleanup.Go(worker.drainWorker)
	// Use the same prompt and tools as delegated work, but run against the
	// durable copy rather than a fresh in-memory background conversation.
	task := worker.TaskRequest(routine.Kind, prompt)
	worker.executionKind = task.Kind
	if r.logger != nil {
		r.logger.Info("scheduled worker run: task=%s kind=%s", routine.ID, task.Kind)
	}
	return worker.runOwned(ctx, RunRequest{Worker: &task, Input: prompt, WaitForIdle: true, ResumeSessionID: routine.SessionID, AsyncEpisodeMaintenance: true})
}

// adoptConversation continues from a copy of the source conversation.
func (r *Runtime) adoptConversation(source string) error {
	if contextmanager.CurrentSessionID(r.executionFolder) == "" {
		if err := installConversationCopy(source, r.executionFolder); err != nil {
			return err
		}
	}
	return recordConversationIdentity(r.executionFolder, r.executionIdentity)
}

func (r *Runtime) resumeWorkerConversation(worker *Runtime, taskID string) error {
	if !validWorkerTaskID(taskID) || r.WorkerSessionID(taskID) == "" {
		return nil
	}
	return worker.adoptConversation(r.workerFolder(taskID))
}

func (r *Runtime) newWorkerExecution(taskID string) (*Runtime, error) {
	if !validWorkerTaskID(taskID) {
		return nil, errors.New("invalid Worker task ID")
	}
	cfg := r.ConfigSnapshot()
	folder := filepath.Join(cfg.ConfigDir, "sessions", "workers", taskID)
	if err := os.MkdirAll(folder, 0700); err != nil {
		return nil, err
	}
	var models model.Model = r.models
	if parent, ok := models.(*ModelManager); ok {
		manager := parent.forWorker(cfg.Model)
		manager.SetStorageMonitor(r.storageMonitor)
		manager.SetSessionIDProvider(func() string { return contextmanager.CurrentSessionID(folder) })
		models = manager
	}
	// A voice session may dispatch work without running the foreground model
	// loop first. Refresh the parent's skill index before taking the snapshot.
	if err := r.reloadSkillsIfDirty(); err != nil {
		return nil, err
	}
	skills := r.skills.Snapshot()
	worker := &Runtime{
		config: cfg, models: models, memories: r.memories, tools: r.toolSnapshot(),
		mcpClients: r.mcpClients, skills: skills, logger: r.logger,
		memoryPlane: r.memoryPlane, sessionManager: newMemoryManagerSessionManager(r.memories),
		stateManager: r.stateManager, phoneBridge: r.phoneBridge, storage: r.storage,
		storageMonitor: r.storageMonitor, screenState: &screen.ScreenState{},
		waitForWakeup: NewWaitForWakeupController(),
		runtimeID:     r.runtimeID, telemetrySessionID: uuid.NewString(),
		executionFolder: folder, executionIdentity: "worker:" + taskID,
	}
	worker.tools = worker.executionTools(worker.tools)
	worker.initRunGate()
	return worker, nil
}

// ReleaseWorker drops the task's execution session. It never closes
// shared Phone Bridge, tools, memory workers, logger, or storage services.
func (r *Runtime) ReleaseWorker(taskID string) {
	r.workerSessionsMu.Lock()
	worker := r.workerSessions[taskID]
	delete(r.workerSessions, taskID)
	r.workerSessionsMu.Unlock()
	if worker == nil {
		return
	}
	worker.Preempt()
	worker.drainWorker()
}

func (r *Runtime) drainWorker() {
	// Reflection checks the saved frames before starting its model timeout.
	// Allow time for both instead of canceling it at the usual 10s drain limit.
	timeout := runtimeEpisodeMaintenanceTimeout
	if r.utgReflectionRunning.Load() {
		timeout += conactReflectionTimeout
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	_ = r.episodeMaintenance.closeAndWait(ctx)
	_ = r.telemetryExports.closeAndWait(ctx)
}

func (r *Runtime) clearWorkerConversations() error {
	if r.userController == nil {
		return nil
	}
	r.workerOperations.Lock()
	defer r.workerOperations.Unlock()
	r.workerCleanup.Wait()
	folders, err := filepath.Glob(filepath.Join(r.ConfigSnapshot().ConfigDir, "sessions", "workers", "*"))
	if err != nil {
		return err
	}
	for _, folder := range folders {
		if err := contextmanager.ClearAllSessions(folder); err != nil {
			return err
		}
	}
	r.workerSessionsMu.Lock()
	r.workerSessions = nil
	r.workerSessionsMu.Unlock()
	r.workerProgress.clear()
	return nil
}

// Bind only tools that own execution state. Device and memory services remain shared.
func (r *Runtime) executionTools(shared *ToolSet) *ToolSet {
	if shared == nil {
		return nil
	}
	local := *shared
	local.tools = make(map[string]langtools.Tool, len(shared.tools))
	for name, tool := range shared.tools {
		local.tools[name] = tool
	}
	if _, ok := local.tools[toolWaitForWakeup]; ok {
		local.tools[toolWaitForWakeup] = NewWaitForWakeupTool(r.waitForWakeup)
	}
	if tool, ok := local.tools["schedule"].(*ScheduleTool); ok {
		bound := *tool
		bound.runtime = r
		local.tools["schedule"] = &bound
	}
	if _, ok := local.tools["recall_session_chunks"]; ok {
		folder := r.executionSessionFolder()
		configDir := r.ConfigSnapshot().ConfigDir
		store := NewMultiSessionChunkStore(folder, agentpath.ContextManagerSessionFolder(configDir))
		if r.userController != nil && folder == agentpath.UserContextManagerSessionFolder(configDir) {
			store.transcriptFolder = folder
		}
		local.tools["recall_session_chunks"] = NewRecallSessionChunksTool(store)
	}
	return &local
}
