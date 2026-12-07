package agent

import (
	"aico-agent/internal/agenttask"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/tmc/langchaingo/agents"
)

// A catalog binds native tool schemas and operations to one working copy.
type memoryOperation[S, A any] struct {
	description string
	schema      map[string]any
	apply       func(*S, A) string
}
type recapTools[S, A any] map[string]memoryOperation[S, A]

// rejectionRecorder is implemented by a working copy that must know when a
// call could not run: an edit whose arguments did not decode, or calls of the
// same response that the loop dropped (tool is then empty).
type rejectionRecorder interface {
	recordRejectedCall(tool string)
}

func (tools recapTools[S, A]) names() []string {
	names := make([]string, 0, len(tools))
	for name := range tools {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}
func (tools recapTools[S, A]) bind(work *S) []agenttask.Tool {
	var bound []agenttask.Tool
	for _, name := range tools.names() {
		op := tools[name]
		bound = append(bound, agenttask.Bind(memoryTool{name: name, description: op.description, schema: op.schema, call: func(ctx context.Context, input string) (string, error) {
			if unexecutedToolCalls(ctx) > 0 {
				if recorder, ok := any(work).(rejectionRecorder); ok {
					recorder.recordRejectedCall("")
				}
			}
			var args A
			if err := json.Unmarshal([]byte(input), &args); err != nil {
				if recorder, ok := any(work).(rejectionRecorder); ok {
					recorder.recordRejectedCall(name)
				}
				return "", err
			}
			return op.apply(work, args), nil
		}}))
	}
	return bound
}

type memoryTool struct {
	name, description string
	schema            map[string]any
	call              func(context.Context, string) (string, error)
}

func (t memoryTool) Name() string                { return t.name }
func (t memoryTool) Description() string         { return t.description }
func (t memoryTool) ArgsSchema() map[string]any  { return t.schema }
func (t memoryTool) PreserveJSONArguments() bool { return true }
func (t memoryTool) Call(ctx context.Context, input string) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	return t.call(ctx, input)
}

var (
	// errMemoryTaskUnconfirmed reports a final answer that does not confirm
	// the work, such as a refusal, so staged edits are not committed.
	errMemoryTaskUnconfirmed = errors.New("memory task returned without confirming completion")
	// errMemoryEditsRejected reports staged edits that failed validation.
	errMemoryEditsRejected = errors.New("memory validation rejected the staged edits")
)

// memoryTaskFailedDefinitively reports a failure that the same material is
// likely to repeat. Producers count these and give up on the material after a
// few runs. Outages, cancellation and queue contention are retried freely. A
// model that keeps returning neither a tool call nor an answer has not done
// the work: a recap must end with DONE even when nothing changes.
func memoryTaskFailedDefinitively(err error) bool {
	for _, definitive := range []error{errWorkerIncomplete, errModelOutputTruncated, errMemoryTaskUnconfirmed, errMemoryEditsRejected, agents.ErrAgentNoReturn} {
		if errors.Is(err, definitive) {
			return true
		}
	}
	return false
}

// recapStepTimeout is the time a recap run is given per step. A recap makes
// one tool call per step, so its deadline grows with its step budget.
const recapStepTimeout = 8 * time.Second

// recapRunError classifies a recap that ran out of its own time as incomplete
// work, which counts toward the material's failures, so a batch too large to
// finish cannot block later material forever. recap carries the recap's own
// deadline. A provider attempt that times out while the recap still has time
// is an outage, and a deadline or cancellation from the caller, such as
// foreground work taking over, is not counted either.
func recapRunError(recap, caller context.Context, err error) error {
	if errors.Is(err, context.DeadlineExceeded) && errors.Is(recap.Err(), context.DeadlineExceeded) && caller.Err() == nil {
		return fmt.Errorf("%w: the recap ran out of time: %w", errWorkerIncomplete, err)
	}
	return err
}

// memoryTaskConfirmed accepts a final answer that is the word DONE on its own,
// ignoring case, surrounding spaces, Markdown emphasis and closing punctuation,
// as in "Done." or "**DONE!**". A question, a refusal or any further text is not
// a confirmation.
func memoryTaskConfirmed(answer string) bool {
	answer = strings.TrimSpace(answer)
	answer = strings.Trim(answer, "*_`\"' ")
	answer = strings.TrimRight(answer, ".!。！")
	answer = strings.Trim(answer, "*_`\"' ")
	return strings.EqualFold(answer, "DONE")
}

// A producer can only commit the working copy owned by its own submission.
func submitMemoryTask(ctx context.Context, manager *agenttask.Manager, req agenttask.Request) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	req.Kind, req.Silent = agenttask.KindRecap, true
	req.SystemPrompt += "\nCall one tool at a time. After all work is complete, reply with DONE."
	submit := manager.Submit
	if memoryMaintenanceIdle(ctx) {
		submit = manager.SubmitIfIdle
	}
	task, err := submit(req)
	if err != nil {
		return err
	}
	result, err := manager.Wait(ctx, task.ID)
	if err != nil {
		_, _, _ = manager.Cancel(task.ID)
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	switch result.Status {
	case agenttask.StatusCancelled:
		return context.Canceled
	case agenttask.StatusCompleted:
		if memoryTaskConfirmed(result.Result) {
			return nil
		}
		return fmt.Errorf("%w: %q", errMemoryTaskUnconfirmed, truncateRunes(strings.TrimSpace(result.Result), 200))
	default:
		if result.Err != nil {
			return result.Err
		}
		return errors.New(result.Error)
	}
}
