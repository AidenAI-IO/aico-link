package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"aico-agent/internal/agent/contextmanager"
	"aico-agent/internal/agent/messages"
	"aico-agent/internal/agent/model"
	"aico-agent/internal/agenttask"
	"aico-agent/internal/stream"
	"github.com/google/uuid"
	"github.com/tmc/langchaingo/chains"
	"github.com/tmc/langchaingo/llms"
	langtools "github.com/tmc/langchaingo/tools"
)

// errWorkerIncomplete reports a run that ended without the model's final
// answer, such as an exhausted iteration budget.
var errWorkerIncomplete = errors.New("worker stopped before completing the task")

type workerModel struct {
	model.Model
	maxTokens int
	logf      func(string, ...any)
	steps     int
	usage     workerUsage
}

func (m *workerModel) GenerateContent(ctx context.Context, msgs []llms.MessageContent, opts ...llms.CallOption) (*llms.ContentResponse, error) {
	return m.generate(opts, func(options []llms.CallOption) (*llms.ContentResponse, error) {
		return m.Model.GenerateContent(ctx, msgs, options...)
	})
}

func (m *workerModel) GenerateContentFromMessageList(ctx context.Context, list []messages.Message, opts ...llms.CallOption) (*llms.ContentResponse, error) {
	return m.generate(opts, func(options []llms.CallOption) (*llms.ContentResponse, error) {
		return generateFromMessageList(ctx, m.Model, list, options...)
	})
}

// generate calls the model and retries a truncated reply once with more
// room.
func (m *workerModel) generate(opts []llms.CallOption, call func([]llms.CallOption) (*llms.ContentResponse, error)) (*llms.ContentResponse, error) {
	limit := m.maxTokens
	for attempt := 0; attempt < 2; attempt++ {
		callOptions := opts
		if limit > 0 {
			callOptions = append(callOptions, llms.WithMaxTokens(limit))
		}
		response, err := call(callOptions)
		if err != nil {
			return nil, err
		}
		usage := workerUsageFromResponse(response)
		m.usage.input += usage.input
		m.usage.cached += usage.cached
		m.usage.output += usage.output
		if response == nil || len(response.Choices) == 0 || response.Choices[0] == nil {
			return nil, fmt.Errorf("model returned no choice")
		}
		choice := response.Choices[0]
		if isOutputTruncatedStopReason(choice.StopReason) {
			if attempt == 0 {
				if next := m.retryLimit(limit, usage.input); next > limit {
					limit = next
					continue
				}
			}
			return nil, errModelOutputTruncated
		}
		m.steps++
		if m.logf != nil {
			m.logf("agent step=%d tokens=in:%d/cached:%d/out:%d", m.steps, usage.input, usage.cached, usage.output)
		}

		return response, nil
	}
	return nil, errModelOutputTruncated
}

// retryLimit is the output limit for retrying a truncated reply: twice the
// limit, but no more than the context window leaves after the prompt the
// provider reported. With a known window but no reported prompt size the room
// is unknown, so there is no retry; a local estimate can undercount the
// provider's tokenizer and overflow the window. Without a limit or a known
// window it doubles. A result that is not larger means no retry fits.
func (m *workerModel) retryLimit(limit, promptTokens int) int {
	if limit <= 0 {
		return 0
	}
	window := m.Model.Spec().ContextWindow
	if window <= 0 {
		return 2 * limit
	}
	if promptTokens <= 0 {
		return 0
	}
	return min(2*limit, window-promptTokens)
}

// resolveWorkerTools preserves the producer's order and bindings. Device tools
// named by a producer are looked up in the current runtime catalog.
func resolveWorkerTools(definitions []agenttask.Tool, registered []langtools.Tool) ([]langtools.Tool, error) {
	var resolved []langtools.Tool
	for _, def := range definitions {
		impl := def.Implementation
		if impl == nil {
			for _, t := range registered {
				if t.Name() == def.Name() {
					impl = t
					break
				}
			}
			if impl == nil {
				return nil, fmt.Errorf("worker tool %q is unavailable", def.Name())
			}
		}
		resolved = append(resolved, impl)
	}
	return resolved, nil
}

