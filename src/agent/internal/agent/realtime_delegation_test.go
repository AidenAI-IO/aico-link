package agent

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"aico-agent/internal/agent/realtimevoice"
	"github.com/tmc/langchaingo/llms"
)

func TestRealtimeDelegationCodexJSONMode(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req responsesRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Error(err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if req.Text == nil || req.Text.Format["type"] != "json_object" || req.Instructions == "" {
			t.Error("missing JSON mode or delegation instructions")
		}
		// Codex checks input messages, not top-level instructions.
		mentionsJSON := false
		var userData string
		for _, item := range req.Input {
			text, _ := item.Content.(string)
			mentionsJSON = mentionsJSON || strings.Contains(strings.ToLower(text), "json")
			if item.Role == "user" {
				userData = text
			}
		}
		if !json.Valid([]byte(userData)) || !strings.Contains(userData, "Open Clock") {
			t.Errorf("missing or invalid delegation data: %q", userData)
		}
		if !mentionsJSON {
			http.Error(w, "input messages must mention JSON", http.StatusBadRequest)
			return
		}
		const decision = `{"actions":[{"action":"create","kind":"gui","task":"Open Clock"}]}`
		fmt.Fprintf(w, `data: {"type":"response.completed","response":{"status":"completed","output":[{"type":"message","content":[{"type":"output_text","text":%q}]}]}}`+"\n\n", decision)
	}))
	defer server.Close()

	model := newResponsesModel(server.URL, "test-model", "", server.Client(), responsesModelOptions{dialect: responsesDialectCodex})
	rt := &Runtime{models: &testModelResolver{model: model}}
	event := realtimevoice.Event{
		Kind:       realtimevoice.EventDelegationCreated,
		Delegation: &realtimevoice.Delegation{Objective: "Open Clock"},
	}
	actions, err := rt.DecideRealtimeDelegation(t.Context(), event, nil)
	if err != nil || len(actions) != 1 || actions[0].Action != "create" {
		t.Fatalf("delegation actions = %#v, err = %v", actions, err)
	}
}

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
