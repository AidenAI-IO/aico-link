package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"aico-agent/internal/agent/contextmanager"
	"aico-agent/internal/agent/executor"
	"aico-agent/internal/agent/messages"
	"aico-agent/internal/agent/model"
	"aico-agent/internal/agent/screen"
	"aico-agent/internal/agenttask"
	"aico-agent/internal/logging"
	"aico-agent/internal/util"

	"github.com/google/uuid"
	"github.com/tmc/langchaingo/agents"
	"github.com/tmc/langchaingo/callbacks"
	"github.com/tmc/langchaingo/chains"
	"github.com/tmc/langchaingo/llms"
	"github.com/tmc/langchaingo/schema"
	langtools "github.com/tmc/langchaingo/tools"
)

const agentLoopOutputKey = "output"

var errSteerInterruptToolCancel = errors.New("steer interrupt tool cancel")

// errModelOutputTruncated marks a model turn that hit its output token ceiling
// (typically while reasoning) before producing a reply or a tool call.
var errModelOutputTruncated = errors.New("model output truncated before a reply or action")

// isEmptyModelTurn reports a response choice with neither visible text nor a
// tool call. Such a turn must never enter the conversation history: providers
// such as DeepSeek reject a replayed assistant message that has neither content
// nor tool_calls, which would fail every later request in the conversation.
func isEmptyModelTurn(choice llms.ContentChoice) bool {
	return strings.TrimSpace(choice.Content) == "" && len(choice.ToolCalls) == 0 && choice.FuncCall == nil
}

// maxEmptyModelTurnRetries bounds how many consecutive empty model turns one
// run retries before failing. Some providers occasionally end a turn with
// finish_reason=stop and no text or tool call; asking again usually recovers.
const maxEmptyModelTurnRetries = 1

const emptyModelTurnRetryNotice = "Your previous response was empty: it contained no text and no tool call. Continue the current task from the latest observation: call the next tool, or give the final answer if the task is complete."

// runIterationState carries per-run recovery bookkeeping across iterations.
type runIterationState struct {
	contextOverflowRecoveryUsed bool
	emptyTurnRetries            int
	workerProgressReminded      bool
}

// noReturnError wraps agents.ErrAgentNoReturn with which case produced it and
// the model's own report of the turn, so a failed run says why it stopped.
func noReturnError(reason string, choice *llms.ContentChoice, iteration int) error {
	return fmt.Errorf("%w: %s (%s iteration=%d)", agents.ErrAgentNoReturn, reason, describeModelTurn(choice), iteration)
}

// describeModelTurn summarizes the provider-reported shape of a model turn for
// logs and errors.
func describeModelTurn(choice *llms.ContentChoice) string {
	if choice == nil {
		return "choice=nil"
	}
	parts := []string{fmt.Sprintf("finish_reason=%q", strings.TrimSpace(choice.StopReason))}
	if native, ok := choice.GenerationInfo["llm_native_finish_reason"].(string); ok && native != "" {
		parts = append(parts, fmt.Sprintf("native_finish_reason=%q", native))
	}
	for _, key := range []string{"completion_tokens", "reasoning_tokens"} {
		if value, ok := util.UsageMetricInt(choice.GenerationInfo[key]); ok {
			parts = append(parts, fmt.Sprintf("%s=%d", key, value))
		}
	}
	parts = append(parts,
		fmt.Sprintf("content_chars=%d", len(strings.TrimSpace(choice.Content))),
		fmt.Sprintf("reasoning_chars=%d", len(choice.ReasoningContent)),
		fmt.Sprintf("tool_calls=%d", len(choice.ToolCalls)),
	)
	if id, ok := choice.GenerationInfo["llm_response_id"].(string); ok && id != "" {
		parts = append(parts, "response_id="+id)
	}
	return strings.Join(parts, " ")
}

// absorbTruncatedThinkingBlock moves a trailing unclosed thinking block into
// ReasoningContent when the model hit its output limit, keeping any visible
// text before it. normalizeTaggedThinkingText keeps such a block visible because
// it cannot tell truncation apart from a stray tag; the stop reason can. This
// matches taggedThinkingStream.Finish, so streamed and final output agree.
func absorbTruncatedThinkingBlock(choice *llms.ContentChoice) {
	if choice == nil || len(choice.ToolCalls) > 0 || choice.FuncCall != nil || !isOutputTruncatedStopReason(choice.StopReason) {
		return
	}
	visible, reasoning, ok := splitUnclosedThinking(choice.Content)
	if !ok {
		return
	}
	choice.Content = visible
	if reasoning != "" {
		if choice.ReasoningContent != "" {
			choice.ReasoningContent += "\n"
		}
		choice.ReasoningContent += reasoning
	}
}

type ContextBudgetGuard func(context.Context, *contextmanager.ContextManager, llms.CallOptions) (*contextmanager.ContextManager, bool, error)

type iterationOutcome uint8

const (
	iterationContinue iterationOutcome = iota
	iterationDone
	iterationRestartBudget
	iterationUncharged
)

type AgentLoop struct {
	firstStep      *agenttask.DeviceStep
	deferredRecall func() string
	// onTakeover runs before a run hands over to the user.
	onTakeover func()
	// A checkpoint must never predate an accepted steer or an unresolved tool.
	// Invalidation reports whether the run was resumable before the change.
	invalidateCheckpoint func() (bool, error)
	saveCheckpoint       func()
	verifyOnly           bool
	loopReview           *workerLoopReview
	// VerifyModel handles read-only post-action verification turns for single
	// preplanned voice inputs (verifyOnly=true) with minimized reasoning.
	VerifyModel llms.Model
	// True when the model supplied a final answer within the run budget.
	modelCompleted   bool
	Model            model.Model
	Profile          RoleProfile
	SteerRecorder    steerConversationRecorder
	CallbacksHandler callbacks.Handler
	MaxIterations    int
	Recorder         *EpisodeRecorder
	SteerInterrupt   func() <-chan struct{}
	SteerProvider    func(context.Context) (RunSteerMessage, bool)
	// FinalSteerProvider is consulted when the loop is about to return. It
	// either consumes a queued steer or closes the request's steer window, so
	// no instruction is accepted after the last check. Without it the loop
	// falls back to SteerProvider.
	FinalSteerProvider         func(context.Context) (RunSteerMessage, bool)
	SteerWaiter                func(context.Context) (RunSteerMessage, bool, error)
	TerminationPolicy          *TerminationPolicy
	DevicePlatform             string
	ScreenState                *screen.ScreenState
	PointerMode                string
	ToolResultObserver         ToolResultObserver
	ToolResultPolicy           ToolResultPolicy
	ContextCompactionTrigger   int
	ContextThresholdCompaction func(context.Context, *contextmanager.ContextManager) (*contextmanager.ContextManager, bool, error)
	ContextBudgetGuard         ContextBudgetGuard
	ContextOverflowRecovery    func(context.Context, *contextmanager.ContextManager) (*contextmanager.ContextManager, bool, error)
	toolExecutionHookFactory   func() toolExecutionHookHandler
	conactToolNames            []string // nil exposes all run-local ConAct tools.
	conact                     *conactRun
	contextManager             *contextmanager.ContextManager
	onWorkerRequest            func(*executor.LLMExecutor, []llms.CallOption)
	notices                    *runNotices
}

func NewAgentLoop(
	model model.Model,
	profile RoleProfile,
	maxIterations int,
	callbacksHandler callbacks.Handler,
	recorder *EpisodeRecorder,
	contextManager *contextmanager.ContextManager,
) *AgentLoop {
	if contextManager == nil {
		logging.Fatalf("agent", "agent_loop", "context manager is nil")
	}
	return &AgentLoop{
		Model:            model,
		Profile:          profile,
		CallbacksHandler: callbacksHandler,
		MaxIterations:    maxIterations,
		Recorder:         recorder,
		ToolResultPolicy: NewToolResultPolicy(),
		contextManager:   contextManager,
	}
}

// runAgentSession starts a fresh loop with the task's control hooks. The
// caller supplies the model, transcript, and tools bound to this session.
func (req RunRequest) runAgentSession(ctx context.Context, loop AgentLoop, workerModel llms.Model, input string, options ...chains.ChainCallOption) (string, bool, error) {
	loop.ToolResultPolicy = NewToolResultPolicy()
	loop.SteerInterrupt = req.SteerInterrupt
	loop.SteerProvider = req.SteerProvider
	loop.FinalSteerProvider = req.FinalSteerProvider
	loop.SteerWaiter = req.SteerWaiter
	if task := req.Worker; task != nil && !task.Silent && task.Kind != agenttask.KindRecap &&
		workerModel != nil && loop.loopGuardPolicy().cfg.enabled() {
		loop.loopReview = &workerLoopReview{model: workerModel}
		loop.loopReview.resetGoal(task.Prompt)
	}
	if req.Worker != nil && req.Worker.Kind == agenttask.KindGUI {
		loop.firstStep = req.Worker.FirstStep
		loop.deferredRecall = req.deferredRecall
	}
	if req.onWorkerTurn != nil {
		loop.onWorkerRequest = func(exec *executor.LLMExecutor, opts []llms.CallOption) {
			req.onWorkerTurn(newWorkerProgressTurn(workerModel, exec.ForkMessages(), opts))
		}
	}
	answer, err := loop.Run(ctx, input, options...)
	return answer, loop.modelCompleted, err
}

