package agent

import (
	"testing"

	"github.com/tmc/langchaingo/llms"
)

func TestDecodeDelegationActionsRequiresExplicitNoop(t *testing.T) {
	for _, tc := range []struct {
		content, stop, failure string
	}{
		{`{"actions":[]}`, "stop", ""},
		{`{"actions":[]}`, "length", "truncated"},
		{``, "stop", "empty_response"},
		{`{"actions":`, "stop", "malformed_json"},
		{`{}`, "stop", "invalid_schema"},
		{`{"actions":null}`, "stop", "invalid_schema"},
		{`{"actions":{}}`, "stop", "invalid_schema"},
	} {
		actions, err := decodeDelegationActions(&llms.ContentResponse{Choices: []*llms.ContentChoice{
			{Content: tc.content, StopReason: tc.stop},
		}})
		if tc.failure == "" {
			if err != nil || actions == nil || len(actions) != 0 {
				t.Fatalf("explicit no-op: actions=%#v err=%v", actions, err)
			}
		} else if err == nil || DelegationFailureReason(err) != tc.failure || actions != nil {
			t.Errorf("%q (%s): actions=%#v err=%v, want %s", tc.content, tc.stop, actions, err, tc.failure)
		}
	}
}
