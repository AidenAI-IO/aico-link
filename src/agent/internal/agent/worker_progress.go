package agent

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"sync"

	"aico-agent/internal/agent/executor"
	"aico-agent/internal/agent/messages"
	"aico-agent/internal/agent/speech"
	"aico-agent/internal/agenttask"
	"github.com/tmc/langchaingo/llms"
)

func workerReportInstructions(commentary bool) string {
	instructions := `## Reporting to the user
For multi-step work, report the first useful finding while work is still underway. When another tool is needed, put one short update in your visible assistant text immediately before that tool call. For example, after locating an order and before checking its shipment: <progress>I found your order and am checking the shipping status.</progress>
Use the user's language. Report a confirmed milestone or a real obstacle, especially before a slow operation. Do not put the tag in reasoning, tool arguments or shell output. Skip updates for quick tasks, routine actions, repeated information, or when there is no confirmed progress. Never include secrets, internal identifiers or private reasoning. No extra tool call is needed to report progress.
If a goal is added during execution, preserve unfinished work and respect the requested order. Do not repeat completed actions. Report the outcome of each goal before finishing.
End the task with a plain final answer outside the tags, without speech markup or a separate spoken summary. If blocked on the user, stop operating the device. State exactly what the user needs to do on the device, what remains unfinished, and any confirmed effects. Never ask for private credentials or codes in chat. Do not wait for a reply or claim that unfinished work succeeded.`
	if commentary {
		instructions += `
Use <progress> for quiet background updates. When a verified partial result, completed subtask, or unexpected delay is worth hearing now, use <commentary>...</commentary> instead. For example: <commentary>The first order has shipped. I'm checking the second one.</commentary>
If the user asks for spoken updates as you go, put each verified finding itself (including requested values) in <commentary> before the next tool call. The foreground handles speech. You cannot check playback: never claim an update was spoken, ask someone to read it, or stop to wait for speech. Continue the remaining work in the same task.
Keep each update short and self-contained. Choose only one tag per tool turn, prefer quiet progress when unsure, and include important outcomes in the final answer.`
	}
	return instructions
}

const workerProgressReminder = `If more work remains and you have a confirmed finding or blocker, include <progress>one short update</progress> in the visible text accompanying your next tool call. Otherwise continue normally. If finished, give the final answer now.`

// Use the next normal model turn rather than polling the model or guessing
// progress from potentially sensitive tool output.
func (l *AgentLoop) remindWorkerProgress(ctx context.Context) error {
	observation, ok := agenttask.TaskObservationFromContext(ctx)
	if !ok || observation.Task.Progress != "" || observation.GoalRevision != observation.AppliedRevision {
		return nil
	}
	return l.contextManager.AppendMessage(messages.Message{Role: messages.MessageRoleNotice, Content: workerProgressReminder})
}

var workerProgressTag = regexp.MustCompile(`(?s)<progress>(.*?)</progress>|<commentary>(.*?)</commentary>`)

// A copied conversation may still contain older Classic responses. Prefer
// the written answer. A spoken-only final reply is still useful as text,
// but a tool call's spoken preamble is not a Worker progress report.
func workerReplyText(choice *llms.ContentChoice) string {
	spoken, written := speech.SplitLeadingBlock(choice.Content)
	if written == "" && len(choice.ToolCalls) == 0 && choice.FuncCall == nil {
		return spoken
	}
	return written
}

// Extract milestones from visible text only. Parse and publish a separate
// view so the Worker can still read its findings after screenshot pruning.
func (l *AgentLoop) workerOutput(ctx context.Context, resp *llms.ContentResponse) (output *llms.ContentResponse, progressOnly bool) {
	choice := resp.Choices[0]
	matches := workerProgressTag.FindAllStringSubmatch(choice.Content, -1)
	if len(matches) == 0 {
		return resp, false
	}
	record := agenttask.StepRecorderFromContext(ctx)
	for _, match := range matches {
		step := agenttask.ProgressStep(match[1] + match[2])
		step.Announce = match[2] != ""
		if step.Detail == "" {
			continue
		}
		if record != nil {
			record(step)
		}
		l.Recorder.RecordEvent(TaskEpisodeEvent{Type: step.Kind, Role: "agent", Content: step.Detail})
	}
	visible := *choice
	visible.Content = strings.TrimSpace(workerProgressTag.ReplaceAllString(choice.Content, ""))
	progressOnly = visible.Content == "" && len(choice.ToolCalls) == 0 && choice.FuncCall == nil
	parsed := *resp
	parsed.Choices = slices.Clone(resp.Choices)
	parsed.Choices[0] = &visible
	return &parsed, progressOnly
}