func (l *AgentLoop) Run(ctx context.Context, input string, options ...chains.ChainCallOption) (answer string, runErr error) {
	l.modelCompleted = false
	if l.notices == nil {
		l.notices = &runNotices{manager: func() *contextmanager.ContextManager { return l.contextManager }}
		defer func() { l.notices = nil }()
		defer l.notices.finishOnReturn(ctx, &runErr)
	}
	agentTools := l.Profile.Tools
	var transforms []executor.OutboundMessageTransform
	if ctx.Value(deviceCLIRuntimeKey{}) == nil && hasVisualTools(agentTools) && IsAnthropicModel(l.Model.Spec().Provider, l.Model.Spec().Name) {
		frames := newVisualCoordinates(l.ScreenState)
		transforms = append(transforms, frames)
		agentTools = frames.wrap(agentTools)
	}
	llmExecutor := executor.NewLLMExecutor(l.Model, l.contextManager, transforms...)
	if l.conact != nil {
		l.conact.rebase(l.contextManager)
		extraTools := l.conact.tools(llmExecutor)
		if l.conactToolNames != nil {
			extraTools = filterNamedTools(extraTools, l.conactToolNames)
		}
		agentTools = append(append([]langtools.Tool(nil), agentTools...), extraTools...)
	}
	toolSpecs := NewToolSpecs(agentTools)
	parser := &FunctionAgent{
		Tools:     agentTools,
		OutputKey: agentLoopOutputKey,
	}
	callOptions := chains.GetLLMCallOptions(options...)
	if handler, ok := l.CallbacksHandler.(streamingReasoningHandler); ok && handler.StreamingReasoningEnabled() {
		callOptions = append(callOptions, llms.WithStreamingReasoningFunc(func(ctx context.Context, reasoningChunk, _ []byte) error {
			handler.HandleStreamingReasoning(ctx, reasoningChunk)
			return nil
		}))
	}
	var toolExecutionHooks toolExecutionHookHandler
	if l.toolExecutionHookFactory != nil {
		toolExecutionHooks = l.toolExecutionHookFactory()
	}
	policy := l.loopGuardPolicy()
	state := &runIterationState{}

	iteration := 0
	return runAgentTurns(ctx, l.MaxIterations, func(used int) (string, iterationOutcome, error) {
		if decision := policy.CheckBeforeIteration(ctx, used+1, l.MaxIterations); decision.Stop {
			return l.stopWithSteerCheck(ctx, llmExecutor, policy, decision)
		}
		iteration++
		return l.runIteration(ctx, iteration, callOptions, llmExecutor, parser, toolSpecs, toolExecutionHooks, policy, state)
	}, func() (string, iterationOutcome, error) {
		return l.stopWithSteerCheck(ctx, llmExecutor, policy, policy.BudgetExhausted("max_iterations budget exhausted"))
	})
}

// runAgentTurns drives model/tool turns for any worker. A turn owns the wire
// protocol and its scoped tools. The driver owns cancellation and the budget.
func runAgentTurns(ctx context.Context, limit int, turn func(int) (string, iterationOutcome, error), exhausted func() (string, iterationOutcome, error)) (string, error) {
	for used := 0; ; {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		var answer string
		var outcome iterationOutcome
		var err error
		if used >= limit {
			answer, outcome, err = exhausted()
		} else {
			answer, outcome, err = turn(used)
		}
		if err != nil || outcome == iterationDone {
			return answer, err
		}
		switch outcome {
		case iterationRestartBudget:
			used = 0
		case iterationContinue:
			used++
		}
	}
}

func (l *AgentLoop) loopGuardPolicy() *TerminationPolicy {
	if l != nil && l.TerminationPolicy != nil {
		return l.TerminationPolicy
	}
	return NewTerminationPolicy(DefaultTerminationPolicyConfig())
}

func (l *AgentLoop) stopWithSteerCheck(ctx context.Context, executor *executor.LLMExecutor, policy *TerminationPolicy, decision TerminationDecision) (string, iterationOutcome, error) {
	// Check for pending steer before terminating (except for external cancellation)
	if decision.Reason != StopReasonExternal {
		if _, hasPending, err := l.consumeAndPersistFinalSteer(ctx, executor); err != nil {
			return "", iterationContinue, err
		} else if hasPending {
			policy.ResetForSteer()
			return "", iterationRestartBudget, nil
		}
	}
	answer, err := l.stopWithDecision(ctx, policy, decision)
	return answer, iterationDone, err
}

