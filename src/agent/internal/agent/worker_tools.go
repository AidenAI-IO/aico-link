package agent

import (
	"context"
	"encoding/json"
	"sort"
	"time"

	"aico-agent/internal/agenttask"
)

type workerOperation[S, A any] struct {
	description string
	schema      map[string]any
	apply       func(*S, A) string
}

// workerTools binds native tool schemas and operations to one working copy.
type workerTools[S, A any] map[string]workerOperation[S, A]

// rejectionRecorder is implemented by a working copy that must know when a
// call could not run: an edit whose arguments did not decode, or calls of the
// same response that the loop dropped (tool is then empty).
type rejectionRecorder interface {
	recordRejectedCall(tool string)
}

// toolCallRecorder is implemented by a working copy that keeps a trace of the
// calls made on it, whatever their result.
type toolCallRecorder interface {
	recordToolCall(tool, input, output string, err error, started time.Time)
}

func (tools workerTools[S, A]) names() []string {
	names := make([]string, 0, len(tools))
	for name := range tools {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

func (tools workerTools[S, A]) bind(work *S) []agenttask.Tool {
	recorder, _ := any(work).(rejectionRecorder)
	tracer, _ := any(work).(toolCallRecorder)
	var bound []agenttask.Tool
	for _, name := range tools.names() {
		op := tools[name]
		tool := workerTool{name: name, description: op.description, schema: op.schema, recorder: recorder}
		tool.call = func(ctx context.Context, input string) (output string, err error) {
			if tracer != nil {
				started := time.Now()
				defer func() { tracer.recordToolCall(name, input, output, err, started) }()
			}
			if unexecutedToolCalls(ctx) > 0 && recorder != nil {
				recorder.recordRejectedCall("")
			}
			var args A
			if err := json.Unmarshal([]byte(input), &args); err != nil {
				if recorder != nil {
					recorder.recordRejectedCall(name)
				}
				return "", err
			}
			return op.apply(work, args), nil
		}
		bound = append(bound, agenttask.Bind(tool))
	}
	return bound
}

type workerTool struct {
	name, description string
	schema            map[string]any
	recorder          rejectionRecorder
	call              func(context.Context, string) (string, error)
}

func (t workerTool) Name() string                { return t.name }
func (t workerTool) Description() string         { return t.description }
func (t workerTool) ArgsSchema() map[string]any  { return t.schema }
func (t workerTool) PreserveJSONArguments() bool { return true }
func (t workerTool) recordRejectedCall(tool string) {
	if t.recorder != nil {
		t.recorder.recordRejectedCall(tool)
	}
}
func (t workerTool) Call(ctx context.Context, input string) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	return t.call(ctx, input)
}