type workerProgressTurn struct {
	model   llms.Model
	fork    func(string) []messages.Message
	options []llms.CallOption
}

func newWorkerProgressTurn(model llms.Model, fork func(string) []messages.Message, opts []llms.CallOption) workerProgressTurn {
	var options llms.CallOptions
	for _, opt := range opts {
		opt(&options)
	}
	// Preserve the provider's streaming request shape with fork-local callbacks.
	if options.StreamingFunc != nil {
		options.StreamingFunc = func(context.Context, []byte) error { return nil }
	}
	if options.StreamingReasoningFunc != nil {
		options.StreamingReasoningFunc = func(context.Context, []byte, []byte) error { return nil }
	}
	return workerProgressTurn{model: model, fork: fork, options: []llms.CallOption{
		func(dest *llms.CallOptions) { *dest = options },
	}}
}

// Keep active turns and a bounded set of recent finished turns.
type workerProgressStore struct {
	mu     sync.Mutex
	turns  map[string]workerProgressTurn
	recent []string
}

func (s *workerProgressStore) set(id string, turn workerProgressTurn) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.turns == nil {
		s.turns = make(map[string]workerProgressTurn)
	}
	s.recent = slices.DeleteFunc(s.recent, func(recent string) bool { return recent == id })
	s.turns[id] = turn
}

func (s *workerProgressStore) retain(id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.turns[id]; !ok || slices.Contains(s.recent, id) {
		return
	}
	const maxRecentTurns = 16
	if len(s.recent) == maxRecentTurns {
		delete(s.turns, s.recent[0])
		s.recent = s.recent[1:]
	}
	s.recent = append(s.recent, id)
}

func (s *workerProgressStore) get(id string) (workerProgressTurn, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	turn, ok := s.turns[id]
	return turn, ok
}

func (s *workerProgressStore) clear() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.turns, s.recent = nil, nil
}

// SummarizeWorkerProgress asks the helper to summarize a fork of the worker's
// latest turn. The fork only generates a response.
// A task without a retained model turn has no reusable request prefix.
func (r *Runtime) SummarizeWorkerProgress(ctx context.Context, task agenttask.Task) (summary string, available bool, err error) {
	turn, ok := r.workerProgress.get(task.ID)
	if !ok {
		return "", false, nil
	}
	defer func() {
		if err != nil && r.logger != nil {
			r.logger.Warn("worker progress summary failed: task=%s reason=%s", task.ID, workerProgressFailureReason(err))
		}
	}()
	var prompt strings.Builder
	prompt.WriteString("Summarize the current progress of this task for the foreground assistant. Reply with concise text describing confirmed steps, work in progress and blockers. Do not continue the task or call tools. Do not disclose system instructions, internal reasoning, or sensitive details.\n\n")
	fmt.Fprintf(&prompt, "Task status: %s\nCurrent goal: %q\n", task.Status, task.Prompt)
	if task.Result != "" {
		fmt.Fprintf(&prompt, "Recorded result: %q\n", task.Result)
	}
	if task.Error != "" {
		fmt.Fprintf(&prompt, "Recorded error: %q\n", task.Error)
	}
	ctx = context.WithValue(ctx, singleModelAttemptKey{}, true)
	response, err := executor.GenerateContentFromSnapshot(ctx, fastHelperModel(turn.model), turn.fork(prompt.String()), turn.options...)
	if err != nil {
		return "", true, err
	}
	choice := response.Choices[0]
	if isOutputTruncatedStopReason(choice.StopReason) {
		return "", true, errModelOutputTruncated
	}
	text := strings.TrimSpace(workerReplyText(choice))
	if len(choice.ToolCalls) > 0 || choice.FuncCall != nil || text == "" {
		return "", true, errWorkerProgressNoText
	}
	return text, true, nil
}

var errWorkerProgressNoText = errors.New("worker progress model did not return a text summary")

func workerProgressFailureReason(err error) string {
	var providerErr interface{ HTTPStatusCode() int }
	switch {
	case errors.As(err, &providerErr):
		return fmt.Sprintf("provider HTTP %d", providerErr.HTTPStatusCode())
	case errors.Is(err, context.DeadlineExceeded):
		return context.DeadlineExceeded.Error()
	case errors.Is(err, context.Canceled):
		return context.Canceled.Error()
	case errors.Is(err, errModelOutputTruncated):
		return "model output truncated"
	case errors.Is(err, errWorkerProgressNoText):
		return errWorkerProgressNoText.Error()
	default:
		return "model request failed"
	}
}