func (l *AgentLoop) runIteration(ctx context.Context, iteration int, callOptions []llms.CallOption, llmExecutor *executor.LLMExecutor, parser *FunctionAgent, toolSpecs *ToolSpecs, toolExecutionHooks toolExecutionHookHandler, policy *TerminationPolicy, state *runIterationState) (string, iterationOutcome, error) {
	iterationStartTime := time.Now()
	toolCallsInIteration := 0
	if l.Recorder != nil {
		l.Recorder.RecordEvent(TaskEpisodeEvent{
			Type: runEventIterationStart,
			Ts:   iterationStartTime.Format(time.RFC3339Nano),
			Metadata: map[string]interface{}{
				"iteration": iteration,
			},
		})
		defer func() {
			iterDuration := time.Since(iterationStartTime).Milliseconds()
			l.Recorder.RecordEvent(TaskEpisodeEvent{
				Type:       runEventIterationEnd,
				Ts:         time.Now().Format(time.RFC3339Nano),
				DurationMs: &iterDuration,
				Metadata: map[string]interface{}{
					"iteration":  iteration,
					"tool_calls": toolCallsInIteration,
				},
			})
		}()
	}

	// Problem 4: Check for pending steer before LLM call
	if _, hasPending, err := l.consumeAndPersistSteer(ctx, llmExecutor); err != nil {
		return "", iterationContinue, err
	} else if hasPending {
		policy.ResetForSteer()
		return "", iterationRestartBudget, nil
	}

	if l.conact != nil {
		if err := l.conact.fallback(llmExecutor.ContextManager()); err != nil {
			return "", iterationContinue, fmt.Errorf("ConAct screenshot fallback: %w", err)
		}
	}
	// Keep the tool definitions even after a planned input. Providers such as
	// Anthropic reject a history with tool_use blocks but no tools, and the
	// Worker may still need read-only observation. Inputs are guarded below.
	turnOptions := append([]llms.CallOption{}, callOptions...)
	turnOptions = append(turnOptions, llms.WithTools(parser.toolsAsLLM()))
	if l.loopReview != nil && l.loopReview.finalOnly {
		turnOptions = append(turnOptions, llms.WithToolChoice("none"))
	}
	if err := l.guardContextBudgetBeforeLLM(ctx, llmExecutor, turnOptions); err != nil {
		return "", iterationContinue, err
	}
	compacted, compactErr := l.compactContextBeforeLLM(ctx, llmExecutor, turnOptions)
	if compactErr != nil {
		return "", iterationContinue, compactErr
	}
	if compacted {
		// The summary changes the request; validate its budget again before
		// generation instead of assuming that every summary makes it smaller.
		if err := l.guardContextBudgetBeforeLLM(ctx, llmExecutor, turnOptions); err != nil {
			return "", iterationContinue, err
		}
	}

	// Problem 4: Support interrupting LLM call during generation
	llmCtx, llmCancel := context.WithCancelCause(ctx)
	defer llmCancel(nil)
	// Tag the call so the captured prompt becomes an `agent-response` generation
	// in the episode trace.
	llmCtx = withTelemetryRole(llmCtx, telemetryRoleAgent)

	if l.SteerInterrupt != nil {
		interruptCh := l.SteerInterrupt()
		if interruptCh != nil {
			done := make(chan struct{})
			go func() {
				select {
				case <-interruptCh:
					llmCancel(errSteerInterruptToolCancel)
				case <-llmCtx.Done():
				case <-done:
				}
			}()
			defer close(done)
		}
	}
	// Route a validated first input through the exact same parser, tool hooks,
	// history and observation path as a planned call, without a model turn.
	var contentResp *llms.ContentResponse
	var err error
	var singleInput bool
	if iteration == 1 && l.firstStep != nil {
		contentResp, singleInput = l.initialDeviceCall(llmCtx, toolSpecs)
	}
	preplanned := contentResp != nil
	if !preplanned && l.deferredRecall != nil {
		recall := l.deferredRecall
		l.deferredRecall = nil
		if text := strings.TrimSpace(recall()); text != "" {
			if err := llmExecutor.AppendMessage(messages.Message{Role: messages.MessageRoleState, Content: text}); err != nil {
				return "", iterationContinue, err
			}
		}
	}
	if !preplanned {
		if handler, ok := l.CallbacksHandler.(streamingReasoningHandler); ok && handler.StreamingReasoningEnabled() {
			handler.ResetStreamingReasoning(ctx)
		}
		if handler, ok := l.CallbacksHandler.(modelTurnStartHandler); ok {
			window := llmExecutor.ContextManager().MessageListWindow(func(_ string, view []messages.Message) (int, int) {
				start := len(view)
				for start > 0 {
					role := view[start-1].Role
					if role == messages.MessageRoleAssistant || role == messages.MessageRoleToolCall {
						break
					}
					start--
				}
				return start, len(view)
			})
			handler.HandleModelTurnStart(ctx, modelInputObservesScreen(window.Messages))
		}
		if l.onWorkerRequest != nil {
			l.onWorkerRequest(llmExecutor, turnOptions)
		}
		if l.verifyOnly && l.VerifyModel != nil {
			logging.Infof("agent", "realtime", "delegation_step verify_model=fast")
			contentResp, err = executor.GenerateContentFromSnapshot(contextWithRawHTTPLog(llmCtx), l.VerifyModel, llmExecutor.ForkMessages()(""), turnOptions...)
		} else {
			contentResp, err = llmExecutor.GenerateContent(contextWithRawHTTPLog(llmCtx), turnOptions...)
		}
	}
	if err != nil {
		l.abortStreamingResponse(ctx)
		if ctx.Err() != nil {
			if errors.Is(err, ctx.Err()) {
				return "", iterationContinue, err
			}
			return "", iterationContinue, ctx.Err()
		}
		if !state.contextOverflowRecoveryUsed && isProviderContextExceededError(err) && l.ContextOverflowRecovery != nil {
			state.contextOverflowRecoveryUsed = true
			newManager, compacted, recoveryErr := l.ContextOverflowRecovery(ctx, llmExecutor.ContextManager())
			if recoveryErr != nil {
				return "", iterationContinue, fmt.Errorf("compact context after provider context overflow: %w", recoveryErr)
			}
			if compacted {
				if newManager == nil {
					return "", iterationContinue, fmt.Errorf("compact context after provider context overflow: context manager is nil")
				}
				l.contextManager = newManager
				llmExecutor.ReplaceContextManager(newManager)
				logging.Infof("agent", "context", "provider context limit exceeded; compacted context and retrying")
				return "", iterationRestartBudget, nil
			}
		}
		// If LLM was canceled due to interrupt, check for pending steer
		if errors.Is(err, context.Canceled) || errors.Is(err, errSteerInterruptToolCancel) {
			steerInterrupted := errors.Is(context.Cause(llmCtx), errSteerInterruptToolCancel)
			if _, hasPending, persistErr := l.consumeAndPersistSteer(ctx, llmExecutor); persistErr != nil {
				return "", iterationContinue, persistErr
			} else if hasPending {
				policy.ResetForSteer()
				return "", iterationRestartBudget, nil
			}
			// Only wait for out-of-band steer if cancellation was triggered by steer interrupt,
			// not by external cancellation (shutdown, timeout, etc.)
			if steerInterrupted && l.SteerWaiter != nil {
				// Use ctx (not Background) so outer cancellation can abort the wait
				waitCtx, cancel := context.WithTimeout(ctx, 500*time.Millisecond)
				waitedSteer, hasText, waitErr := l.SteerWaiter(waitCtx)
				cancel()
				if waitErr == nil && hasText {
					if persistErr := l.persistSteer(ctx, llmExecutor, waitedSteer); persistErr != nil {
						return "", iterationContinue, persistErr
					}
					policy.ResetForSteer()
					return "", iterationRestartBudget, nil
				}
			}
			if err := ctx.Err(); err != nil {
				return "", iterationContinue, err
			}
			if steerInterrupted {
				if err := l.appendSteerResumeNotice(); err != nil {
					return "", iterationContinue, err
				}
				// A queued steer may have been canceled after the interrupt fired.
				// Retry the original task with the request's rearmed signal channel.
				return "", iterationRestartBudget, nil
			}
		}
		return "", iterationContinue, err
	}
	if err := ctx.Err(); err != nil {
		l.abortStreamingResponse(ctx)
		return "", iterationContinue, err
	}
	if !preplanned {
		l.finishStreamingResponse(ctx)
	}
	historyResp := contentResp
	if len(contentResp.Choices) > 0 && contentResp.Choices[0] != nil {
		// Classify on visible text before publishing it: a turn whose content
		// is only tagged reasoning is empty once the tags are stripped.
		choice := contentResp.Choices[0]
		normalizeChoiceThinking(choice)
		absorbTruncatedThinkingBlock(choice)
		var progressOnly bool
		if l.Profile.Worker {
			choice.Content = workerReplyText(choice)
			contentResp, progressOnly = l.workerOutput(ctx, historyResp)
		}
		if l.loopReview != nil && l.loopReview.finalOnly && (progressOnly || isEmptyModelTurn(*choice) || len(choice.ToolCalls) != 0 || choice.FuncCall != nil) {
			return l.finishStopDecision(ctx, policy, policy.terminate(StopReasonLoopDetected, "Worker did not provide a final answer after review"))
		}
		if progressOnly {
			// A standalone progress report consumes a turn, not the task.
			if err := llmExecutor.AppendMessage(messages.ConvertChoiceToContextManagerMessage(*choice)); err != nil {
				return "", iterationContinue, err
			}
			return "", iterationContinue, l.contextManager.AppendMessage(messages.Message{
				Role: messages.MessageRoleNotice, Content: "Progress noted. Continue with the next tool call or give your final answer.",
			})
		}
	}
	l.emitRoleOutputWithReasoning(ctx, contentResp)
	if answer := l.touchPointerModeMismatchContentFinalAnswer(contentResp); answer != "" {
		if resumed, err := l.resumeForFinalSteer(ctx, llmExecutor, policy); err != nil || resumed {
			return "", iterationRestartBudget, err
		}
		if err := l.notices.stop("device_mode_mismatch", "Execution stopped because the touch mode appears incompatible with the connected device."); err != nil {
			return "", iterationContinue, err
		}
		if l.Recorder != nil {
			l.Recorder.RecordDefaultFinish(answer)
		}
		answer, err = l.finishRun(ctx, answer)
		return answer, iterationDone, err
	}

	if len(contentResp.Choices) > 0 && contentResp.Choices[0] != nil && isEmptyModelTurn(*contentResp.Choices[0]) {
		choice := contentResp.Choices[0]
		if isOutputTruncatedStopReason(choice.StopReason) {
			if err := l.notices.stop("output_truncated", "The model used its whole output token budget, mostly on reasoning, and was cut off before giving a reply or action; task completion is not confirmed. Plan in shorter steps and act sooner when resuming."); err != nil {
				return "", iterationContinue, err
			}
			return "", iterationContinue, fmt.Errorf("%w: %s iteration=%d",
				errModelOutputTruncated, describeModelTurn(choice), iteration)
		}
		if state.emptyTurnRetries < maxEmptyModelTurnRetries {
			state.emptyTurnRetries++
			logging.Warnf("agent", "agent_loop", "empty model turn; retrying (%d/%d): %s iteration=%d",
				state.emptyTurnRetries, maxEmptyModelTurnRetries, describeModelTurn(choice), iteration)
			// The empty turn itself never enters history (see isEmptyModelTurn);
			// the notice changes the request so the retry is not a replay.
			if err := l.contextManager.AppendMessage(messages.Message{Role: messages.MessageRoleNotice, Content: emptyModelTurnRetryNotice}); err != nil {
				return "", iterationContinue, err
			}
			return "", iterationContinue, nil
		}
		return "", iterationContinue, noReturnError(
			fmt.Sprintf("model returned an empty turn after %d retries", state.emptyTurnRetries), choice, iteration)
	}
	state.emptyTurnRetries = 0

	actions, finish, err := parser.ParseOutput(contentResp)
	if errors.Is(err, agents.ErrUnableToParseOutput) {
		choiceMessage := messages.ConvertChoiceToContextManagerMessage(*historyResp.Choices[0])
		if choiceMessage.Role != messages.MessageRoleToolCall {
			if err := llmExecutor.AppendMessage(choiceMessage); err != nil {
				return "", iterationContinue, err
			}
		}
		decision := policy.RecordParseFailure()
		if decision.Stop {
			return l.finishStopDecision(ctx, policy, decision)
		}
		l.applyLoopGuardDecision(decision)

		// Problem 4: Check for pending steer after parse failure (continue iteration)
		if steer, hasPending, err := l.consumeAndPersistSteer(ctx, llmExecutor); err != nil {
			return "", iterationContinue, err
		} else if hasPending {
			policy.ResetForSteer()
			logging.Warnf("agent", "steer", "LLM parse failed, steer injected (length=%d)", len(steer.Content))
			return "", iterationRestartBudget, nil
		}

		return "", iterationContinue, nil
	}
	if err != nil {
		return "", iterationContinue, err
	}
	if finish != nil {
		answer, _ := finish.ReturnValues[agentLoopOutputKey].(string)
		answer = strings.TrimSpace(answer)
		if answer == "" {
			return "", iterationContinue, noReturnError("model finished with an empty answer", contentResp.Choices[0], iteration)
		}
		if err := llmExecutor.AppendMessage(messages.ConvertChoiceToContextManagerMessage(*historyResp.Choices[0])); err != nil {
			return "", iterationContinue, err
		}
		// A steer queued while the answer was produced follows that answer in
		// the context and continues this run; otherwise the steer window
		// closes here so a later steer is refused instead of dropped.
		if resumed, err := l.resumeForFinalSteer(ctx, llmExecutor, policy); err != nil || resumed {
			return "", iterationRestartBudget, err
		}
		l.modelCompleted = true
		if l.Recorder != nil {
			l.Recorder.RecordDefaultFinish(answer)
		}
		answer, err = l.finishRun(ctx, answer)
		if err == nil && l.conact != nil {
			l.conact.startReflection(ctx, llmExecutor.ContextManager(), turnOptions)
		}
		return answer, iterationDone, err
	}
	if len(actions) == 0 {
		return "", iterationContinue, noReturnError("parser returned neither an action nor a finish", contentResp.Choices[0], iteration)
	}

	// Problem 4: Check for pending steer after LLM returns actions (before tool execution)
	if steer, hasPending := l.checkPendingSteer(ctx); hasPending {
		policy.ResetForSteer()
		if err := l.persistSteer(ctx, llmExecutor, steer); err != nil {
			return "", iterationContinue, err
		}
		logging.Infof("agent", "steer", "LLM action interrupted, steer injected (length=%d)", len(steer.Content))
		return "", iterationRestartBudget, nil
	}

	action := actions[0]
	toolCallMessage := messages.ConvertChoiceToContextManagerMessage(choiceWithOnlyToolCall(*historyResp.Choices[0], action.ToolID))
	var after AfterToolCallHook
	if toolExecutionHooks != nil {
		after = func(ctx context.Context, call ToolCall, result ToolResult) ToolResult {
			result = DefaultAfterToolCall(ctx, call, result)
			return toolExecutionHooks.AfterToolCall(ctx, call, result)
		}
	}
	validCalls := len(validToolCalls(contentResp.Choices[0]))
	transcriptUnexecuted := validCalls - len(toolCallMessage.ToolCalls)
	// This turn runs one action, so every other valid call in the response did
	// not run, even on transports such as native Interactions that retain all
	// calls in the transcript.
	unexecuted := max(0, validCalls-1)
	toolCtx := withUnexecutedToolCalls(WithEpisodeRecorder(ctx, l.Recorder), unexecuted)
	if singleInput && l.firstStepMayBeDeterministic() {
		toolCtx = context.WithValue(toolCtx, deterministicStepKey{}, true)
	}
	if l.invalidateCheckpoint != nil {
		if _, err := l.invalidateCheckpoint(); err != nil {
			return "", iterationContinue, err
		}
	}
	var reviewRejected bool
	toolExecution := l.executeToolCall(toolCtx, ToolCallExecution{
		Specs:  toolSpecs,
		Action: action,
		Before: func(ctx context.Context, call ToolCall) (ToolResult, bool) {
			if l.verifyOnly && !verificationToolCall(call.Spec.Name, call.Input) && !(l.Profile.Worker && toolNameEqual(call.Spec.Name, toolFinish)) {
				return verifyOnlyRejection(), false
			}
			result, allowed := policy.BeforeToolCall(call.Spec.Name, call.Input)
			if !allowed {
				return result, false
			}
			result, allowed = DefaultBeforeToolCall(ctx, call)
			if allowed && toolExecutionHooks != nil {
				result, allowed = toolExecutionHooks.BeforeToolCall(ctx, call)
			}
			if allowed && l.loopReview != nil {
				result, allowed = l.loopReview.before(ctx, call, policy)
				reviewRejected = !allowed
			}
			return result, allowed
		},
		After:          after,
		Callback:       l.CallbacksHandler,
		ResultObserver: l.ToolResultObserver,
	})
	if singleInput && toolExecution.ActionCompleted && !l.firstStepIsLaunch() {
		// The next model turn can observe the result but must not replay
		// a possibly committed gesture, including on a device timeout. A
		// launch is idempotent, so the Worker keeps its normal recovery
		// (waiting for a splash screen, tapping the icon, search fallback).
		l.verifyOnly = true
	}
	name := toolExecution.Call.Spec.Name
	// Evaluate the raw device frame before assembling the model's screenshot caption.
	var decision TerminationDecision
	if reviewRejected {
		decision = l.loopReview.stop
	} else {
		decision = policy.afterExecution(&toolExecution)
		l.loopReview.observe(&toolExecution, decision, policy.lastResultHash)
	}
	memoryTurn := l.conact != nil && isConactTool(name) && !toolExecution.Result.IsError() && toolExecution.Error == nil
	if l.Recorder != nil && memoryTurn && name == conactFold {
		// A successful fold replaces its own tool exchange with the memory block.
		l.Recorder.RecordEvent(TaskEpisodeEvent{Type: "conact_fold", ToolName: name})
	} else if l.Recorder != nil {
		l.Recorder.RecordExecution(ToolCallExecutionResult{
			Call:   toolExecution.Call,
			Step:   toolExecution.Step,
			Result: toolExecution.Result,
			Error:  toolExecution.Error,
		})
	}
	toolCallsInIteration++
	prepared := PreparedToolResult{
		Content:  toolExecution.Step.Observation,
		Complete: true,
	}
	isVisualObservation := parser != nil && parser.isVisualObservationTool(toolExecution.Step.Action.Tool)
	if !isVisualObservation {
		resultPolicy := l.ToolResultPolicy
		if resultPolicy == nil {
			resultPolicy = NewToolResultPolicy()
		}
		preparedResult, prepareErr := resultPolicy.Prepare(ctx, ToolResultPrepareInput{
			Call:            toolExecution.Call,
			Result:          toolExecution.Result,
			ActionCompleted: toolExecution.ActionCompleted,
			ContextManager:  llmExecutor.ContextManager(),
			ModelSpec:       l.Model.Spec(),
			CallOptions:     turnOptions,
		})
		if prepareErr != nil {
			logging.Errorf("agent", "tool_result", "preparation failed for %s: %v", toolExecution.Call.Spec.Name, prepareErr)
			prepared = failedPreparedToolResult(toolExecution.Result, toolExecution.ActionCompleted)
		} else {
			prepared = preparedResult
		}
	}
	if l.Recorder != nil && !isVisualObservation {
		l.Recorder.RecordEvent(TaskEpisodeEvent{
			Type:     runEventToolResultContext,
			Role:     "agent",
			ToolName: toolExecution.Call.Spec.Name,
			Metadata: map[string]interface{}{
				"original_bytes":         prepared.OriginalBytes,
				"original_chars":         prepared.OriginalChars,
				"estimated_tokens":       prepared.EstimatedTokens,
				"context_bytes":          prepared.ContextBytes,
				"context_tokens":         prepared.ContextTokens,
				"processing_reason":      prepared.Reason,
				"artifactized":           prepared.ArtifactPath != "",
				"artifact_complete":      prepared.ArtifactComplete,
				"artifact_store_error":   prepared.ArtifactStoreError,
				"processing_duration_ms": prepared.ProcessingDurationMs,
			},
		})
	}
	prepared.IsError = toolExecution.Result.IsError()
	var appendErr error
	if memoryTurn {
		l.conact.free++
	}
	if !memoryTurn || name != conactFold {
		followup := deviceCLIStateMessages(toolExecution.Result.deviceFrame, toolExecution.Result.deviceZoom)
		if l.conact != nil && name == "shell" {
			if l.conact.revision != llmExecutor.ContextManager().GetSessionID() {
				l.conact.rebase(llmExecutor.ContextManager())
			}
			stepID := l.conact.observe(toolExecution.Result)
			if len(followup) > 0 && stepID != 0 {
				followup[0].Parts = append(followup[0].Parts, llms.TextPart(fmt.Sprintf("%s%d (after) [%s]", conactEvidencePrefix, stepID, l.conact.evidenceTag)))
			}
		}
		appendErr = appendToolExecutionMessages(llmExecutor, parser, toolCallMessage, toolExecution.Step, prepared, transcriptUnexecuted, followup...)
	}
	if l.saveCheckpoint != nil && appendErr == nil && toolExecution.Error == nil && !prepared.IsError && name != toolFinish {
		l.saveCheckpoint()
	}
	if err := ctx.Err(); err != nil {
		if appendErr != nil {
			return "", iterationContinue, errors.Join(err, appendErr)
		}
		return "", iterationContinue, err
	}
	if toolExecution.Error != nil {
		if appendErr != nil {
			return "", iterationContinue, errors.Join(toolExecution.Error, appendErr)
		}
		// If the tool was canceled by steering, consume an already queued steer or
		// briefly wait for the out-of-band capture to finish.
		if toolExecution.InterruptedBySteer && errors.Is(toolExecution.Error, context.Canceled) {
			steer, hasPending, err := l.consumeAndPersistSteer(ctx, llmExecutor)
			if err != nil {
				return "", iterationContinue, err
			}
			// Only wait for out-of-band steer if cancellation was triggered by steer interrupt.
			// Check if outer ctx is still valid - if it's canceled, this is external cancellation.
			if !hasPending && ctx.Err() == nil && l.SteerWaiter != nil {
				// Use ctx (not Background) so outer cancellation can abort the wait
				waitCtx, cancel := context.WithTimeout(ctx, 500*time.Millisecond)
				waitedSteer, hasText, waitErr := l.SteerWaiter(waitCtx)
				cancel()
				if waitErr == nil && hasText {
					if err := l.persistSteer(ctx, llmExecutor, waitedSteer); err != nil {
						return "", iterationContinue, err
					}
					steer = waitedSteer
					hasPending = true
				}
			}
			if err := ctx.Err(); err != nil {
				return "", iterationContinue, err
			}
			if hasPending {
				policy.ResetForSteer()
				logging.Infof("agent", "steer", "tool canceled but pending steer exists (length=%d), restarting iteration budget", len(steer.Content))
				return "", iterationRestartBudget, nil
			}
			if ctx.Err() == nil {
				if err := l.appendSteerResumeNotice(); err != nil {
					return "", iterationContinue, err
				}
				// The steer signal interrupted the tool, but its queued message was
				// canceled before consumption. Retry the original task with the
				// request's rearmed signal channel and a fresh iteration budget.
				return "", iterationRestartBudget, nil
			}
		}

		if decision.Stop {
			return l.finishStopDecision(ctx, policy, decision)
		}
		l.applyLoopGuardDecision(decision)
		return "", iterationContinue, nil
	}
	if appendErr != nil {
		return "", iterationContinue, appendErr
	}
	if answer := l.touchPointerModeMismatchFinalAnswer(toolExecution.Step); answer != "" {
		if resumed, err := l.resumeForFinalSteer(ctx, llmExecutor, policy); err != nil || resumed {
			return "", iterationRestartBudget, err
		}
		if err := l.notices.stop("device_mode_mismatch", "Execution stopped because the touch mode appears incompatible with the connected device."); err != nil {
			return "", iterationContinue, err
		}
		if l.Recorder != nil {
			l.Recorder.RecordDefaultFinish(answer)
		}
		answer, err = l.finishRun(ctx, answer)
		return answer, iterationDone, err
	}

	// Check for pending steer after tool execution (soft interrupt decision point)
	if _, hasPending, err := l.consumeAndPersistSteer(ctx, llmExecutor); err != nil {
		return "", iterationContinue, err
	} else if hasPending {
		policy.ResetForSteer()
		// Restart the budget so the LLM can process the tool result and steer content.
		return "", iterationRestartBudget, nil
	}

	if singleInput {
		locale := ""
		if rt, ok := ctx.Value(deviceCLIRuntimeKey{}).(*Runtime); ok && rt != nil {
			locale = rt.ConfigSnapshot().LocaleOrDefault()
		}
		if answer := deterministicFirstStepAnswer(&toolExecution, locale); answer != "" {
			if resumed, err := l.resumeForFinalSteer(ctx, llmExecutor, policy); err != nil || resumed {
				return "", iterationRestartBudget, err
			}
			l.modelCompleted = true
			if l.Recorder != nil {
				l.Recorder.RecordDefaultFinish(answer)
			}
			logging.Infof("agent", "realtime", "delegation_step verified=deterministic")
			answer, err = l.finishRun(ctx, answer)
			return answer, iterationDone, err
		}
	}

	if l.Profile.Worker && toolNameEqual(name, toolFinish) && !toolExecution.Result.IsError() {
		answer, takeover, err := parseFinish(toolExecution.Call.Input)
		if err != nil {
			return "", iterationContinue, err
		}
		// A goal that arrives now continues the run, so nothing is handed over.
		if resumed, err := l.resumeForFinalSteer(ctx, llmExecutor, policy); err != nil || resumed {
			return "", iterationRestartBudget, err
		}
		if record := agenttask.TakeoverRecorderFromContext(ctx); record != nil && takeover != nil {
			if l.onTakeover != nil {
				l.onTakeover()
			}
			record(*takeover)
		}
		l.modelCompleted = true
		if l.Recorder != nil {
			l.Recorder.RecordDefaultFinish(answer)
		}
		answer, err = l.finishRun(ctx, answer)
		return answer, iterationDone, err
	}
	if isRunPausingTool(toolExecution.Call.Action.Tool) && !toolExecution.Result.IsError() {
		// Pausing ends the run, so this is its last steer check: a steer
		// queued now resumes the run instead of waiting behind the pause.
		if resumed, err := l.resumeForFinalSteer(ctx, llmExecutor, policy); err != nil || resumed {
			return "", iterationRestartBudget, err
		}
		if err := l.contextManager.AppendMessage(messages.Message{
			Role:    messages.MessageRoleNotice,
			Content: fmt.Sprintf("Pause [%s]: Execution is intentionally paused. This is not confirmation that the task is complete. Continue when wakeup input arrives.", toolExecution.Call.Action.Tool),
		}); err != nil {
			return "", iterationContinue, err
		}
		answer := waitForWakeupFinalAnswer(&toolExecution.Step)
		l.modelCompleted = true
		if l.Recorder != nil {
			l.Recorder.RecordDefaultFinish(answer)
		}
		answer, err = l.finishRun(ctx, answer)
		return answer, iterationDone, err
	}
	if decision.Stop {
		return l.finishStopDecision(ctx, policy, decision)
	}
	l.applyLoopGuardDecision(decision)
	if memoryTurn || preplanned {
		return "", iterationUncharged, nil
	}
	if l.onWorkerRequest != nil && !state.workerProgressReminded && (iteration >= 2 || time.Since(iterationStartTime) >= 10*time.Second) {
		state.workerProgressReminded = true
		return "", iterationContinue, l.remindWorkerProgress(ctx)
	}
	return "", iterationContinue, nil
}

