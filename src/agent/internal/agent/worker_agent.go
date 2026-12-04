package agent

import (
	"context"
	"fmt"
	"time"

	"aico-agent/internal/agent/contextmanager"
	"aico-agent/internal/agent/messages"
	"aico-agent/internal/agent/model"
	"aico-agent/internal/agenttask"
	"github.com/tmc/langchaingo/chains"
	"github.com/tmc/langchaingo/llms"
	langtools "github.com/tmc/langchaingo/tools"
)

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

func (m *workerModel) generate(opts []llms.CallOption, call func([]llms.CallOption) (*llms.ContentResponse, error)) (*llms.ContentResponse, error) {
	for attempt := 0; attempt < 2; attempt++ {
		callOptions := opts
		if m.maxTokens > 0 {
			callOptions = append(callOptions, llms.WithMaxTokens(m.maxTokens*(attempt+1)))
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
				continue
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

func (r *Runtime) runWorker(ctx context.Context, req RunRequest) (RunResult, error) {
	m := r.models
	if m == nil {
		return RunResult{}, fmt.Errorf("worker model is unavailable")
	}
	task := req.Worker
	var registered []langtools.Tool
	for _, t := range task.Tools {
		if t.Implementation != nil {
			continue
		}
		// Registered runtime operations borrow the device. Producer-bound
		// operations carry their own resources and can run independently.
		unlock, err := r.lockRun(ctx)
		if err != nil {
			return RunResult{}, err
		}
		defer unlock()
		r.configOperations.RLock()
		defer r.configOperations.RUnlock()
		ctx = context.WithValue(ctx, deviceCLIRuntimeKey{}, r)
		registered = r.availableTools()
		break
	}
	tools, err := resolveWorkerTools(task.Tools, registered)
	if err != nil {
		return RunResult{}, err
	}
	var logf func(string, ...any)
	if r.logger != nil {
		logf = r.logger.Info
	}
	if req.UserActionHandler != nil {
		ctx = WithUserActionHandler(ctx, req.UserActionHandler)
	}
	input := req.Input
	cm := contextmanager.NewInMemory([]messages.Message{{Role: messages.MessageRoleSystem, Content: task.SystemPrompt}, {Role: messages.MessageRoleUser, Content: input}})
	tracked := &workerModel{Model: m, maxTokens: task.MaxTokens, logf: logf}
	iterations := task.MaxIterations
	if iterations <= 0 {
		iterations = r.ConfigSnapshot().MaxIterations
	}
	loop := AgentLoop{Model: tracked, Profile: RoleProfile{SystemPrompt: task.SystemPrompt, Tools: tools}, MaxIterations: effectiveMaxIterations(iterations), contextManager: cm}
	if !task.Silent && req.EventHandler != nil {
		loop.CallbacksHandler = &runtimeCallbackHandler{eventHandler: req.EventHandler, startTime: time.Now(), metrics: &RunMetrics{}}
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
		return RunResult{}, fmt.Errorf("worker stopped before completing the task: %s", answer)
	}
	return RunResult{Output: answer}, err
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
