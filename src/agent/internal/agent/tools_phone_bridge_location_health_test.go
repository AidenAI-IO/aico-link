package agent

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
)

func TestHealthToolRejectsInvalidRequestsBeforeSending(t *testing.T) {
	tests := []struct {
		name  string
		input string
		want  string
	}{
		{"no metrics", `{"metrics":[],"from":"2026-07-01T00:00:00+08:00","to":"2026-07-02T00:00:00+08:00"}`, "at least one"},
		{"unknown metric", `{"metrics":["blood_glucose"],"from":"2026-07-01T00:00:00+08:00","to":"2026-07-02T00:00:00+08:00"}`, "unknown metric"},
		{"no timezone", `{"metrics":["steps"],"from":"2026-07-01T00:00:00","to":"2026-07-02T00:00:00"}`, "RFC3339"},
		{"reversed range", `{"metrics":["steps"],"from":"2026-07-02T00:00:00+08:00","to":"2026-07-01T00:00:00+08:00"}`, "after from"},
		{"hour range too long", `{"metrics":["steps"],"from":"2026-07-01T00:00:00+08:00","to":"2026-07-09T00:00:00+08:00","granularity":"hour"}`, "at most 7 days"},
		{"day range too long", `{"metrics":["sleep"],"from":"2026-01-01T00:00:00+08:00","to":"2026-06-01T00:00:00+08:00"}`, "at most 92 days"},
		{"unknown granularity", `{"metrics":["steps"],"from":"2026-07-01T00:00:00+08:00","to":"2026-07-02T00:00:00+08:00","granularity":"week"}`, "unknown granularity"},
		{"unknown action", `{"action":"delete","metrics":["steps"],"from":"2026-07-01T00:00:00+08:00","to":"2026-07-02T00:00:00+08:00"}`, "unknown action"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// A nil bridge fails any send, so an invalid_arguments result shows
			// the request was rejected before it reached the phone.
			ctx, _ := WithToolError(context.Background())
			out, err := NewHealthTool(nil, nil).Call(ctx, tt.input)
			if err != nil {
				t.Fatalf("Call returned err: %v", err)
			}
			te := ToolErrorFromContext(ctx)
			if te == nil || te.Code != CodeInvalidArguments || !strings.Contains(out, tt.want) {
				t.Fatalf("output = %q error=%#v, want invalid_arguments mentioning %q", out, te, tt.want)
			}
		})
	}
}

func TestLocationToolRejectsUnknownActionBeforeSending(t *testing.T) {
	ctx, _ := WithToolError(context.Background())
	out, err := NewLocationTool(nil, nil).Call(ctx, `{"action":"set"}`)
	if err != nil {
		t.Fatalf("Call returned err: %v", err)
	}
	if te := ToolErrorFromContext(ctx); te == nil || te.Code != CodeInvalidArguments || !strings.Contains(out, "unknown action") {
		t.Fatalf("output = %q error=%#v, want invalid_arguments", out, te)
	}
}

func TestBridgeDataToolRejectsMissingData(t *testing.T) {
	for _, data := range []string{"", "null"} {
		t.Run("data="+data, func(t *testing.T) {
			bridge := newTestPhoneBridgeWithApp(t, func(cmd BridgeCommand) BridgeCommandResponse {
				return BridgeCommandResponse{ID: cmd.ID, Data: json.RawMessage(data)}
			})
			ctx, _ := WithToolError(context.Background())
			out, err := NewLocationTool(bridge, nil).Call(ctx, `{}`)
			if err != nil {
				t.Fatalf("Call returned err: %v", err)
			}
			if te := ToolErrorFromContext(ctx); te == nil || te.Code != CodeToolExecutionFailed {
				t.Fatalf("output = %q error=%#v, want tool_execution_failed", out, te)
			}
		})
	}
}
