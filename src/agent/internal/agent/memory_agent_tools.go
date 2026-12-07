package agent

import (
	"aico-agent/internal/agenttask"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"unicode"
)

// A catalog binds native tool schemas and operations to one working copy.
type memoryOperation[S, A any] struct {
	description string
	schema      map[string]any
	apply       func(*S, A) string
}
type recapTools[S, A any] map[string]memoryOperation[S, A]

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
		bound = append(bound, agenttask.Bind(memoryTool{name: name, description: op.description, schema: op.schema, call: func(input string) (string, error) {
			var args A
			if err := json.Unmarshal([]byte(input), &args); err != nil {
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
	call              func(string) (string, error)
}

func (t memoryTool) Name() string                { return t.name }
func (t memoryTool) Description() string         { return t.description }
func (t memoryTool) ArgsSchema() map[string]any  { return t.schema }
func (t memoryTool) PreserveJSONArguments() bool { return true }
func (t memoryTool) Call(ctx context.Context, input string) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	return t.call(input)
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
// few runs. Outages, cancellation and queue contention are retried freely.
func memoryTaskFailedDefinitively(err error) bool {
	for _, definitive := range []error{errWorkerIncomplete, errModelOutputTruncated, errMemoryTaskUnconfirmed, errMemoryEditsRejected} {
		if errors.Is(err, definitive) {
			return true
		}
	}
	return false
}

// memoryTaskConfirmed accepts a final answer that starts with DONE, ignoring
// case and surrounding punctuation, as in "Done." or "DONE - merged two".
func memoryTaskConfirmed(answer string) bool {
	answer = strings.TrimLeftFunc(answer, func(r rune) bool { return !unicode.IsLetter(r) })
	if len(answer) < len("DONE") || !strings.EqualFold(answer[:len("DONE")], "DONE") {
		return false
	}
	rest := []rune(answer[len("DONE"):])
	return len(rest) == 0 || !unicode.IsLetter(rest[0])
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