func (l *AgentLoop) firstStepIsLaunch() bool {
	return strings.HasPrefix(l.firstStep.Command, "device-cli open ")
}

func (l *AgentLoop) firstStepMayBeDeterministic() bool {
	return isDirectStep(l.firstStep)
}

// isDirectStep reports a complete step that normally ends without a model
// turn. A tap on screen content always needs one to check the result.
func isDirectStep(step *agenttask.DeviceStep) bool {
	if step == nil || step.Continue {
		return false
	}
	cmd := strings.TrimSpace(step.Command)
	return strings.HasPrefix(cmd, "device-cli open ") ||
		cmd == "device-cli back" ||
		cmd == "device-cli home" ||
		strings.HasPrefix(cmd, "device-cli quick ") ||
		strings.HasPrefix(cmd, "device-cli swipe ")
}

// After a planned single input, only observation may run: a screenshot, a
// device-cli look or a bounded wait. Anything else could replay the gesture.
func verificationToolCall(name, input string) bool {
	switch name {
	case "screenshot", "wait_for_stable_screen":
		return true
	case "shell":
		var arguments map[string]any
		if json.Unmarshal([]byte(input), &arguments) != nil {
			return false
		}
		if _, hasAction := arguments["action"]; hasAction || shellBoolArg(arguments, "background") ||
			strings.TrimSpace(shellStringArg(arguments, "session_id", "")) != "" {
			return false
		}
		command, _ := arguments["command"].(string)
		cli := directDeviceArgs(command)
		return len(cli) > 0 && (cli[0] == "look" || cli[0] == "wait")
	}
	return false
}

