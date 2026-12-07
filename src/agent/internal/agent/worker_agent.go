package agent

import (
	"context"
	"errors"
	"fmt"
	"time"

	"aico-agent/internal/agent/compactor"
	"aico-agent/internal/agent/contextmanager"
	"aico-agent/internal/agent/messages"
	"aico-agent/internal/agent/model"
	"aico-agent/internal/agent/tokencounter"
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
	return m.generate(opts, tokencounter.EstimateLLMMessageListTokens(msgs), func(options []llms.CallOption) (*llms.ContentResponse, error) {
		return m.Model.GenerateContent(ctx, msgs, options...)
	})
}

func (m *workerModel) GenerateContentFromMessageList(ctx context.Context, list []messages.Message, opts ...llms.CallOption) (*llms.ContentResponse, error) {
	return m.generate(opts, tokencounter.EstimateMessagesTokens(list), func(options []llms.CallOption) (*llms.ContentResponse, error) {
		return generateFromMessageList(ctx, m.Model, list, options...)
	})
}

// generate calls the model and retries a truncated reply once with more
// room. messageTokens estimates the request's messages, for providers that
// report no prompt usage.
func (m *workerModel) generate(opts []llms.CallOption, messageTokens int, call func([]llms.CallOption) (*llms.ContentResponse, error)) (*llms.ContentResponse, error) {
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
				promptTokens := usage.input
				if promptTokens <= 0 {
					var options llms.CallOptions
					for _, option := range opts {
						if option != nil {
							option(&options)
						}
					}
					promptTokens = messageTokens + tokencounter.EstimateToolSchemaTokens(options)
				}
				if next := m.retryLimit(limit, promptTokens); next > limit {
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
// limit, but no more than the context window leaves after the prompt. Without
// a limit or a known window it doubles; a result that is not larger means no
// retry fits.
func (m *workerModel) retryLimit(limit, promptTokens int) int {
	if limit <= 0 {
		return 0
	}
	next := 2 * limit
	if window := m.Model.Spec().ContextWindow; window > 0 && promptTokens > 0 {
		next = min(next, window-promptTokens)
	}
	return next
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
// Pure read-only, memory, skill, web, and handoff tools can run concurrently.
func workerToolRequiresDevice(name string) bool {
	switch name {
	case "recall_memory", "save_memory", "forget_memory",
		"recall_session_chunks", "recall_device_memory", "inspect_episode",
		"skill_list", "skill_read", "skill_manage", "skill_mark_used",
		"weather", "wikipedia", "web_scraper", "web_search",
		"request_user_action":
		return false
	default:
		return true
	}
}

func (r *Runtime) runWorker(ctx context.Context, req RunRequest) (result RunResult, runErr error) {
	m := r.models
	if m == nil {
		return RunResult{}, fmt.Errorf("worker model is unavailable")
	}
	// A config reload during the run applies to later runs; this one keeps a
	// single model with its matching spec and call options.
	if manager, ok := m.(*ModelManager); ok {
		m = manager.generation()
	}
	task := req.Worker
	var runEmitter *streamEventEmitter
	if !task.Silent && req.StreamSink != nil {
		runID := "run_" + uuid.NewString()
		runEmitter = newStreamEventEmitter(req.StreamSink, req.StreamScope, req.RequestID, runID, "")
		runEmitter.emit(context.Background(), stream.EventRunStarted, stream.VisibilityInternal,
			map[string]string{"episode_id": ""}, nil)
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
		unlock, err := r.lockWorkerExecution(ctx)
		if err != nil {
			return RunResult{}, err
		}
		defer unlock()
		r.workerOperations.RLock()
		defer r.workerOperations.RUnlock()
		ctx = context.WithValue(ctx, deviceCLIRuntimeKey{}, r)
		r.configOperations.RLock()
		registered = r.availableTools()
		r.configOperations.RUnlock()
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
	if req.UserActionHandler != nil {
		ctx = WithUserActionHandler(ctx, req.UserActionHandler)
	}
	cfg := r.ConfigSnapshot()
	input := req.Input
	cm := contextmanager.NewInMemory([]messages.Message{{Role: messages.MessageRoleSystem, Content: task.SystemPrompt}, {Role: messages.MessageRoleUser, Content: input}})
	tracked := &workerModel{Model: m, maxTokens: task.MaxTokens, logf: logf}
	iterations := task.MaxIterations
	if iterations <= 0 {
		iterations = cfg.MaxIterations
	}
	loop := AgentLoop{Model: tracked, Profile: RoleProfile{SystemPrompt: task.SystemPrompt, Tools: tools}, MaxIterations: effectiveMaxIterations(iterations), contextManager: cm}
	if !task.Silent && (req.EventHandler != nil || runEmitter != nil) {
		loop.CallbacksHandler = &runtimeCallbackHandler{
			eventHandler:  req.EventHandler,
			streamEmitter: runEmitter,
			startTime:     time.Now(),
			metrics:       &RunMetrics{},
		}
	}
	if contextWindow := m.Spec().ContextWindow; contextWindow > 0 {
		maxResponseTokens := workerOutputReservation(m, cfg, task.MaxTokens)
		if usableInputBudget := toolResultUsableInputBudget(contextWindow, maxResponseTokens); usableInputBudget > 0 {
			contextCompactor := compactor.NewCompactor(compactor.DefaultProtectRule, tracked)
			if location, _, tzErr := loadConfiguredTimezone(cfg.TimezoneOrDefault()); tzErr == nil {
				contextCompactor.Location = location
			}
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
	answer, completed, err := req.runAgentSession(ctx, loop, input, opts...)
	if logf != nil {
		logf("worker steps=%d tokens=in:%d/cached:%d/out:%d", tracked.steps, tracked.usage.input, tracked.usage.cached, tracked.usage.output)
	}
	if err == nil {
		err = ctx.Err()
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
