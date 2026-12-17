package agent

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// Each worker execution has its own file so a restart leaves the last
// completed step readable, even if the worker never reached its final answer.
const recapTraceLimit = 100

type recapTrace struct {
	file   *os.File
	logger *Logger
}

type recapTraceEvent struct {
	At        time.Time `json:"at"`
	Status    string    `json:"status"`
	TaskID    string    `json:"task_id,omitempty"`
	Purpose   string    `json:"purpose,omitempty"`
	Tool      string    `json:"tool,omitempty"`
	ErrorCode string    `json:"error_code,omitempty"`
}

func startRecapTrace(configDir, taskID, purpose string, started time.Time, logger *Logger) *recapTrace {
	if configDir == "" {
		return nil
	}
	dir := filepath.Join(configDir, "log", "recap")
	err := os.MkdirAll(dir, 0o700)
	var file *os.File
	if err == nil {
		// CreateTemp rejects separators in the pattern and opens the file 0600.
		file, err = os.CreateTemp(dir, started.UTC().Format("20060102T150405.000000000Z")+"-"+taskID+"-*.jsonl")
	}
	if err != nil {
		logger.Warn("open recap trace for %s: %v", taskID, err)
		return nil
	}
	trace := &recapTrace{file: file, logger: logger}
	trace.write(recapTraceEvent{Status: "started", TaskID: taskID, Purpose: truncateForLog(purpose, 160)})
	if err := pruneRecapTraces(dir, filepath.Base(file.Name())); err != nil {
		logger.Warn("prune recap traces: %v", err)
	}
	return trace
}

func pruneRecapTraces(dir, current string) error {
	// ReadDir sorts timestamp-prefixed names. Keep the current trace even
	// if the board's clock moved backwards since the last boot.
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	var previous []string
	for _, entry := range entries {
		if entry.Type().IsRegular() && strings.HasSuffix(entry.Name(), ".jsonl") && entry.Name() != current {
			previous = append(previous, entry.Name())
		}
	}
	for len(previous) >= recapTraceLimit {
		if err := os.Remove(filepath.Join(dir, previous[0])); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		previous = previous[1:]
	}
	return nil
}

func (t *recapTrace) write(event recapTraceEvent) {
	event.At = time.Now().UTC()
	if err := json.NewEncoder(t.file).Encode(event); err != nil {
		t.logger.Warn("write recap trace: %v", err)
	}
}

func (t *recapTrace) toolResult(call ToolCall, result ToolResult) {
	event := recapTraceEvent{Status: "tool_returned", Tool: call.Spec.Name}
	if result.Error != nil {
		event.Status, event.ErrorCode = "tool_failed", result.Error.Code
	} else if strings.HasPrefix(result.Output, call.Spec.Name+" rejected:") {
		event.Status = "tool_rejected"
	}
	t.write(event)
}

func (t *recapTrace) finish(answer string, runErr error) {
	event := recapTraceEvent{Status: "confirmed"}
	switch {
	case errors.Is(runErr, context.Canceled):
		event.Status = "cancelled"
	case runErr != nil:
		event.Status = "failed"
		switch {
		case errors.Is(runErr, context.DeadlineExceeded):
			event.ErrorCode = "deadline_exceeded"
		case errors.Is(runErr, errWorkerIncomplete):
			event.ErrorCode = "worker_incomplete"
		case errors.Is(runErr, errModelOutputTruncated):
			event.ErrorCode = "output_truncated"
		default:
			event.ErrorCode = "worker_error"
			if isLLMTurnFailureSource(runErr) {
				event.ErrorCode = TurnFailureFromError(runErr).Code
			}
		}
	case !memoryTaskConfirmed(answer):
		event.Status = "unconfirmed"
	}
	t.write(event)
	if err := t.file.Close(); err != nil {
		t.logger.Warn("close recap trace: %v", err)
	}
}