func verifyOnlyRejection() ToolResult {
	const msg = "The requested single input was already sent. Do not send it again or start other inputs. " +
		"Use device-cli look or wait if you need to observe the result, then report whether it took effect."
	return ToolResult{Output: msg, Error: NewToolErrorWithDetails(CodeToolExecutionFailed, msg, map[string]any{actionDispatchedDetail: false})}
}

// Direct gestures and confirmed launches finish without a model turn. Visual
// taps, unconfirmed launches and errors still need the Worker model to inspect
// the resulting frame.
//
// Some voice providers read the answer aloud as written, so use the locale.
func deterministicFirstStepAnswer(execution *ToolCallExecutionResult, locale string) string {
	if execution == nil || execution.Error != nil || execution.Result.IsError() {
		return ""
	}
	calls := execution.Result.deviceCalls
	if len(calls) != 1 || calls[0].IsError || calls[0].NotDispatched {
		return ""
	}
	localized := func(zh, en string) string {
		if strings.HasPrefix(strings.ToLower(locale), "zh") {
			return zh
		}
		return en
	}
	call := calls[0]
	if call.Tool == "open_app" {
		if target := confirmedOpenAppTarget(execution.Result.Output); target != "" && !execution.Result.unconfirmed {
			return fmt.Sprintf(localized("已打开 %s。", "Opened %s."), target)
		}
		return ""
	}
	if !isDirectGesture(call) {
		return ""
	}
	if execution.Result.unconfirmed {
		return localized("操作已发出，但没看到画面变化，效果未确认。", "I sent the input, but saw no change on screen, so its effect is unconfirmed.")
	}
	return localized("已完成操作。", "Done.")
}

