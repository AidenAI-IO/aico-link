package agent

import (
	"context"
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
