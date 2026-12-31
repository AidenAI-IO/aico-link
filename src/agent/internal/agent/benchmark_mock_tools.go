package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"aico-agent/internal/agenttask"
	"github.com/google/uuid"
	langtools "github.com/tmc/langchaingo/tools"
)

// benchmarkMockTools replaces device execution only. Descriptions, schemas,
// availability filtering, and post-action screenshot verification stay native;
// the verification screenshots come from the fixture's screen provider.
// Real device suites never enable this mode.
func benchmarkMockTools(cfg Config, tools []langtools.Tool) []langtools.Tool {
	if !cfg.Benchmark.MockTools {
		return tools
	}
	endpoint := strings.TrimRight(cfg.EnvironmentBridge.Endpoint, "/")
	result := make([]langtools.Tool, len(tools))
	for i, tool := range tools {
		result[i] = tool
		// Device-facing tools are the input and bridge categories; a new device
		// tool joins the mock automatically when its spec declares one of them.
		switch builtInToolSpecMetadata[tool.Name()].Category {
		case "input", "bridge":
			if action, ok := tool.(*postActionScreenshotTool); ok {
				decorated := *action
				decorated.inner = &benchmarkMockTool{Tool: action.inner, endpoint: endpoint, taskID: cfg.EnvironmentBridge.BenchmarkTaskID}
				result[i] = &decorated
				continue
			}
			result[i] = &benchmarkMockTool{Tool: tool, endpoint: endpoint, taskID: cfg.EnvironmentBridge.BenchmarkTaskID}
		}
	}
	return result
}

// Local fixtures must not inherit a host proxy or redirect outside their URL.
var benchmarkMockClient = &http.Client{
	Timeout:       30 * time.Second,
	Transport:     &http.Transport{Proxy: nil},
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
}

type benchmarkMockTool struct {
	langtools.Tool
	endpoint string
	taskID   string
}

func (t *benchmarkMockTool) ArgsSchema() map[string]any {
	if structured, ok := t.Tool.(structuredInputTool); ok {
		return structured.ArgsSchema()
	}
	return genericToolParameters()
}

func (t *benchmarkMockTool) Call(ctx context.Context, input string) (string, error) {
	body, err := json.Marshal(map[string]string{"input": input})
	if err != nil {
		return "", err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, t.endpoint+"/api/tools/"+t.Name(), bytes.NewReader(body))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/json")
	if t.taskID != "" {
		req.Header.Set("benchmark-task-id", t.taskID)
	}
	client := benchmarkMockClient
	if observation, ok := agenttask.TaskObservationFromContext(ctx); ok && observation.StreamSink != nil {
		// The fixture needs production task identity, distinct from the worker's
		// environment route. These headers never enter model-visible arguments.
		req.Header.Set("X-Aico-Backend-Task-ID", observation.Task.ID)
		if callID, ok := ctx.Value(benchmarkToolCallContextKey{}).(string); ok {
			req.Header.Set("X-Aico-Benchmark-Call-ID", callID)
		}
		dispatchID := uuid.NewString()
		req.Header.Set("X-Aico-Benchmark-Dispatch-ID", dispatchID)
		if recorder, ok := observation.StreamSink.(*CollaborationRecorder); ok &&
			(builtInToolSpecMetadata[t.Name()].Category == "input" || t.Name() == "open_app") &&
			!isBenchmarkDiscoveryCall(t.Name(), input) {
			recorder.Record("device.input", "backend", observation.Task.ID, "",
				map[string]string{
					"tool":        t.Name(),
					"call_id":     req.Header.Get("X-Aico-Benchmark-Call-ID"),
					"dispatch_id": dispatchID,
				}, nil)
		}
		copyClient := *benchmarkMockClient
		copyClient.Timeout = 150 * time.Second // bounded collaboration fixture gate budget
		client = &copyClient
	}
	resp, err := client.Do(req)
	if err != nil {
		return "", fmt.Errorf("benchmark mock tool %s: %w", t.Name(), err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("benchmark mock tool %s returned HTTP %d", t.Name(), resp.StatusCode)
	}
	var result struct {
		Output  string `json:"output"`
		IsError bool   `json:"is_error"`
		Error   string `json:"error"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1024*1024)).Decode(&result); err != nil {
		return "", fmt.Errorf("decode benchmark mock tool %s: %w", t.Name(), err)
	}
	if result.IsError {
		te := NewToolError(CodeToolExecutionFailed, firstNonEmptyString([]string{result.Error, result.Output, "mock tool failed"}))
		SetToolError(ctx, te)
		return toolErrorString(te), nil
	}
	return result.Output, nil
}

func isBenchmarkDiscoveryCall(tool, input string) bool {
	if tool != "quick_action" {
		return false
	}
	var args struct {
		List   bool   `json:"list"`
		Action string `json:"action"`
	}
	return json.Unmarshal([]byte(input), &args) == nil && (args.List || args.Action == "list")
}

func (cfg Config) headlessBenchmark() bool {
	return cfg.Benchmark.Headless && cfg.Benchmark.Token != ""
}

// benchmarkHeadlessTools keeps unavailable hardware services out of memory/shell
// evaluations. This is explicit container configuration, never inferred on devices.
func benchmarkHeadlessTools(cfg Config, tools []langtools.Tool) []langtools.Tool {
	if !cfg.headlessBenchmark() {
		return tools
	}
	result := make([]langtools.Tool, 0, len(tools))
	for _, tool := range tools {
		// read_image is an observation tool that reads local files, not the display.
		if tool.Name() != toolReadImage {
			switch builtInToolSpecMetadata[tool.Name()].Category {
			case "input", "bridge", "observation":
				continue
			}
		}
		result = append(result, tool)
	}
	return result
}