func (l *AgentLoop) initialDeviceCall(ctx context.Context, specs *ToolSpecs) (*llms.ContentResponse, bool) {
	step := l.firstStep
	spec, ok := specs.Lookup("shell")
	rt, _ := ctx.Value(deviceCLIRuntimeKey{}).(*Runtime)
	if !ok || rt.voiceDeviceArgs(step.Command) == nil || step.Check == nil {
		return nil, false
	}
	shell, ok := spec.Tool.(*ShellTool)
	if !ok || !shell.deviceCLI || shell.execution.deviceCLIDisabled != "" || ctx.Err() != nil {
		return nil, false
	}
	command := step.Command
	if !step.Check(ctx) {
		// Rebuild the missing starting observation and let the Worker
		// plan from the current screen. Never submit the stale input.
		command = "device-cli look"
		recordWorkerObservation(ctx, "device.step_rejected")
		logging.Infof("agent", "realtime", "delegation_step fallback=look")
	}
	if obs, ok := agenttask.TaskObservationFromContext(ctx); ctx.Err() != nil || ok && (obs.GoalRevision != 1 || obs.Task.Status != agenttask.StatusRunning) {
		return nil, false
	}
	call := llms.ToolCall{ID: "call_" + uuid.NewString(), Type: "function", FunctionCall: &llms.FunctionCall{
		Name: "shell", Arguments: jsonString(map[string]string{"command": command}),
	}}
	return &llms.ContentResponse{Choices: []*llms.ContentChoice{{ToolCalls: []llms.ToolCall{call}}}}, command == step.Command && !step.Continue
}

func (l *AgentLoop) guardContextBudgetBeforeLLM(ctx context.Context, llmExecutor *executor.LLMExecutor, options []llms.CallOption) error {
	if l.ContextBudgetGuard == nil {
		return nil
	}
	var resolvedOptions llms.CallOptions
	for _, option := range options {
		if option != nil {
			option(&resolvedOptions)
		}
	}
	newManager, changed, err := l.ContextBudgetGuard(ctx, llmExecutor.ContextManager(), resolvedOptions)
	if err != nil {
		return fmt.Errorf("guard context budget before model request: %w", err)
	}
	if changed {
		if newManager == nil {
			return fmt.Errorf("guard context budget before model request: context manager is nil")
		}
		l.contextManager = newManager
		llmExecutor.ReplaceContextManager(newManager)
	}
	return nil
}

func (l *AgentLoop) compactContextBeforeLLM(ctx context.Context, llmExecutor *executor.LLMExecutor, options []llms.CallOption) (bool, error) {
	if l == nil || llmExecutor == nil || l.ContextCompactionTrigger <= 0 || l.ContextThresholdCompaction == nil {
		return false, nil
	}
	manager := llmExecutor.ContextManager()
	if manager == nil {
		return false, nil
	}
	promptTokens := estimateActivePromptTokens(manager, options)
	if promptTokens <= l.ContextCompactionTrigger {
		return false, nil
	}
	newManager, compacted, err := l.ContextThresholdCompaction(ctx, manager)
	if err != nil {
		return false, fmt.Errorf("compact context at agent-loop threshold: %w", err)
	}
	if !compacted {
		return false, nil
	}
	if newManager == nil {
		return false, fmt.Errorf("compact context at agent-loop threshold: context manager is nil")
	}
	l.contextManager = newManager
	llmExecutor.ReplaceContextManager(newManager)
	logging.Infof("agent", "context", "agent-loop context reached %d tokens (trigger %d); compacted before next model call", promptTokens, l.ContextCompactionTrigger)
	return true, nil
}

func (l *AgentLoop) finishStopDecision(ctx context.Context, policy *TerminationPolicy, decision TerminationDecision) (string, iterationOutcome, error) {
	return l.stopWithSteerCheck(ctx, nil, policy, decision)
}

func (l *AgentLoop) applyLoopGuardDecision(decision TerminationDecision) {
	if strings.TrimSpace(decision.Notice) == "" {
		return
	}
	if err := l.contextManager.AppendMessage(messages.Message{
		Role:    messages.MessageRoleNotice,
		Content: decision.Notice,
	}); err != nil {
		logging.Warnf("agent", "loop_guard", "failed to append notice message: %v", err)
	}
}

func (l *AgentLoop) stopWithDecision(ctx context.Context, policy *TerminationPolicy, decision TerminationDecision) (string, error) {
	if decision.Reason == StopReasonExternal && ctx != nil {
		if err := ctx.Err(); err != nil {
			return "", err
		}
	}
	lastTool := ""
	if policy != nil {
		lastTool = policy.lastToolName
	}
	if err := l.notices.stop(string(decision.Reason), "Execution stopped before completion: "+decision.Message+"."); err != nil {
		return "", err
	}
	answer := formatLoopGuardStopMessage(decision, lastTool)
	if l != nil && l.Recorder != nil {
		l.Recorder.RecordEvent(TaskEpisodeEvent{
			Type: runEventLoopGuardStop,
			Ts:   time.Now().Format(time.RFC3339Nano),
			Metadata: map[string]interface{}{
				"reason":  string(decision.Reason),
				"message": decision.Message,
				"tier":    int(decision.Tier),
			},
		})
		l.Recorder.RecordDefaultFinish(answer)
	}
	return l.finishRun(ctx, answer)
}

func (l *AgentLoop) checkPendingSteer(ctx context.Context) (RunSteerMessage, bool) {
	if l == nil || l.SteerProvider == nil || ctx.Err() != nil {
		return RunSteerMessage{}, false
	}
	return l.SteerProvider(ctx)
}

// consumeFinalSteer is the steer check made right before the loop returns.
func (l *AgentLoop) consumeFinalSteer(ctx context.Context) (RunSteerMessage, bool) {
	if l == nil || ctx.Err() != nil {
		return RunSteerMessage{}, false
	}
	if l.FinalSteerProvider != nil {
		return l.FinalSteerProvider(ctx)
	}
	return l.checkPendingSteer(ctx)
}

// resumeForFinalSteer makes the final steer check before an iteration ends
// the run. Every path that returns iterationDone must call it (stop decisions
// do so through finishStopDecision): resumed means a steer was persisted and
// the caller restarts the budget; otherwise steer acceptance is now closed.
func (l *AgentLoop) resumeForFinalSteer(ctx context.Context, executor *executor.LLMExecutor, policy *TerminationPolicy) (bool, error) {
	steer, hasPending, err := l.consumeAndPersistFinalSteer(ctx, executor)
	if err != nil || !hasPending {
		return false, err
	}
	policy.ResetForSteer()
	logging.Infof("agent", "steer", "steer queued at run end (length=%d), continuing run", len(steer.Content))
	return true, nil
}

func (l *AgentLoop) consumeAndPersistFinalSteer(ctx context.Context, executor *executor.LLMExecutor) (RunSteerMessage, bool, error) {
	steer, hasPending := l.consumeFinalSteer(ctx)
	if !hasPending {
		return RunSteerMessage{}, false, nil
	}
	if err := l.persistSteer(ctx, executor, steer); err != nil {
		return steer, false, err
	}
	return steer, true, nil
}

