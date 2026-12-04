package agent

import (
	"aico-agent/internal/agenttask"
	"context"
	"encoding/json"
	"errors"
	"sort"
	"strings"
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
		if strings.EqualFold(strings.TrimSpace(result.Result), "DONE") {
			return nil
		}
		return errors.New("memory task returned without confirming completion")
	default:
		return errors.New(result.Error)
	}
}