// workerToolRequiresDevice reports whether a registered runtime tool touches
// exclusive device/GUI state and must serialize with the main device runtime.
// Aico playback uses a separate audio service, not the phone or GUI session.
func workerToolRequiresDevice(name string) bool {
	switch name {
	case toolAicoStatus, "audio_volume", "schedule", "recall_memory", "save_memory", "forget_memory",
		"recall_session_chunks", "recall_device_memory", "inspect_episode",
		"skill_list", "skill_read", "skill_manage", "skill_mark_used",
		"weather", "wikipedia", "web_scraper", "web_search", toolReadImage:
		return false
	default:
		return true
	}
}

func (r *Runtime) runWorker(ctx context.Context, req RunRequest) (result RunResult, runErr error) {
	task := req.Worker
	started := time.Now()
	visible := !task.Silent && task.Kind != agenttask.KindRecap
	var trace *recapTrace
	// Keep internal Feed and memory diagnostics in the existing trace directory.
	if !visible && (r.storageMonitor == nil || r.storageMonitor.AllowWrite(StorageCapabilityAgentLog)) {
		trace = startRecapTrace(r.ConfigSnapshot().ConfigDir, req.StreamScope.TaskID, task.Prompt, started, r.logger)
		if trace != nil {
			defer func() { trace.finish(result.Output, runErr) }()
		}
	}
	m := r.models
	// A config reload during the run applies to later runs; this one keeps a
	// single model with its matching spec and call options.
	if manager, ok := m.(*ModelManager); ok {
		m = manager.generation()
	}
	metrics := &RunMetrics{}
	var episode *EpisodeRecorder
	if task.Kind == agenttask.KindBackground && visible && r.memoryPlane != nil {
		historyID := task.HistoryID
		if historyID == "" {
			historyID = req.StreamScope.TaskID
		}
		episode = r.memoryPlane.NewEpisodeRecorder(MemoryRetrieveRequest{
			TaskID: historyID, TaskCreatedAt: req.TaskCreatedAt, Input: task.Prompt,
		}, MemoryContext{})
		if err := episode.Start(ctx); err != nil && r.logger != nil {
			r.logger.Warn("start background task episode: %v", err)
		}
		defer func() {
			metrics.TotalDuration = float64(time.Since(started).Milliseconds())
			result.EpisodeID = episode.ID()
			r.commitEpisodeBestEffort(episode, m, task.Prompt, result.Output, metrics, runErr, nil, nil, req.AsyncEpisodeMaintenance)
		}()
	}
	if m == nil {
		return RunResult{}, fmt.Errorf("worker model is unavailable")
	}
	var runEmitter *streamEventEmitter
	if visible && req.StreamSink != nil {
		runID := "run_" + uuid.NewString()
		runEmitter = newStreamEventEmitter(req.StreamSink, req.StreamScope, req.RequestID, runID, episode.ID())
		runEmitter.emit(context.Background(), stream.EventRunStarted, stream.VisibilityInternal,
			map[string]string{"episode_id": episode.ID()}, nil)
		defer func() {
			state := stream.TerminalCompleted
			if runErr != nil {
				state = stream.TerminalFailed
				if errors.Is(runErr, context.Canceled) || errors.Is(ctx.Err(), context.Canceled) {
					state = stream.TerminalCancelled
				}
			}
			runEmitter.emit(context.Background(), stream.EventRunTerminal, stream.VisibilityInternal,
				map[string]string{"state": string(state), "error": streamErrorString(runErr)}, nil)
		}()
	}
	var registered []langtools.Tool
	needsRegistered, needsDevice := false, false
	for _, t := range task.Tools {
		if t.Implementation != nil {
			continue
		}
		needsRegistered = true
		if workerToolRequiresDevice(t.Name()) {
			needsDevice = true
			break
		}
	}
	if needsDevice {
		// Device-bound registered tools share the Worker lane with GUI work,
		// and a hardware reload waits for them, as for any Worker.
		unlock, err := r.devicePermission.acquire(ctx, req.StreamScope.TaskID)
		if err != nil {
			return RunResult{}, err
		}
		defer unlock()
		r.workerOperations.RLock()
		defer r.workerOperations.RUnlock()
		ctx = context.WithValue(ctx, deviceCLIRuntimeKey{}, r)
		// Lock order is workerOperations -> configOperations: a hardware reload
		// waits for workers before taking configOperations, and device-bound
		// tools do not need configOperations because hardware cannot swap while
		// workerOperations is held.
		registered = r.availableTools()
	} else if needsRegistered {
		r.configOperations.RLock()
		registered = r.availableTools()
		r.configOperations.RUnlock()
	}
	tools, err := resolveWorkerTools(task.Tools, registered)
	if err != nil {
		return RunResult{}, err
	}
	var logf func(string, ...any)
	if r.logger != nil {
		logf = r.logger.Info
		logf("worker run: task=%s kind=%s conversation=in-memory tools=%d device=%t", req.StreamScope.TaskID, task.Kind, len(tools), needsDevice)
	}
	cfg := r.ConfigSnapshot()
	input := req.Input
	systemPrompt := task.SystemPrompt
	if visible {
		systemPrompt += "\n\n" + workerReportInstructions(task.AllowCommentary)
		systemPrompt, tools = withFinishTool(ctx, systemPrompt, tools)
	}
	conversation := []messages.Message{{Role: messages.MessageRoleSystem, Content: systemPrompt}}
	if task.HistoryID != "" {
		var prior []messages.Message
		if json.Unmarshal(task.HistoryTranscript, &prior) != nil || len(prior) == 0 {
			return RunResult{}, errors.New("missing task checkpoint")
		}
		conversation = append(conversation, prior...)
		input = "Continue the original task using the saved conversation. Do not repeat completed actions. Verify uncertain outcomes first; ask the user if you cannot verify."
	} else if task.Resume != nil {
		conversation = append(conversation, r.workerTranscript(task.Resume.TaskID)...)
	}
	cm := contextmanager.NewInMemory(append(conversation, messages.Message{Role: messages.MessageRoleUser, Content: input}))
	tracked := &workerModel{Model: m, maxTokens: task.MaxTokens, logf: logf}
	if episode != nil {
		tracked.Model = &usageTrackingModel{inner: m, metrics: metrics}
	}
	loop := AgentLoop{
		Model:             tracked,
		Profile:           RoleProfile{SystemPrompt: systemPrompt, Tools: tools, Worker: visible},
		MaxIterations:     effectiveWorkerMaxIterations(task.MaxIterations, cfg.MaxIterations),
		TerminationPolicy: NewTerminationPolicy(effectiveWorkerTerminationPolicy(cfg.TerminationPolicy, task.Timeout)),
		contextManager:    cm,
		Recorder:          episode,
	}
	if episode != nil && episode.store != nil && episode.startErr == nil {
		dir := episode.store.episodeDir(TaskEpisode{ID: episode.ID(), StartedAt: episode.startedAt.Format(time.RFC3339Nano)})
		path := filepath.Join(dir, checkpointName)
		loop.beforeWorkerTool = func() error {
			err := os.Remove(path)
			if os.IsNotExist(err) {
				return nil
			}
			return err
		}
		loop.afterWorkerTool = func() {
			list := cm.MessageListDump().Messages
			if len(list) > 0 && list[0].Role == messages.MessageRoleSystem {
				list = list[1:]
			}
			data, err := json.Marshal(list)
			if err == nil {
				err = writeFileAtomic(path, data, 0600)
			}
			if err != nil && r.logger != nil {
				r.logger.Warn("save task checkpoint: %v", err)
			}
		}
		loop.afterWorkerTool()
		defer func() {
			if runErr == nil {
				_ = os.Remove(path)
			}
		}()
	}
	loop.onTakeover = func() {
		// The run lives in memory; keep its transcript for the user's answer.
		if err := r.saveWorkerTranscript(req.StreamScope.TaskID, cm.MessageListDump().Messages); err != nil && r.logger != nil {
			r.logger.Warn("save conversation of task %s: %v", req.StreamScope.TaskID, err)
		}
	}
	var recorder rejectionRecorder
	for _, tool := range tools {
		if r, ok := tool.(rejectionRecorder); ok {
			recorder = r
			break
		}
	}
	if recorder != nil || trace != nil {
		// Observe pre-call rejections (such as invalid JSON caught by
		// ValidateInput) and dropped sibling calls even when Tool.Call never
		// runs.
		loop.ToolResultObserver = func(callCtx context.Context, call ToolCall, result ToolResult) {
			if trace != nil {
				trace.toolResult(call, result)
			}
			if recorder == nil {
				return
			}
			if unexecutedToolCalls(callCtx) > 0 {
				recorder.recordRejectedCall("")
			}
			if result.IsError() {
				recorder.recordRejectedCall(call.Spec.Name)
			}
		}
	}
	if visible && (episode != nil || req.EventHandler != nil || runEmitter != nil) {
		loop.CallbacksHandler = &runtimeCallbackHandler{
			eventHandler:  req.EventHandler,
			streamEmitter: runEmitter,
			episode:       episode,
			episodeID:     episode.ID(),
			startTime:     started,
			metrics:       &RunMetrics{},
		}
	}
	if contextWindow := m.Spec().ContextWindow; contextWindow > 0 {
		maxResponseTokens := workerOutputReservation(m, cfg, task.MaxTokens)
		if usableInputBudget := toolResultUsableInputBudget(contextWindow, maxResponseTokens); usableInputBudget > 0 {
			contextCompactor := newRunCompactor(cfg, m, tracked, metrics, nil)
			contextBudget := newRunContextBudget(r, cfg, contextCompactor, nil, usableInputBudget, contextWindow)
			contextBudget.ephemeral = true
			loop.ContextBudgetGuard = contextBudget.guard
			if contextBudget.thresholdCompactionEnabled() {
				loop.ContextCompactionTrigger = contextBudget.compactionTrigger
				loop.ContextThresholdCompaction = contextBudget.compactAtThreshold
			}
			loop.ContextOverflowRecovery = contextBudget.recoverOverflow
		}
	}
	opts := m.CallOptions()
	if task.MaxTokens > 0 {
		opts = append(opts, chains.WithMaxTokens(task.MaxTokens))
	}
	answer, completed, err := req.runAgentSession(ctx, loop, m, input, opts...)
	if logf != nil {
		logf("worker steps=%d tokens=in:%d/cached:%d/out:%d", tracked.steps, tracked.usage.input, tracked.usage.cached, tracked.usage.output)
	}
	if err == nil {
		err = ctx.Err()
	}
	// A task whose own execution timeout expired while the model was working
	// (not due to retried provider outages) counts as incomplete work.
	if errors.Is(context.Cause(ctx), agenttask.ErrTaskTimeout) && errors.Is(err, context.DeadlineExceeded) && !errors.Is(err, errProviderOutage) {
		return RunResult{}, fmt.Errorf("%w: the task ran out of time: %w", errWorkerIncomplete, err)
	}
	if !completed && err == nil {
		return RunResult{}, fmt.Errorf("%w: %s", errWorkerIncomplete, answer)
	}
	return RunResult{Output: answer}, err
}