// consumeAndPersistSteer checks for pending steer, and if found, executes the
// three-step persistence pipeline: append to context manager, persist to memory,
// and emit event. Returns the steer message, whether one was found, and any error.
func (l *AgentLoop) consumeAndPersistSteer(
	ctx context.Context,
	executor *executor.LLMExecutor,
) (RunSteerMessage, bool, error) {
	steer, hasPending := l.checkPendingSteer(ctx)
	if !hasPending {
		return RunSteerMessage{}, false, nil
	}
	if err := l.persistSteer(ctx, executor, steer); err != nil {
		return steer, false, err
	}
	return steer, true, nil
}

func (l *AgentLoop) persistSteer(ctx context.Context, executor *executor.LLMExecutor, steer RunSteerMessage) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	// Normalize once so the model context, the recorded steer, and the emitted
	// event all carry the same text. Whitespace-only input would otherwise reach
	// the model as an empty message while being recorded as the placeholder.
	l.verifyOnly = false
	steer.Content = steerHumanMessageContent(steer)
	if l.loopReview != nil {
		l.loopReview.resetGoal(steer.Content)
	}

	// Invalidate before accepting the steer: a failed append or save must not
	// leave the old goal resumable. Never revive an interrupted tool call.
	var resumable bool
	if l.invalidateCheckpoint != nil {
		var err error
		resumable, err = l.invalidateCheckpoint()
		if err != nil {
			return err
		}
	}
	// Persist the interrupt notice and new instruction together. The
	// instruction keeps its send time, which can be earlier than when the loop
	// picks it up, so a summary resolves its relative dates correctly.
	manager := l.contextManager
	if executor != nil {
		manager = executor.ContextManager()
	}
	appended, err := manager.AppendMessagesWithResult([]messages.Message{
		interruptNotice("steer", "A new instruction interrupted the current execution plan. Continue this run using the following user instruction; the previous plan is not confirmed complete."),
		{Role: messages.MessageRoleUser, Content: steer.Content, Timestamp: steer.Timestamp},
	})
	if err != nil {
		return err
	}

	if resumable && l.saveCheckpoint != nil {
		l.saveCheckpoint()
	}
	if l.conact != nil {
		l.conact.rebase(manager)
		l.conact.beginInput(appended.Messages)
	}
	// Step 2: Track the steer for session event persistence.
	if l.SteerRecorder != nil {
		if err := l.SteerRecorder.RecordSteer(steer); err != nil {
			return err
		}
	}

	// Step 3: Emit event
	if l.CallbacksHandler != nil {
		if handler, ok := l.CallbacksHandler.(interface {
			HandleSteerMessage(context.Context, RunSteerMessage)
		}); ok {
			handler.HandleSteerMessage(ctx, steer)
		}
	}

	return nil
}

func (l *AgentLoop) appendSteerResumeNotice() error {
	return l.contextManager.AppendMessage(interruptNotice("steer_resumed", "The current model request or tool was interrupted, but no replacement instruction was consumed. Continue the original task from its last confirmed state."))
}

func (l *AgentLoop) executeToolCall(ctx context.Context, execution ToolCallExecution) ToolCallExecutionResult {
	interruptCh := (<-chan struct{})(nil)
	if l != nil && l.SteerInterrupt != nil {
		interruptCh = l.SteerInterrupt()
	}
	if interruptCh == nil {
		return executeToolCall(ctx, execution)
	}

	toolCtx, cancel := context.WithCancelCause(ctx)
	done := make(chan struct{})
	go func() {
		select {
		case <-interruptCh:
			cancel(errSteerInterruptToolCancel)
		case <-toolCtx.Done():
		case <-done:
		}
	}()
	result := executeToolCall(toolCtx, execution)
	result.InterruptedBySteer = errors.Is(context.Cause(toolCtx), errSteerInterruptToolCancel)
	close(done)
	cancel(nil)
	return result
}

func (l *AgentLoop) finishRun(ctx context.Context, finalAnswer string) (string, error) {
	finalAnswer = strings.TrimSpace(finalAnswer)
	if l.CallbacksHandler != nil {
		l.CallbacksHandler.HandleAgentFinish(ctx, schema.AgentFinish{
			ReturnValues: map[string]any{agentLoopOutputKey: finalAnswer},
			Log:          finalAnswer,
		})
	}
	return finalAnswer, nil
}

func (l *AgentLoop) emitRoleOutputWithReasoning(ctx context.Context, contentResp *llms.ContentResponse) {
	if contentResp == nil || len(contentResp.Choices) == 0 || contentResp.Choices[0] == nil || l.CallbacksHandler == nil {
		return
	}
	choice := contentResp.Choices[0]
	content := strings.TrimSpace(choice.Content)
	reasoning := strings.TrimSpace(choice.ReasoningContent)
	if content == "" && reasoning == "" {
		return
	}
	if handler, ok := l.CallbacksHandler.(roleOutputHandler); ok {
		handler.HandleRoleOutput(ctx, "agent", content, reasoning)
	}
}

type streamingResponseBoundaryHandler interface {
	FinishStreamingResponse(context.Context)
	AbortStreamingResponse(context.Context)
}

func (l *AgentLoop) finishStreamingResponse(ctx context.Context) {
	if l == nil || l.CallbacksHandler == nil {
		return
	}
	if handler, ok := l.CallbacksHandler.(streamingResponseBoundaryHandler); ok {
		handler.FinishStreamingResponse(ctx)
	}
}

func (l *AgentLoop) abortStreamingResponse(ctx context.Context) {
	if l == nil || l.CallbacksHandler == nil {
		return
	}
	if handler, ok := l.CallbacksHandler.(streamingResponseBoundaryHandler); ok {
		handler.AbortStreamingResponse(ctx)
	}
}

type modelTurnStartHandler interface {
	HandleModelTurnStart(context.Context, bool)
}

// Only new screen observations make this a screen-reading turn. A screenshot
// retained in an earlier model turn must not turn every later request into one.
func modelInputObservesScreen(input []messages.Message) bool {
	for _, message := range input {
		for _, attachment := range message.Attachments {
			if attachment.Source == messages.AttachmentSourceScreenshotObservation {
				return true
			}
		}
	}
	return false
}

type roleOutputHandler interface {
	HandleRoleOutput(ctx context.Context, role, content, reasoning string)
}

type streamingReasoningHandler interface {
	HandleStreamingReasoning(ctx context.Context, chunk []byte)
	ResetStreamingReasoning(ctx context.Context)
	StreamingReasoningEnabled() bool
}

func choiceWithOnlyToolCall(choice llms.ContentChoice, toolID string) llms.ContentChoice {
	if len(choice.ToolCalls) == 0 {
		if choice.FuncCall != nil {
			choice.ToolCalls = []llms.ToolCall{{
				ID:           ensureToolCallID(toolID, 0),
				Type:         "function",
				FunctionCall: choice.FuncCall,
			}}
		}
		return choice
	}
	toolID = strings.TrimSpace(toolID)
	var firstValid *llms.ToolCall
	for i := range choice.ToolCalls {
		call := choice.ToolCalls[i]
		if call.FunctionCall == nil {
			continue
		}
		if firstValid == nil {
			firstValid = &call
		}
		if toolID != "" && strings.TrimSpace(call.ID) == toolID {
			return selectToolCall(choice, call)
		}
	}
	if firstValid == nil {
		choice.ToolCalls = nil
		choice.FuncCall = nil
		return choice
	}
	return selectToolCall(choice, *firstValid)
}

// selectToolCall points the choice at the call this iteration executes. Stateless
// Responses replay drops the calls that stay unexecuted, because a replayed
// function call without its output makes the next request invalid. A native
// Interactions turn keeps every call instead: the API answers with all the calls
// the model decided on and requires a function_result for each of them, so the
// runtime reports the unexecuted calls as such (see
// unexecutedInteractionToolResults) rather than rewriting the provider's steps.
func selectToolCall(choice llms.ContentChoice, call llms.ToolCall) llms.ContentChoice {
	choice.FuncCall = call.FunctionCall
	if steps, ok := choice.GenerationInfo["interactions_steps"].([]json.RawMessage); ok && len(steps) > 0 {
		return choice
	}
	choice.ToolCalls = []llms.ToolCall{call}
	choice.GenerationInfo = responsesGenerationInfoForToolCall(choice.GenerationInfo, call.ID)
	return choice
}

// responsesGenerationInfoForToolCall removes unexecuted parallel function-call
// items from stateless Responses replay. Some compatible providers, including
// DeepSeek, always allow parallel tool calls even when the request asks them
// not to. Aico executes one call per iteration, so replaying the other calls
// without matching function_call_output items would make the next request
// invalid.
func responsesGenerationInfoForToolCall(info map[string]any, toolID string) map[string]any {
	toolID = strings.TrimSpace(toolID)
	items, ok := info["responses_output_items"].([]json.RawMessage)
	if !ok || len(items) == 0 || toolID == "" {
		return info
	}
	filtered := make([]json.RawMessage, 0, len(items))
	for _, item := range items {
		var metadata struct {
			Type   string `json:"type"`
			CallID string `json:"call_id"`
		}
		if json.Unmarshal(item, &metadata) != nil || metadata.Type != "function_call" || strings.TrimSpace(metadata.CallID) == toolID {
			filtered = append(filtered, item)
		}
	}
	if len(filtered) == len(items) {
		return info
	}
	cloned := make(map[string]any, len(info))
	for key, value := range info {
		cloned[key] = value
	}
	cloned["responses_output_items"] = filtered
	return cloned
}

// unexecuted counts the calls of the same response that this turn dropped
// from the transcript without running them.
func appendToolExecutionMessages(llmExecutor *executor.LLMExecutor, parser *FunctionAgent, toolCall messages.Message, step schema.AgentStep, prepared PreparedToolResult, unexecuted int, extra ...llms.MessageContent) error {
	if llmExecutor == nil {
		return fmt.Errorf("llm executor is nil")
	}

	toolContent := prepared.Content
	var followups []llms.MessageContent
	if parser != nil && parser.isVisualObservationTool(step.Action.Tool) {
		if content, visualFollowups := parser.observationMessagesForStep(step); len(visualFollowups) > 0 {
			toolContent = content
			followups = visualFollowups
			prepared = PreparedToolResult{Content: content, Complete: true, IsError: prepared.IsError}
		}
	}
	prepared.Content = toolContent
	if unexecuted > 0 {
		prepared.Content += fmt.Sprintf(unexecutedToolCallsNote, unexecuted)
	}

	contextMessages := []messages.Message{toolCall, toolResultMessage(
		step.Action.ToolID,
		step.Action.Tool,
		prepared,
	)}
	contextMessages[1].ToolResults = append(
		contextMessages[1].ToolResults,
		unexecutedInteractionToolResults(toolCall, step.Action.ToolID)...,
	)
	for _, followup := range append(followups, extra...) {
		contextMessages = append(contextMessages, visualFollowupMessageFromLLMContent(llmExecutor.ContextManager(), followup))
	}
	if err := llmExecutor.AppendMessages(contextMessages); err != nil {
		return fmt.Errorf("failed to append tool call and result messages: %w", err)
	}
	return nil
}

// unexecutedInteractionToolResult answers a native Interactions function call the
// iteration did not run.
const unexecutedInteractionToolResult = "Not executed: this runtime runs one tool call per turn. Call it again if it is still needed."

// unexecutedToolCallsNote follows the result of the one call a turn ran when
// the response asked for more. Transports other than native Interactions drop
// the other calls from the transcript, so without it the model would assume
// they ran.
const unexecutedToolCallsNote = "\n\nNot executed: the same response also asked for %d other tool call(s). This runtime runs one tool call per turn; call each again in its own turn if it is still needed."

type unexecutedToolCallsKey struct{}

// withUnexecutedToolCalls tells the tool a turn runs how many other calls of
// the same response it dropped, so a tool that stages work can tell that some
// of it never ran.
func withUnexecutedToolCalls(ctx context.Context, n int) context.Context {
	if n <= 0 {
		return ctx
	}
	return context.WithValue(ctx, unexecutedToolCallsKey{}, n)
}

func unexecutedToolCalls(ctx context.Context) int {
	n, _ := ctx.Value(unexecutedToolCallsKey{}).(int)
	return n
}

func validToolCalls(choice *llms.ContentChoice) []llms.ToolCall {
	if choice == nil {
		return nil
	}
	var calls []llms.ToolCall
	for _, call := range choice.ToolCalls {
		if call.FunctionCall != nil {
			calls = append(calls, call)
		}
	}
	return calls
}

// unexecutedInteractionToolResults answers the native Interactions function calls
// the iteration did not execute. Aico runs one tool call per iteration so that
// every action is gated and observed on its own, while the Interactions API
// returns all the calls the model decided on and requires a function_result for
// each call_id. The remaining calls are reported as unexecuted instead of being
// deleted from the provider's step list, which keeps local StepList replay valid
// and leaves no call unanswered in a stored interaction. Other transports narrow
// the tool-call message to the executed call, so this reports nothing for them.
func unexecutedInteractionToolResults(toolCall messages.Message, executedToolCallID string) []messages.ToolResult {
	if len(toolCall.ToolCalls) < 2 {
		return nil
	}
	executedToolCallID = strings.TrimSpace(executedToolCallID)
	results := make([]messages.ToolResult, 0, len(toolCall.ToolCalls)-1)
	for _, call := range toolCall.ToolCalls {
		id := strings.TrimSpace(call.ID)
		if id == "" || id == executedToolCallID {
			continue
		}
		results = append(results, messages.ToolResult{
			ToolCallID: id,
			Name:       call.Name,
			Content:    unexecutedInteractionToolResult,
		})
	}
	return results
}

func (l *AgentLoop) touchPointerModeMismatchFinalAnswer(step schema.AgentStep) string {
	if !toolNameEqual(step.Action.Tool, "touch_gesture") {
		return ""
	}
	var payload struct {
		ScreenChanged *bool `json:"screen_changed"`
	}
	if err := json.Unmarshal([]byte(step.Observation), &payload); err != nil {
		return ""
	}
	if payload.ScreenChanged == nil || *payload.ScreenChanged {
		return ""
	}

	platform := strings.ToLower(strings.TrimSpace(l.DevicePlatform))
	pointerMode := strings.ToLower(strings.TrimSpace(l.PointerMode))
	return touchPointerModeMismatchGuidance(platform, pointerMode)
}

func (l *AgentLoop) touchPointerModeMismatchContentFinalAnswer(contentResp *llms.ContentResponse) string {
	if contentResp == nil || len(contentResp.Choices) == 0 || contentResp.Choices[0] == nil {
		return ""
	}
	choice := contentResp.Choices[0]
	if !choiceHasToolCall(choice, "touch_gesture") {
		return ""
	}
	content := strings.TrimSpace(choice.Content)
	if content == "" {
		return ""
	}
	lower := strings.ToLower(content)
	if !strings.Contains(lower, "hid.pointer_mode") &&
		!strings.Contains(lower, "device.device_type") &&
		!strings.Contains(lower, "[basic_settings.device].device_type") {
		return ""
	}
	if !strings.Contains(lower, "stop operation here") && !strings.Contains(lower, "touch mode likely does not match") {
		return ""
	}
	platform := strings.ToLower(strings.TrimSpace(l.DevicePlatform))
	pointerMode := strings.ToLower(strings.TrimSpace(l.PointerMode))
	return touchPointerModeMismatchGuidance(platform, pointerMode)
}

func choiceHasToolCall(choice *llms.ContentChoice, toolName string) bool {
	if choice == nil {
		return false
	}
	for _, call := range choice.ToolCalls {
		if call.FunctionCall != nil && toolNameEqual(call.FunctionCall.Name, toolName) {
			return true
		}
	}
	return false
}

func touchPointerModeMismatchGuidance(platform, pointerMode string) string {
	var want string
	switch platform {
	case "android":
		want = "touchscreen"
	case "ios", "ipados":
		want = "touchpad"
	default:
		return ""
	}
	if pointerMode == "" || pointerMode == want {
		return ""
	}
	deviceType := "Android"
	if want == "touchpad" {
		deviceType = "iOS"
	}
	return fmt.Sprintf(`touch_gesture produced no visible screen change, and the connected platform is %s while [basic_settings.device].device_type derives hid.pointer_mode=%q. Stop operation here because the touch mode likely does not match the target. Please switch [basic_settings.device].device_type to %q, reboot the board so the USB descriptor changes, and retry.`, deviceType, pointerMode, deviceType)
}

func toolNameEqual(got, want string) bool {
	return strings.EqualFold(strings.TrimSpace(got), strings.TrimSpace(want))
}

func isRunPausingTool(name string) bool {
	return toolNameEqual(name, toolWaitForWakeup)
}

func waitForWakeupFinalAnswer(step *schema.AgentStep) string {
	if step != nil {
		if content := toolContentFromAction(step.Action); content != "" {
			return content
		}
		if message := toolObservationMessage(step.Observation); message != "" {
			return message
		}
	}
	return "I will wait for the next wakeup."
}

func toolObservationMessage(observation string) string {
	observation = strings.TrimSpace(observation)
	if observation == "" || !strings.HasPrefix(observation, "{") {
		return ""
	}
	var payload struct {
		Message string `json:"message"`
	}
	if err := json.Unmarshal([]byte(observation), &payload); err != nil {
		return ""
	}
	return strings.TrimSpace(payload.Message)
}