// workerOutputReservation is the output budget a worker run reserves: the
// task's own limit, or else the response limit of the model generation the run
// pinned, so a reload during the run cannot shrink it below what the pinned
// model's requests may use.
func workerOutputReservation(m model.Model, live Config, taskMaxTokens int) int {
	if taskMaxTokens > 0 {
		return taskMaxTokens
	}
	modelCfg := live.Model
	if manager, ok := m.(*ModelManager); ok {
		modelCfg = manager.config
	}
	if modelCfg.MaxResponseTokens > 0 {
		return modelCfg.MaxResponseTokens
	}
	return defaultOutputReservation(m.Spec())
}

type workerUsage struct {
	input  int
	cached int
	output int
}

func workerUsageFromResponse(resp *llms.ContentResponse) workerUsage {
	if resp == nil || len(resp.Choices) == 0 || resp.Choices[0] == nil {
		return workerUsage{}
	}
	info := resp.Choices[0].GenerationInfo
	if len(info) == 0 {
		return workerUsage{}
	}
	var u workerUsage
	if parsed := messages.UsageFromGenerationInfo(info); parsed != nil {
		u.input = parsed.InputTokens
		u.output = parsed.OutputTokens
	}
	for _, key := range []string{"cached_tokens", "cache_read_input_tokens", "cached_prompt_tokens"} {
		if n, ok := workerUsageInt(info[key]); ok && n > 0 {
			u.cached = n
			break
		}
	}
	return u
}

func workerUsageInt(value any) (int, bool) {
	switch v := value.(type) {
	case int:
		return v, true
	case int32:
		return int(v), true
	case int64:
		return int(v), true
	case float64:
		return int(v), true
	case float32:
		return int(v), true
	default:
		return 0, false
	}
}
