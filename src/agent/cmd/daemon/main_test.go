package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"aico-agent/internal/agent"
	"aico-agent/internal/agent/agentpath"
	"aico-agent/internal/agent/contextmanager"
	"aico-agent/internal/agent/messages"
	"aico-agent/internal/agent/realtimevoice"
	"aico-agent/internal/agent/tokencounter"
	"aico-agent/internal/agenttask"
	"aico-agent/internal/logging"
	streamcontract "aico-agent/internal/stream"
)

func TestDaemonDeviceTypeFlag(t *testing.T) {
	fs := flag.NewFlagSet("daemon", flag.ContinueOnError)
	deviceType := registerDeviceTypeFlag(fs)
	if err := fs.Parse([]string{"--device-type", "android"}); err != nil {
		t.Fatalf("Parse() error = %v", err)
	}
	if *deviceType != "android" {
		t.Fatalf("device type flag = %q, want android", *deviceType)
	}
}

func TestRealtimeSessionConfigUsesAgentPrompt(t *testing.T) {
	cfg := agent.Config{
		Instruction: "legacy phone automation prompt",
		Prompt:      "speak naturally",
		VoiceModel: agent.VoiceModelConfig{
			Provider:          realtimevoice.ProviderQwen,
			Voice:             "custom-voice",
			InputAudioFormat:  "pcm",
			OutputAudioFormat: "pcm",
		},
	}
	got, _ := realtimeSessionSetup(cfg, nil, nil, false)
	if got.Voice != "custom-voice" || strings.Count(got.Instructions, "\n\n"+cfg.Prompt+"\n\n") != 1 {
		t.Fatalf("unexpected realtime session config: %+v", got)
	}
	if strings.Contains(got.Instructions, cfg.Instruction) {
		t.Fatal("realtime session reused the legacy agent instruction")
	}
}

func TestRealtimeSessionConfigIncludesConfiguredResponseLanguage(t *testing.T) {
	for _, tc := range []struct{ locale, language string }{
		{"zh-CN", "简体中文"}, {"en-US", "English"}, {"", "English"},
	} {
		for _, provider := range []string{"openai", "qwen", "gemini"} {
			cfg := agent.Config{Locale: tc.locale, VoiceModel: agent.VoiceModelConfig{Provider: provider}}
			session, _ := realtimeSessionSetup(cfg, nil, nil, false)
			if !strings.Contains(session.Instructions, tc.language) || strings.Contains(session.Instructions, "<tts>") {
				t.Fatalf("%s/%s: expected spoken instructions in %s: %s", provider, tc.locale, tc.language, session.Instructions)
			}
		}
	}
}

// The realtime model gets the same user profile section the backend system
// prompt ends with, so saved preferences apply in voice replies too.
func TestRealtimeSessionConfigEndsWithUserProfile(t *testing.T) {
	configDir := t.TempDir()
	memories := agent.NewMemoryManager(filepath.Join(configDir, "memory"))
	runtime := agent.NewRuntimeWithDeps(agent.Config{ConfigDir: configDir}, nil, memories, agent.NewBuiltinToolSet(agent.HIDConfig{}, agent.AudioConfig{}, agent.SearchConfig{}, agent.ProxyConfig{}), agent.NewSkillIndex())
	defer runtime.Close()
	store := memories.EnsureLongTermStore(filepath.Join(configDir, "memory"))
	if _, err := store.AddMemory(context.Background(), agent.MemoryItem{Type: "preference", Priority: 80, Confidence: 0.9, Content: "Prefers metric units.", EvidenceExcerpts: []string{"use metric"}}); err != nil {
		t.Fatal(err)
	}
	cfg := agent.Config{ConfigDir: configDir}
	session, _ := realtimeSessionSetup(cfg, runtime, nil, false)
	got := session.Instructions
	if !strings.HasSuffix(got, "\n- (preference) Prefers metric units.") || !strings.Contains(got, "\n\n## User profile\n") {
		t.Fatalf("realtime instructions do not end with the user profile:\n%s", got)
	}

	wire := agent.RealtimeProviderInstructions(got, time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC), "UTC", "Connected app summary.")
	if !strings.Contains(wire, "Prefers metric units.") || !strings.Contains(wire, "2026-01-02 03:04:05") || !strings.HasSuffix(wire, "Connected app summary.") {
		t.Fatalf("missing provider context: %q", wire)
	}
	for _, tool := range []string{"recall_memory", "save_memory", "recall_session_chunks"} {
		if strings.Contains(wire, tool) {
			t.Fatalf("realtime profile advertised backend tool %q", tool)
		}
	}

	// A failed read keeps the section the stored user context carries rather
	// than dropping it.
	if err := runtime.PrepareUserContext(got); err != nil {
		t.Fatal(err)
	}
	if _, err := agent.InitializeContextManager(got, agentpath.UserContextManagerSessionFolder(configDir), nil); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(configDir, "memory", "long_term", "index.yaml"), []byte("memories: [unterminated"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := runtime.UserProfilePrompt(context.Background()); err == nil {
		t.Fatal("corrupt memory index did not fail the profile read")
	}
	if kept, _ := realtimeSessionSetup(cfg, runtime, nil, false); kept.Instructions != got {
		t.Fatalf("failed profile read changed the instructions:\n%s", kept.Instructions)
	}
}

func TestRealtimeClientTurnEndpointDetectsSilenceAfterSpeech(t *testing.T) {
	endpoint := &realtimeClientTurnEndpoint{}
	speech := make([]byte, 640)
	for i := 0; i < len(speech); i += 2 {
		binary.LittleEndian.PutUint16(speech[i:], uint16(1000))
	}
	start := time.Unix(0, 0)
	if !endpoint.Observe(speech, start) {
		t.Fatal("speech PCM was not detected")
	}
	if endpoint.Due(start.Add(realtimeClientTurnEndpointSilence - time.Millisecond)) {
		t.Fatal("endpoint became due before the configured silence duration")
	}
	if !endpoint.Due(start.Add(realtimeClientTurnEndpointSilence)) {
		t.Fatal("endpoint did not become due after the configured silence duration")
	}
	endpoint.Reset()
	if endpoint.Due(start.Add(time.Second)) {
		t.Fatal("reset endpoint remained active")
	}
}

func TestClassicAgentTaskToolsAreNonBlocking(t *testing.T) {
	runner := &fakeBackgroundTaskRunner{
		started: make(chan string, 1),
		release: make(chan struct{}),
	}
	manager := agenttask.NewManager(runner)
	defer manager.Close()
	executor := realtimeVoiceToolExecutor{tasks: manager}

	startedAt := time.Now()
	output := executor.call(context.Background(), realtimeCreateTaskTool, `{"task":"open settings"}`)
	if time.Since(startedAt) > 100*time.Millisecond {
		t.Fatal("create_agent_task blocked on background execution")
	}
	var created agenttask.Task
	if err := json.Unmarshal([]byte(output), &created); err != nil {
		t.Fatalf("decode created task: %v", err)
	}
	if created.Status != agenttask.StatusQueued || created.ID == "" {
		t.Fatalf("created task = %+v", created)
	}
	if tasks := decodeRealtimeTaskQuery(t, output); len(tasks) != 1 || tasks[0].ID != created.ID {
		t.Fatalf("create did not list the new task: %s", output)
	}
	// The foreground does not see the kind; the queued task is GUI work.
	if queued, ok := manager.Query(created.ID); !ok || queued.Kind != agenttask.KindGUI {
		t.Fatalf("queued task = %+v", queued)
	}

	select {
	case <-runner.started:
	case <-time.After(time.Second):
		t.Fatal("background task did not start")
	}
	running := decodeRealtimeTaskQuery(t, executor.call(context.Background(), realtimeQueryTaskTool, fmt.Sprintf(`{"task_id":%q}`, created.ID)))
	if len(running) != 1 || running[0].Status != agenttask.StatusRunning {
		t.Fatalf("query output = %+v, want the running task", running)
	}
	other, err := manager.Create("check the calendar")
	if err != nil {
		t.Fatal(err)
	}
	updatedOutput := executor.call(context.Background(), realtimeUpdateTaskTool, fmt.Sprintf(`{"task_id":%q,"task":"open display settings"}`, created.ID))
	var updated agenttask.Task
	if err := json.Unmarshal([]byte(updatedOutput), &updated); err != nil {
		t.Fatalf("decode updated task: %v", err)
	}
	if updated.Prompt != "open display settings" || updated.Status != agenttask.StatusRunning {
		t.Fatalf("updated task = %+v", updated)
	}
	// Omitting task_id must surface the same work, so the foreground can check
	// what it already started before creating more.
	outstanding := decodeRealtimeTaskQuery(t, executor.call(context.Background(), realtimeQueryTaskTool, `{}`))
	if len(outstanding) != 2 || outstanding[0].ID != other.ID || outstanding[1].ID != created.ID || outstanding[1].Prompt != updated.Prompt {
		t.Fatalf("query-all output = %+v, want the queued task and updated goal", outstanding)
	}
	if tasks := decodeRealtimeTaskQuery(t, updatedOutput); !reflect.DeepEqual(tasks, outstanding) {
		t.Fatalf("update listed %+v, want %+v", tasks, outstanding)
	}
	cancelled := executor.call(context.Background(), realtimeCancelTaskTool, fmt.Sprintf(`{"task_id":%q}`, created.ID))
	var cancelling agenttask.Task
	if err := json.Unmarshal([]byte(cancelled), &cancelling); err != nil || cancelling.Status != agenttask.StatusCancelling {
		t.Fatalf("cancel output = %s, error = %v", cancelled, err)
	}
	tasks := decodeRealtimeTaskQuery(t, cancelled)
	if len(tasks) != 2 || tasks[0].ID != other.ID || tasks[1].ID != created.ID ||
		(tasks[1].Status != agenttask.StatusCancelling && tasks[1].Status != agenttask.StatusCancelled) {
		t.Fatalf("cancel did not list both tasks with the latest status: %s", cancelled)
	}
}

func TestClassicQueryTaskWithoutTaskIDListsOutstandingWork(t *testing.T) {
	runner := &fakeBackgroundTaskRunner{started: make(chan string, 1), release: make(chan struct{})}
	manager := agenttask.NewManager(runner)
	defer manager.Close()
	executor := realtimeVoiceToolExecutor{tasks: manager}

	// With nothing outstanding the result is an empty list, not null: the model
	// reads both modes of the tool as a list of tasks.
	if got := executor.call(context.Background(), realtimeQueryTaskTool, `{}`); got != `{"tasks":[]}` {
		t.Fatalf("query-all output = %s, want an empty task list", got)
	}
	created, err := manager.Create("open settings")
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-runner.started:
	case <-time.After(time.Second):
		t.Fatal("background task did not start")
	}
	outstanding := decodeRealtimeTaskQuery(t, executor.call(context.Background(), realtimeQueryTaskTool, `{}`))
	if len(outstanding) != 1 || outstanding[0].ID != created.ID {
		t.Fatalf("query-all output = %+v, want %s", outstanding, created.ID)
	}

	queued, err := manager.Create("read the battery level")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := manager.Submit(agenttask.Request{Prompt: "silent maintenance", Silent: true}); err != nil {
		t.Fatal(err)
	}
	for _, tool := range []string{realtimeQueryTaskTool, realtimeCancelTaskTool, realtimeUpdateTaskTool} {
		t.Run(tool, func(t *testing.T) {
			args := `{"task_id":"task_missing"}`
			if tool == realtimeUpdateTaskTool {
				args = `{"task_id":"task_missing","task":"change the goal"}`
			}
			result := executor.call(t.Context(), tool, args)
			var missing struct {
				Error string           `json:"error"`
				Tasks []agenttask.Task `json:"tasks"`
			}
			if err := json.Unmarshal([]byte(result), &missing); err != nil {
				t.Fatal(err)
			}
			if missing.Error != "agent task not found" {
				t.Fatalf("missing ID was not reported as an error: %s", result)
			}
			if len(missing.Tasks) != 2 || missing.Tasks[0].ID != queued.ID || missing.Tasks[0].Status != agenttask.StatusQueued ||
				missing.Tasks[1].ID != created.ID || missing.Tasks[1].Status != agenttask.StatusRunning || missing.Tasks[1].Prompt != created.Prompt {
				t.Fatalf("expected only the queued and running user tasks: %s", result)
			}
		})
	}
}

func TestClassicCancelCompletedTaskSuppressesAndRedactsPendingResult(t *testing.T) {
	manager := agenttask.NewManager(staticTaskRunner{result: "stale private result"})
	defer manager.Close()
	executor := realtimeVoiceToolExecutor{tasks: manager}
	task, err := manager.Create("old request")
	if err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		if current, ok := manager.Query(task.ID); ok && current.Status == agenttask.StatusCompleted {
			break
		}
		time.Sleep(time.Millisecond)
	}
	claimed := manager.DrainTerminalTasks()
	if len(claimed) != 1 {
		t.Fatalf("claimed terminal tasks = %+v", claimed)
	}
	// A pending result can be suppressed, but its goal can no longer be
	// updated. Suggest the ID only where useful and never return the result.
	for _, tc := range []struct {
		tool   string
		args   string
		wantID bool
	}{
		{realtimeQueryTaskTool, `{"task_id":123}`, true},
		{realtimeCancelTaskTool, `{}`, true},
		{realtimeUpdateTaskTool, `{"task_id":"missing","task":"new request"}`, false},
	} {
		output := executor.call(t.Context(), tc.tool, tc.args)
		var reply struct {
			Error string           `json:"error"`
			Tasks []agenttask.Task `json:"tasks"`
		}
		if err := json.Unmarshal([]byte(output), &reply); err != nil || reply.Error == "" || reply.Tasks == nil || strings.Contains(output, "stale private result") {
			t.Fatalf("%s invalid ID result = %s, err = %v", tc.tool, output, err)
		}
		if tc.wantID && (len(reply.Tasks) != 1 || reply.Tasks[0].ID != task.ID) || !tc.wantID && len(reply.Tasks) != 0 {
			t.Fatalf("%s suggested the wrong tasks: %s", tc.tool, output)
		}
	}
	output := executor.call(context.Background(), realtimeCancelTaskTool, fmt.Sprintf(`{"task_id":%q}`, task.ID))
	if strings.Contains(output, "stale private result") {
		t.Fatalf("cancel exposed the suppressed result to the realtime model: %s", output)
	}
	var got struct {
		Status                     agenttask.Status `json:"status"`
		PendingNotificationCleared bool             `json:"pending_notification_cleared"`
		Error                      string           `json:"error"`
	}
	if err := json.Unmarshal([]byte(output), &got); err != nil {
		t.Fatalf("decode cancel result: %v", err)
	}
	if got.Status != agenttask.StatusCompleted || !got.PendingNotificationCleared || got.Error != "" {
		t.Fatalf("cancel result = %+v", got)
	}
	if tasks := decodeRealtimeTaskQuery(t, output); tasks == nil || len(tasks) != 0 {
		t.Fatalf("clearing the last notification should return an empty task list: %s", output)
	}
	if deliverable := manager.BeginTaskUpdateDelivery(claimed); len(deliverable) != 0 {
		t.Fatalf("suppressed result remained deliverable: %+v", deliverable)
	}
	receipt := messages.Message{Role: messages.MessageRoleToolResult, ToolResults: []messages.ToolResult{{Name: realtimeDelegateTool, Content: realtimeToolJSON(task)}}}
	h := buildRealtimeContext([]messages.Message{receipt}, manager, time.Now(), "UTC")
	if !strings.Contains(h.Reference, "old request") || strings.Contains(h.Reference, "stale private result") {
		t.Fatalf("restoring an acceptance receipt must not bypass withdrawal: %s", h.Reference)
	}
}

func TestClassicQueryTaskAcceptsOmittedTaskID(t *testing.T) {
	definitions := make(map[string]realtimevoice.Tool)
	for _, definition := range agentTaskToolDefinitions() {
		definitions[definition.Name] = definition
	}
	// The instructions let the model check work in progress without knowing
	// its id, which only works while query_agent_task accepts an omitted
	// task_id.
	query, ok := definitions[realtimeQueryTaskTool]
	if !ok {
		t.Fatalf("missing %s definition", realtimeQueryTaskTool)
	}
	var schema struct {
		Properties map[string]json.RawMessage `json:"properties"`
		Required   []string                   `json:"required"`
	}
	if err := json.Unmarshal(query.Parameters, &schema); err != nil {
		t.Fatalf("decode %s schema: %v", realtimeQueryTaskTool, err)
	}
	if _, ok := schema.Properties["task_id"]; !ok {
		t.Fatalf("%s schema has no task_id property: %s", realtimeQueryTaskTool, query.Parameters)
	}
	for _, name := range schema.Required {
		if name == "task_id" {
			t.Fatalf("%s still requires task_id, so the outstanding-work check cannot run: %s", realtimeQueryTaskTool, query.Parameters)
		}
	}
}

func TestClassicUpdateTaskRequiresCompleteGoal(t *testing.T) {
	definitions := make(map[string]realtimevoice.Tool)
	for _, definition := range agentTaskToolDefinitions() {
		definitions[definition.Name] = definition
	}
	update, ok := definitions[realtimeUpdateTaskTool]
	if !ok {
		t.Fatalf("missing %s definition", realtimeUpdateTaskTool)
	}
	var schema struct {
		Properties map[string]json.RawMessage `json:"properties"`
		Required   []string                   `json:"required"`
	}
	if err := json.Unmarshal(update.Parameters, &schema); err != nil {
		t.Fatalf("decode %s schema: %v", realtimeUpdateTaskTool, err)
	}
	for _, required := range []string{"task_id", "task"} {
		if _, ok := schema.Properties[required]; !ok || !slices.Contains(schema.Required, required) {
			t.Fatalf("%s schema must require %q: %s", realtimeUpdateTaskTool, required, update.Parameters)
		}
	}
}

func decodeRealtimeTaskQuery(t *testing.T, output string) []agenttask.Task {
	t.Helper()
	var got struct {
		Tasks []agenttask.Task `json:"tasks"`
		Error string           `json:"error"`
	}
	if err := json.Unmarshal([]byte(output), &got); err != nil {
		t.Fatalf("decode query output %s: %v", output, err)
	}
	if got.Error != "" {
		t.Fatalf("query output carries an error: %s", output)
	}
	return got.Tasks
}

func TestFormatRealtimeTaskUpdatesAggregatesResults(t *testing.T) {
	message := formatRealtimeTaskUpdates(nil, []agenttask.Task{
		{ID: "task_1", Request: agenttask.Request{Prompt: "first"}, Status: agenttask.StatusCompleted, Result: "done"},
		{ID: "task_2", Request: agenttask.Request{Prompt: "second"}, Status: agenttask.StatusFailed, Error: "boom"},
	}, map[string]realtimeRetelling{"task_2": realtimeRetell})
	for _, value := range []string{"task_1", "task_2", "done", "boom"} {
		if !strings.Contains(message, value) {
			t.Fatalf("aggregated message missing %q: %s", value, message)
		}
	}
	// Reconnecting after a retell must recover both outcomes, but not the
	// live instructions to tell them again.
	h := buildRealtimeContext([]messages.Message{{Role: messages.MessageRoleNotice, Content: message}}, nil, time.Now(), "UTC")
	if !strings.Contains(h.Reference, "done") || !strings.Contains(h.Reference, "boom") || strings.Contains(h.Reference, "not_heard") {
		t.Fatalf("unexpected restored outcomes: %s", h.Reference)
	}
	// Only the update the user did not hear in full is marked to be told again.
	for _, line := range strings.Split(message, "\n") {
		if strings.Contains(line, "not_heard=true") != strings.Contains(line, "task_2") {
			t.Fatalf("not_heard mark on the wrong line: %q", line)
		}
	}
}

func TestRealtimeToolCallAndResultPersistInUserContext(t *testing.T) {
	manager, err := contextmanager.NewContextManager(t.TempDir(), "system")
	if err != nil {
		t.Fatal(err)
	}
	call := realtimevoice.Event{Kind: realtimevoice.EventToolCall, CallID: "call_1", Name: realtimeCreateTaskTool, Arguments: `{"task":"打开微信"}`}
	if err := appendRealtimeToolExecution(manager, call, `{"id":"task_1","status":"queued"}`, nil); err != nil {
		t.Fatal(err)
	}
	got := manager.MessageListDump().Messages
	if len(got) != 3 || got[1].Role != messages.MessageRoleToolCall || got[2].Role != messages.MessageRoleToolResult {
		t.Fatalf("messages = %+v", got)
	}
	if got[1].ToolCalls[0].Name != realtimeCreateTaskTool || got[2].ToolResults[0].ToolCallID != "call_1" {
		t.Fatalf("tool messages = %+v", got[1:])
	}
}

// Older conversations can contain screenshots from direct tool execution.
func TestRealtimeDoesNotReplayHistoricalVisualToolResults(t *testing.T) {
	encoded := base64.StdEncoding.EncodeToString([]byte("jpeg-bytes"))
	tool := &fakeRealtimeVisualTool{fakeRealtimeTool{name: "screenshot",
		output: `{"action_output":"ok","width":120,"height":80,"format":"jpeg","size":10,"data":"` + encoded + `"}`}}
	call := realtimevoice.Event{Kind: realtimevoice.EventToolCall, CallID: "call_1", Name: "screenshot", Arguments: `{}`}
	visual, ok := agent.SplitVisualToolOutput(tool, tool.output)
	if !ok {
		t.Fatal("missing historical screenshot")
	}

	manager, err := contextmanager.NewContextManager(t.TempDir(), "system")
	if err != nil {
		t.Fatal(err)
	}
	if err := appendRealtimeToolExecution(manager, call, visual.ToolContent(), &visual); err != nil {
		t.Fatal(err)
	}
	got := manager.MessageListDump().Messages
	if len(got) != 4 || got[2].ToolResults[0].Content != "ok" || got[3].Role != messages.MessageRoleState {
		t.Fatalf("messages = %+v", got)
	}
	if len(got[3].Attachments) != 1 || got[3].Attachments[0].MIMEType != "image/jpeg" || strings.Contains(got[3].Content, encoded) {
		t.Fatalf("state message = %+v, want stored image attachment", got[3])
	}

	if err := manager.AppendMessages([]messages.Message{
		{Role: messages.MessageRoleAssistant, Content: "done"},
		{Role: messages.MessageRoleState, Content: "app_connected: true"},
	}); err != nil {
		t.Fatal(err)
	}
	h := buildRealtimeContext(manager.MessageListDump().Messages, nil, time.Now(), "UTC")
	items := h.Prepare("gemini", &realtimevoice.SessionConfig{})
	if len(items) != 2 || items[0].Content != "done" || !items[1].ReplayReference ||
		strings.Contains(h.Reference, "app_connected") || strings.Contains(h.Reference, encoded) {
		t.Fatalf("restored visual observation instead of just the reply and clock: %+v", items)
	}
}

func TestRealtimeNoticePersistsAsNoticeInUserContext(t *testing.T) {
	manager, err := contextmanager.NewContextManager(t.TempDir(), "system")
	if err != nil {
		t.Fatal(err)
	}
	notice := formatRealtimeTaskUpdates(nil, []agenttask.Task{{ID: "task_news", Status: agenttask.StatusCompleted, Request: agenttask.Request{Prompt: "read the news"}, Result: "three headlines"}}, nil)
	if err := appendRealtimeNoticeMessage(manager, notice); err != nil {
		t.Fatal(err)
	}
	got := manager.MessageListDump().Messages
	if len(got) != 2 || got[1].Role != messages.MessageRoleNotice || got[1].Content != notice {
		t.Fatalf("messages = %+v, want notice role", got)
	}

	for _, gap := range []time.Duration{10 * time.Minute, 2 * time.Hour} {
		now := got[1].Timestamp.Add(gap)
		h := buildRealtimeContext(got, nil, now, "UTC")
		if len(h.Recent) != 0 || !strings.Contains(h.Reference, "three headlines") ||
			strings.Contains(h.Reference, "task_news") || strings.Contains(h.Reference, "Private work-status") ||
			!strings.Contains(h.Reference, "elapsed: "+gap.String()) || !strings.Contains(h.Reference, "current_time: "+agent.ControllerTimeState(now, "UTC")) {
			t.Fatalf("expected just a reference to the result and time: %+v", h)
		}
	}
}

// The restored turns only show that work was accepted, so replay closes with
// what became of each piece: lost to a restart, finished before it, stopped,
// or still going under its current goal.
func TestRealtimeReplayReportsCurrentWorkStatus(t *testing.T) {
	tasks := agenttask.NewManager(&fakeBackgroundTaskRunner{started: make(chan string, 2), release: make(chan struct{})})
	defer tasks.Close()
	live, err := tasks.Create("check the calendar")
	if err != nil {
		t.Fatal(err)
	}
	stopped, err := tasks.Create("open the files")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tasks.CancelUnfinished(stopped.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := tasks.Update(live.ID, "check the calendar for tomorrow"); err != nil {
		t.Fatal(err)
	}
	// Native Live sessions can rotate without a single persisted caption.
	h := buildRealtimeContext(nil, tasks, time.Now(), "UTC")
	if len(h.Recent) != 0 || !strings.Contains(h.Reference, "check the calendar for tomorrow") || strings.Contains(h.Reference, live.ID) {
		t.Fatalf("missing current work or exposed its ID without a transcript: %+v", h)
	}
	manager, err := contextmanager.NewContextManager(t.TempDir(), "system")
	if err != nil {
		t.Fatal(err)
	}
	for i, task := range []agenttask.Task{{ID: "task_gone", Request: agenttask.Request{Prompt: "browse the feed"}}, {ID: "task_done", Request: agenttask.Request{Prompt: "read the news"}}, live, stopped} {
		call := realtimevoice.Event{CallID: fmt.Sprintf("call_%d", i), Name: realtimeCreateTaskTool, Arguments: `{}`}
		output, _ := json.Marshal(task)
		if err := manager.AppendMessage(messages.Message{Role: messages.MessageRoleUser, Content: task.Prompt}); err != nil {
			t.Fatal(err)
		}
		if err := appendRealtimeToolExecution(manager, call, string(output), nil); err != nil {
			t.Fatal(err)
		}
	}
	// Only a terminal status for that same task records an outcome: a
	// progress update, or a finished query result for another task whose
	// goal mentions this one, does not.
	if err := appendRealtimeNoticeMessage(manager, "- task_id=task_done status=completed task=\"read the news\" result=\"three headlines\"\n"+
		"- task_id=task_gone status=running task=\"browse the feed\" progress=\"opened the app\""); err != nil {
		t.Fatal(err)
	}
	query := realtimevoice.Event{CallID: "call_query", Name: realtimeQueryTaskTool, Arguments: `{}`}
	if err := appendRealtimeToolExecution(manager, query, `{"tasks":[{"id":"task_other","prompt":"inspect task_gone","status":"completed","result":"no change"}]}`, nil); err != nil {
		t.Fatal(err)
	}
	query.CallID = "call_invalid"
	if err := appendRealtimeToolExecution(manager, query, `{"error":"agent task not found","tasks":[{"id":"task_gone","status":"completed","prompt":"browse the feed"}]}`, nil); err != nil {
		t.Fatal(err)
	}
	for _, gap := range []time.Duration{0, 2 * time.Hour} {
		h := buildRealtimeContext(manager.MessageListDump().Messages, tasks, time.Now().Add(gap), "UTC")
		for _, want := range []string{
			`"status":"no longer running; outcome unknown","goal":"browse the feed"`,
			`"status":"cancelled","goal":"open the files"`,
			`"goal":"read the news","result":"three headlines"`,
			`"goal":"check the calendar for tomorrow"`,
			`"goal":"inspect task_gone","result":"no change"`,
		} {
			if strings.Count(h.Reference, want) != 1 {
				t.Fatalf("reference = %q, want one %q", h.Reference, want)
			}
		}
		if strings.Contains(h.Reference, "opened the app") || strings.Contains(h.Reference, "agent task not found") {
			t.Fatalf("unexpected progress or invalid query: %q", h.Reference)
		}
	}
}

func TestRealtimeContextBoundsAndAgesHistory(t *testing.T) {
	at := time.Date(2026, 3, 1, 18, 0, 0, 0, time.UTC)
	var all []messages.Message
	for i := 1; i <= 12; i++ {
		all = append(all,
			messages.Message{Role: messages.MessageRoleUser, Content: fmt.Sprintf("user-%d", i), Timestamp: at},
			messages.Message{Role: messages.MessageRoleToolCall, ToolCalls: []messages.ToolCall{{Arguments: "private args"}}, Timestamp: at},
			messages.Message{Role: messages.MessageRoleAssistant, Content: fmt.Sprintf("assistant-%d", i), Timestamp: at},
		)
	}
	all = append(all, messages.Message{Role: messages.MessageRoleUser, Content: "synthetic summary", CompactionSummary: true, Timestamp: at})
	h := buildRealtimeContext(all, nil, at.Add(30*time.Minute), "Asia/Shanghai")
	if len(h.Recent) != 20 || h.Recent[0].Content != "user-3" || h.Recent[19].Content != "assistant-12" {
		t.Fatalf("recent = %+v", h.Recent)
	}
	h = buildRealtimeContext(all, nil, at.Add(30*time.Minute+1), "Asia/Shanghai")
	if len(h.Recent) != 0 || !strings.Contains(h.Reference, "<earlier_conversation>") || !strings.Contains(h.Reference, "2026-03-02") ||
		!strings.Contains(h.Reference, "assistant-12") || strings.Contains(h.Reference, "private args") || strings.Contains(h.Reference, "synthetic summary") {
		t.Fatalf("old conversation = %+v", h)
	}
	for i := range all {
		all[i].Content += strings.Repeat("飞", 3000)
	}
	h = buildRealtimeContext(all, nil, at, "UTC")
	encoded, _ := json.Marshal(h.Recent)
	if tokencounter.EstimateTextTokens(string(encoded)) > realtimeTranscriptBudget || len(h.Recent) == 0 || !strings.Contains(string(encoded), "assistant-12飞") {
		t.Fatalf("expected bounded UTF-8 ending with latest exchange: %s", encoded)
	}
}

type fakeBackgroundTaskRunner struct {
	started chan string
	release chan struct{}
}

func (r *fakeBackgroundTaskRunner) Run(ctx context.Context, _ agenttask.Task, prompt string) (string, error) {
	r.started <- prompt
	select {
	case <-r.release:
		return "done", nil
	case <-ctx.Done():
		return "", ctx.Err()
	}
}

type fakeRealtimeTool struct {
	name   string
	input  string
	output string
}

func (t *fakeRealtimeTool) Name() string {
	if t.name != "" {
		return t.name
	}
	return "recall_memory"
}
func (t *fakeRealtimeTool) Description() string { return "fake recall" }
func (t *fakeRealtimeTool) Call(_ context.Context, input string) (string, error) {
	t.input = input
	return t.output, nil
}

type fakeRealtimeVisualTool struct{ fakeRealtimeTool }

func (t *fakeRealtimeVisualTool) ReturnsVisualObservation() bool { return true }

func floatPtr(value float64) *float64 { return &value }

func TestApplyDeviceTypeOverrideTakesPrecedenceOverConfig(t *testing.T) {
	cfg := agent.Config{
		Device: agent.DeviceConfig{DeviceType: "iOS"},
		HID:    agent.HIDConfig{PointerMode: "absolute"},
	}
	if err := applyDeviceTypeOverride(&cfg, "android"); err != nil {
		t.Fatalf("applyDeviceTypeOverride() error = %v", err)
	}
	if cfg.Device.DeviceType != "Android" || cfg.HID.PointerMode != "touchscreen" {
		t.Fatalf("config = %+v, want Android command-line override", cfg)
	}
}

type fakeAudioDialog struct {
	opsMu                sync.Mutex
	chunks               []*agent.AudioChunkResult
	chunkBatches         [][]*agent.AudioChunkResult
	frameSamples         int
	frames               [][]int16
	vad                  *agent.AudioVAD
	utterance            []int16
	utterancesToReturn   [][]int16
	onStart              func(*fakeAudioDialog)
	onUtterance          func()
	processUtterance     func(context.Context, []int16, *agent.Runtime) error
	utterances           [][]int16
	prepareTurnInput     func([]int16) (agent.TurnInput, error)
	runTurn              func(context.Context) (agent.RunResult, error)
	runVoiceTurn         func(context.Context, agent.TurnInput, []int16) (agent.RunResult, error)
	beginSteerInterrupt  func() bool
	resumeSteerInterrupt func() bool
	waitForVoiceRunIdle  func(context.Context) bool
	queueSteer           func(agent.TurnInput) bool
	interruptOutput      func()
	speak                func(context.Context) error
	persistVoiceTurn     func(agent.TurnInput, agent.RunResult, []int16)
	persistedTurns       []persistedVoiceTurn
	queuedSteers         []agent.TurnInput
	steerInterrupts      int
	steerResumes         int
	readErr              error
	vadErr               error
	onRead               func(*fakeAudioDialog, *agent.AudioChunkResult)
	spoken               []string
	speechUnavailable    bool
	canSpeakReport       bool
	voiceTurnContexts    []agent.VoiceTurnContext
	repeatEmpty          bool
	readDelay            time.Duration
	ops                  []string
	starts               int
	stops                int
	resets               int
	recordingActive      bool
	// vadEmitArmed gates scripted utterances so continuous-mic barge-in frames
	// during TTS cannot consume the next follow-up utterance. StartRecording /
	// ResetVAD re-arm for the next listen.
	vadEmitArmed bool
	// speakCompleted gates chunkBatches: the next scripted batch is released on
	// the first ResetVAD after Speak returns, so post-STT drain and TTS barge-in
	// monitoring cannot consume follow-up audio early.
	speakCompleted bool
	voice          *agent.RealtimeVoiceSession
	ttsActive      bool
}

func taggedReply(text string) string {
	return text + "\n<tts>" + text + "</tts>"
}

type persistedVoiceTurn struct {
	input     agent.TurnInput
	result    agent.RunResult
	utterance []int16
}

func (d *fakeAudioDialog) addOp(op string) {
	d.opsMu.Lock()
	defer d.opsMu.Unlock()
	d.ops = append(d.ops, op)
}

func (d *fakeAudioDialog) StartRecording() error {
	if d.recordingActive {
		return nil
	}
	d.addOp("start")
	d.starts++
	d.recordingActive = true
	d.vadEmitArmed = true
	if d.onStart != nil {
		d.onStart(d)
	}
	if len(d.chunks) == 0 && len(d.chunkBatches) > 0 {
		d.chunks = d.chunkBatches[0]
		d.chunkBatches = d.chunkBatches[1:]
	}
	return nil
}

func (d *fakeAudioDialog) FinalizeAndRotateSTT() error {
	return nil
}

func (d *fakeAudioDialog) DiscardAndRotateSTT() error {
	return nil
}

func (d *fakeAudioDialog) StopRecording() error {
	d.addOp("stop")
	d.stops++
	d.recordingActive = false
	return nil
}

func (d *fakeAudioDialog) RecordingActive() bool {
	return d.recordingActive
}

func (d *fakeAudioDialog) ReadRecordChunkMonitor(timeoutMs uint32) (*agent.AudioChunkResult, error) {
	return d.ReadRecordChunk(timeoutMs)
}

func (d *fakeAudioDialog) ReadRecordChunk(timeoutMs uint32) (*agent.AudioChunkResult, error) {
	if d.readErr != nil {
		return nil, d.readErr
	}
	if d.readDelay > 0 {
		time.Sleep(d.readDelay)
	}
	if len(d.chunks) == 0 {
		if d.repeatEmpty {
			return &agent.AudioChunkResult{}, nil
		}
		return &agent.AudioChunkResult{EndOfStream: true}, nil
	}
	chunk := d.chunks[0]
	d.chunks = d.chunks[1:]
	if d.onRead != nil {
		d.onRead(d, chunk)
	}
	return chunk, nil
}

func (d *fakeAudioDialog) releaseNextChunkBatch() {
	if len(d.chunks) > 0 || len(d.chunkBatches) == 0 {
		return
	}
	d.chunks = d.chunkBatches[0]
	d.chunkBatches = d.chunkBatches[1:]
}

func (d *fakeAudioDialog) ProcessVADFrame(samples []int16) ([]int16, error) {
	copied := append([]int16(nil), samples...)
	d.frames = append(d.frames, copied)
	if d.vadErr != nil {
		return nil, d.vadErr
	}
	if d.vad != nil {
		return d.vad.Process(samples)
	}
	hasSpeech := false
	for _, sample := range samples {
		if sample != 0 {
			hasSpeech = true
			break
		}
	}
	// Legacy processAudioUntilUtterance unit tests never StartRecording, so only
	// gate emits while a continuous session mic is open.
	if !hasSpeech || (d.recordingActive && !d.vadEmitArmed) {
		return nil, nil
	}
	if len(d.utterancesToReturn) > 0 {
		utterance := d.utterancesToReturn[0]
		d.utterancesToReturn = d.utterancesToReturn[1:]
		d.vadEmitArmed = false
		return utterance, nil
	}
	if d.utterance != nil {
		utterance := d.utterance
		d.utterance = nil
		d.vadEmitArmed = false
		return utterance, nil
	}
	return nil, nil
}

func (d *fakeAudioDialog) ProcessUtterance(ctx context.Context, utterance []int16, runtime *agent.Runtime) error {
	d.utterances = append(d.utterances, append([]int16(nil), utterance...))
	if d.onUtterance != nil {
		d.onUtterance()
	}
	if d.processUtterance != nil {
		return d.processUtterance(ctx, utterance, runtime)
	}
	return nil
}

func (d *fakeAudioDialog) PrepareTurnInput(utterance []int16) (agent.TurnInput, error) {
	d.utterances = append(d.utterances, append([]int16(nil), utterance...))
	if d.onUtterance != nil {
		d.onUtterance()
	}
	if d.prepareTurnInput != nil {
		return d.prepareTurnInput(utterance)
	}
	return agent.TurnInput{InputText: "voice"}, nil
}

func (d *fakeAudioDialog) RunAgentTurn(ctx context.Context, input agent.TurnInput, runtime *agent.Runtime) (agent.RunResult, error) {
	if d.runTurn != nil {
		return d.runTurn(ctx)
	}
	return agent.RunResult{Output: taggedReply("reply")}, nil
}

func (d *fakeAudioDialog) RunVoiceTurn(ctx context.Context, input agent.TurnInput, utterance []int16, runtime *agent.Runtime) (agent.RunResult, error) {
	return d.RunVoiceTurnWithContext(ctx, input, utterance, runtime, agent.VoiceTurnContext{})
}

func (d *fakeAudioDialog) RunVoiceTurnWithContext(ctx context.Context, input agent.TurnInput, utterance []int16, runtime *agent.Runtime, turnContext agent.VoiceTurnContext) (agent.RunResult, error) {
	d.voiceTurnContexts = append(d.voiceTurnContexts, turnContext)
	if d.runVoiceTurn != nil {
		return d.runVoiceTurn(ctx, input, utterance)
	}
	if d.persistVoiceTurn != nil {
		d.persistVoiceTurn(input, agent.RunResult{}, utterance)
	}
	result, err := d.RunAgentTurn(ctx, input, runtime)
	if err != nil {
		return result, err
	}
	d.persistedTurns = append(d.persistedTurns, persistedVoiceTurn{
		input:     input,
		result:    result,
		utterance: append([]int16(nil), utterance...),
	})
	if d.persistVoiceTurn != nil {
		d.persistVoiceTurn(agent.TurnInput{}, result, nil)
	}
	return result, nil
}

func (d *fakeAudioDialog) QueueSteer(input agent.TurnInput) bool {
	ok := true
	if d.queueSteer != nil {
		ok = d.queueSteer(input)
	}
	if ok {
		d.queuedSteers = append(d.queuedSteers, input)
	}
	return ok
}

func (d *fakeAudioDialog) BeginSteerInterrupt() bool {
	d.addOp("begin_steer_interrupt")
	d.steerInterrupts++
	if d.beginSteerInterrupt != nil {
		return d.beginSteerInterrupt()
	}
	return true
}

func (d *fakeAudioDialog) ResumeSteerInterrupt() bool {
	d.addOp("resume_steer_interrupt")
	d.steerResumes++
	if d.resumeSteerInterrupt != nil {
		return d.resumeSteerInterrupt()
	}
	return true
}

func (d *fakeAudioDialog) WaitForVoiceRunIdle(ctx context.Context) bool {
	if d.waitForVoiceRunIdle != nil {
		return d.waitForVoiceRunIdle(ctx)
	}
	return true
}

func (d *fakeAudioDialog) ForceResetVoiceRun() {
	d.addOp("force_reset_voice_run")
}

func (d *fakeAudioDialog) InterruptOutput() {
	d.addOp("interrupt_output")
	if d.interruptOutput != nil {
		d.interruptOutput()
	}
}

func (d *fakeAudioDialog) SetVoiceSession(voice *agent.RealtimeVoiceSession) {
	d.opsMu.Lock()
	d.voice = voice
	d.opsMu.Unlock()
}

func (d *fakeAudioDialog) VoiceSession() *agent.RealtimeVoiceSession {
	d.opsMu.Lock()
	defer d.opsMu.Unlock()
	return d.voice
}

func (d *fakeAudioDialog) ReportVoiceActivity(streamcontract.EventKind) {}

func (d *fakeAudioDialog) CanSpeakFinalText() bool {
	return !d.speechUnavailable
}

func (d *fakeAudioDialog) PersistVoiceTurn(input agent.TurnInput, result agent.RunResult, utterance []int16) {
	d.persistedTurns = append(d.persistedTurns, persistedVoiceTurn{
		input:     input,
		result:    result,
		utterance: append([]int16(nil), utterance...),
	})
	if d.persistVoiceTurn != nil {
		d.persistVoiceTurn(input, result, utterance)
	}
}

func (d *fakeAudioDialog) Speak(ctx context.Context, text string, interrupt <-chan struct{}) error {
	d.addOp("speak:" + text)
	d.opsMu.Lock()
	d.spoken = append(d.spoken, text)
	d.ttsActive = true
	d.opsMu.Unlock()
	defer func() {
		d.opsMu.Lock()
		d.ttsActive = false
		d.speakCompleted = true
		d.opsMu.Unlock()
	}()
	if d.speak != nil {
		return d.speak(ctx)
	}
	return nil
}

func (d *fakeAudioDialog) SpeakFinal(ctx context.Context, text string, interrupt <-chan struct{}) error {
	return d.Speak(ctx, text, interrupt)
}

func (d *fakeAudioDialog) CanSpeakReport() bool {
	return d.canSpeakReport
}

func (d *fakeAudioDialog) SpeakReport(ctx context.Context, text string) error {
	return d.Speak(ctx, text, nil)
}

func (d *fakeAudioDialog) TTSOutputActive() bool {
	d.opsMu.Lock()
	defer d.opsMu.Unlock()
	return d.ttsActive
}

func (d *fakeAudioDialog) PlaySessionEndPrompt() error {
	d.addOp("session_end_cue")
	return nil
}

func (d *fakeAudioDialog) PlayListenReadyCue() {
	d.addOp("listen_ready_cue")
}

func (d *fakeAudioDialog) FlushVAD() []int16 {
	if d.vad != nil {
		return d.vad.Flush()
	}
	return nil
}

func (d *fakeAudioDialog) FinishPendingUtterance(pending []int16) []int16 {
	frameSamples := d.VADFrameSamples()
	consumed := 0
	for consumed+frameSamples <= len(pending) {
		if _, err := d.ProcessVADFrame(pending[consumed : consumed+frameSamples]); err != nil {
			break
		}
		consumed += frameSamples
	}
	tail := pending[consumed:]
	utterance := d.FlushVAD()
	if len(tail) == 0 {
		return utterance
	}
	if len(utterance) == 0 {
		return append([]int16(nil), tail...)
	}
	return append(utterance, tail...)
}

func (d *fakeAudioDialog) ResetVAD() {
	d.addOp("reset")
	d.resets++
	d.vadEmitArmed = true
	if d.speakCompleted {
		d.speakCompleted = false
		d.releaseNextChunkBatch()
	}
	if d.vad != nil {
		_ = d.vad.Reset()
	}
}

func (d *fakeAudioDialog) VADSpeaking() bool {
	if d.vad != nil {
		return d.vad.Speaking()
	}
	return false
}

func (d *fakeAudioDialog) VADLastFrameSpeech() bool {
	if d.vad != nil {
		return d.vad.LastFrameSpeech()
	}
	return false
}

func (d *fakeAudioDialog) VADFrameSamples() int {
	if d.vad != nil {
		return d.vad.FrameSamples()
	}
	return d.frameSamples
}

func (d *fakeAudioDialog) VADDebugState() agent.VADDebugState {
	if d.vad != nil {
		return d.vad.DebugState()
	}
	return agent.VADDebugState{}
}

func opsHasPrefix(ops, prefix []string) bool {
	if len(ops) < len(prefix) {
		return false
	}
	for i, want := range prefix {
		if ops[i] != want {
			return false
		}
	}
	return true
}

type fakeWakeupWatcher struct {
	callback     func()
	fireOnStart  bool
	firedOnStart bool
	started      bool
	stopped      bool
	startCount   int
	stopCount    int
}

func withWakeupDebounceClock(t *testing.T, start time.Time) func(time.Duration) {
	t.Helper()
	var mu sync.Mutex
	current := start
	originalNow := wakeupDebounceNow
	wakeupDebounceNow = func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		return current
	}
	t.Cleanup(func() {
		wakeupDebounceNow = originalNow
	})
	return func(delta time.Duration) {
		mu.Lock()
		current = current.Add(delta)
		mu.Unlock()
	}
}

func newTestAudioVAD(t *testing.T, probabilities []float64) *agent.AudioVAD {
	t.Helper()
	vad, err := agent.NewAudioVADWithScorer(agent.AudioVADConfig{
		SampleRate:      16000,
		SilenceMs:       90,
		MinSpeechMs:     60,
		SpeechThreshold: 0.5,
	}, &testVADScorer{probabilities: probabilities})
	if err != nil {
		t.Fatalf("NewAudioVADWithScorer() error = %v", err)
	}
	return vad
}

type testVADScorer struct {
	probabilities []float64
	index         int
}

func (s *testVADScorer) Score(samples []int16) (float64, error) {
	if len(s.probabilities) == 0 {
		return 0, nil
	}
	if s.index >= len(s.probabilities) {
		return s.probabilities[len(s.probabilities)-1], nil
	}
	probability := s.probabilities[s.index]
	s.index++
	return probability, nil
}

func (s *testVADScorer) Reset() error {
	s.index = 0
	return nil
}

func (s *testVADScorer) Close() error {
	return nil
}

func (w *fakeWakeupWatcher) Start() error {
	w.started = true
	w.startCount++
	if w.fireOnStart && !w.firedOnStart {
		w.firedOnStart = true
		w.callback()
	}
	return nil
}

func (w *fakeWakeupWatcher) Stop() {
	w.stopped = true
	w.stopCount++
}

func TestStartWakeupWatchersUsesOneASRSubscription(t *testing.T) {
	advanceWakeup := withWakeupDebounceClock(t, time.Unix(0, 0))
	watcher := &fakeWakeupWatcher{}
	created, events := 0, 0
	watchers, err := startWakeupWatchers(func(callback func()) (wakeupWatcher, error) {
		created++
		watcher.callback = callback
		return watcher, nil
	}, func() { events++ })
	if err != nil {
		t.Fatal(err)
	}
	defer stopWakeupWatchers(watchers)
	if created != 1 || !watcher.started {
		t.Fatalf("subscriptions=%d started=%v", created, watcher.started)
	}
	watcher.callback()
	advanceWakeup(wakeupDebounceInterval + time.Millisecond)
	watcher.callback()
	if events != 2 {
		t.Fatalf("events=%d, want 2", events)
	}
}

func TestStartWakeupWatchersDebouncesImmediateASRBurst(t *testing.T) {
	withWakeupDebounceClock(t, time.Unix(0, 0))
	watcher := &fakeWakeupWatcher{}
	events := 0
	watchers, err := startWakeupWatchers(func(callback func()) (wakeupWatcher, error) {
		watcher.callback = callback
		return watcher, nil
	}, func() { events++ })
	if err != nil {
		t.Fatal(err)
	}
	defer stopWakeupWatchers(watchers)
	watcher.callback()
	watcher.callback()
	watcher.callback()
	if events != 1 {
		t.Fatalf("events=%d, want 1", events)
	}
}

type fakeQuickCaptureTrigger struct {
	calls int
	err   error
}

func (t *fakeQuickCaptureTrigger) TriggerQuickCapture() error {
	t.calls++
	return t.err
}

func TestStartQuickCaptureGPIOWatcherUsesConfiguredSparePin(t *testing.T) {
	trigger := &fakeQuickCaptureTrigger{}
	var configuredPin int
	var watcher *fakeWakeupWatcher

	got, err := startQuickCaptureGPIOWatcher(agent.Config{
		QuickCapture: agent.QuickCaptureConfig{GPIOPin: 3},
	}, trigger, func(pin int, callback func()) (wakeupWatcher, error) {
		configuredPin = pin
		watcher = &fakeWakeupWatcher{callback: callback}
		return watcher, nil
	})
	if err != nil {
		t.Fatalf("startQuickCaptureGPIOWatcher() error = %v", err)
	}
	defer got.Stop()

	if configuredPin != 3 || watcher == nil || !watcher.started {
		t.Fatalf("watcher pin=%d watcher=%+v, want started GPIO 3", configuredPin, watcher)
	}
	watcher.callback()
	if trigger.calls != 1 {
		t.Fatalf("trigger calls = %d, want 1", trigger.calls)
	}
	if got == nil {
		t.Fatal("watcher = nil, want configured watcher")
	}
}

func TestStartQuickCaptureGPIOWatcherDisabledByDefault(t *testing.T) {
	called := false
	watcher, err := startQuickCaptureGPIOWatcher(agent.Config{}, &fakeQuickCaptureTrigger{}, func(pin int, callback func()) (wakeupWatcher, error) {
		called = true
		return nil, nil
	})
	if err != nil {
		t.Fatalf("startQuickCaptureGPIOWatcher() error = %v", err)
	}
	if watcher != nil || called {
		t.Fatalf("watcher=%v factory_called=%v, want disabled", watcher, called)
	}
}

func TestProcessAudioUntilUtteranceUsesConfiguredFrameSizeAndCarriesOddPCMByte(t *testing.T) {
	dialog := &fakeAudioDialog{
		frameSamples: 2,
		chunks: []*agent.AudioChunkResult{
			{PCM: pcm16Bytes(100)[:1]},
			{PCM: pcm16BytesFromSamples(100, 200)[1:]},
		},
		utterance: []int16{100, 200},
	}

	if exit := processAudioUntilUtterance(dialog, nil, context.Background(), make(chan os.Signal, 1)); exit {
		t.Fatal("processAudioUntilUtterance() returned exit=true")
	}
	if len(dialog.frames) != 1 {
		t.Fatalf("expected one VAD frame, got %d", len(dialog.frames))
	}
	if got := dialog.frames[0]; len(got) != 2 || got[0] != 100 || got[1] != 200 {
		t.Fatalf("unexpected VAD frame: %#v", got)
	}
	if dialog.stops != 1 {
		t.Fatalf("dialog stops = %d, want 1 before utterance processing", dialog.stops)
	}
}

func TestProcessAudioUntilUtteranceStopsAfterListenTimeout(t *testing.T) {
	dialog := &fakeAudioDialog{
		frameSamples: 2,
		repeatEmpty:  true,
	}

	if exit := processAudioUntilUtteranceWithTimeout(dialog, nil, context.Background(), make(chan os.Signal, 1), time.Millisecond); exit {
		t.Fatal("processAudioUntilUtteranceWithTimeout() returned exit=true")
	}
	if len(dialog.frames) != 0 {
		t.Fatalf("expected no VAD frames for empty chunks, got %d", len(dialog.frames))
	}
}

func TestProcessAudioUntilUtteranceSendsBufferedAudioAfterVADTimeout(t *testing.T) {
	dialog := &fakeAudioDialog{
		frameSamples: 2,
		chunks: []*agent.AudioChunkResult{
			{PCM: pcm16BytesFromSamples(100, 200, 300, 400)},
		},
		repeatEmpty: true,
		readDelay:   time.Millisecond,
	}

	if exit := processAudioUntilUtteranceWithTimeout(dialog, nil, context.Background(), make(chan os.Signal, 1), time.Millisecond); exit {
		t.Fatal("processAudioUntilUtteranceWithTimeout() returned exit=true")
	}
	if len(dialog.utterances) != 1 {
		t.Fatalf("utterances = %d, want 1", len(dialog.utterances))
	}
	if got := dialog.utterances[0]; len(got) != 4 || got[0] != 100 || got[1] != 200 || got[2] != 300 || got[3] != 400 {
		t.Fatalf("unexpected fallback utterance: %#v", got)
	}
	if dialog.stops != 1 {
		t.Fatalf("dialog stops = %d, want 1 before timeout utterance processing", dialog.stops)
	}
}

func TestDrainWakeupEventsWhileListeningLogsDrainedCount(t *testing.T) {
	wakeupEvents := make(chan struct{}, 3)
	wakeupEvents <- struct{}{}
	wakeupEvents <- struct{}{}
	wakeupEvents <- struct{}{}

	var logBuf bytes.Buffer
	restore := logging.SetOutput(&logBuf)
	t.Cleanup(restore)

	drainWakeupEventsWhileListening(wakeupEvents)

	if got := logBuf.String(); !strings.Contains(got, "3 duplicate wakeup(s) received while listening, ignoring") {
		t.Fatalf("drain log = %q, want drained count", got)
	}
}

func TestFormatVADDebugLogOmitsEmptyLastError(t *testing.T) {
	got := formatVADDebugLog(agent.VADDebugState{
		Probability:   0.1234,
		Threshold:     0.5,
		Speaking:      false,
		SpeechFrames:  0,
		SilenceFrames: 0,
	})

	if strings.Contains(got, "last_error=") {
		t.Fatalf("log = %q, want last_error omitted when empty", got)
	}
	want := "[vad] probability=0.123 threshold=0.500 speaking=false speech_frames=0 silence_frames=0"
	if got != want {
		t.Fatalf("log = %q, want %q", got, want)
	}
}

func TestFormatVADDebugLogIncludesLastErrorWhenPresent(t *testing.T) {
	got := formatVADDebugLog(agent.VADDebugState{
		Probability:   0.5,
		Threshold:     0.5,
		Speaking:      true,
		SpeechFrames:  3,
		SilenceFrames: 1,
		LastError:     "model failed",
	})

	want := `[vad] probability=0.500 threshold=0.500 speaking=true speech_frames=3 silence_frames=1 last_error="model failed"`
	if got != want {
		t.Fatalf("log = %q, want %q", got, want)
	}
}

func TestSignalWakeupEventCoalescesPendingEvents(t *testing.T) {
	wakeupEvents := make(chan struct{}, 1)

	signalWakeupEvent(wakeupEvents)
	signalWakeupEvent(wakeupEvents)
	signalWakeupEvent(wakeupEvents)

	if got := len(wakeupEvents); got != 1 {
		t.Fatalf("pending wakeup events = %d, want 1", got)
	}
}

func TestSignalVoiceWakeupEventCoalescesPendingEvents(t *testing.T) {
	events := make(chan voiceEvent, 1)

	signalVoiceWakeupEvent(events)
	signalVoiceWakeupEvent(events)
	signalVoiceWakeupEvent(events)

	if got := len(events); got != 1 {
		t.Fatalf("pending voice events = %d, want 1", got)
	}
	if got := <-events; got != voiceEventWakeup {
		t.Fatalf("voice event = %v, want wakeup", got)
	}
}

func TestRunWakeupModeProcessesTriggeredAudioAndStopsOnSignal(t *testing.T) {
	sigChan := make(chan os.Signal, 1)
	dialog := &fakeAudioDialog{
		frameSamples: 2,
		chunks: []*agent.AudioChunkResult{
			{PCM: pcm16BytesFromSamples(300, 400)},
		},
		utterance: []int16{300, 400},
		onUtterance: func() {
			sigChan <- syscall.SIGTERM
		},
	}
	watcher := &fakeWakeupWatcher{fireOnStart: true}
	watcherCount := 0

	done := make(chan struct{})
	go func() {
		runWakeupMode(agent.Config{}, dialog, nil, sigChan, func(callback func()) (wakeupWatcher, error) {
			watcherCount++
			watcher.callback = callback
			return watcher, nil
		})
		close(done)
	}()

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("runWakeupMode did not stop after signal")
	}

	if !watcher.started || !watcher.stopped {
		t.Fatalf("watcher lifecycle started=%v stopped=%v", watcher.started, watcher.stopped)
	}
	if watcherCount != 1 {
		t.Fatalf("voice subscriptions = %d, want 1", watcherCount)
	}
	if dialog.starts != 1 || dialog.stops == 0 || dialog.resets != 1 {
		t.Fatalf("dialog lifecycle starts=%d stops=%d resets=%d", dialog.starts, dialog.stops, dialog.resets)
	}
	if len(dialog.frames) != 1 || dialog.frames[0][0] != 300 || dialog.frames[0][1] != 400 {
		t.Fatalf("unexpected VAD frames: %#v", dialog.frames)
	}
}

func TestRunWakeupModeLegacyStartsRecordingWithoutWakeupAck(t *testing.T) {
	sigChan := make(chan os.Signal, 1)
	dialog := &fakeAudioDialog{
		frameSamples: 2,
		chunks: []*agent.AudioChunkResult{
			{PCM: pcm16BytesFromSamples(300, 400)},
		},
		utterance: []int16{300, 400},
		onUtterance: func() {
			sigChan <- syscall.SIGTERM
		},
	}
	watcher := &fakeWakeupWatcher{fireOnStart: true}

	done := make(chan struct{})
	go func() {
		runWakeupMode(agent.Config{}, dialog, nil, sigChan, func(callback func()) (wakeupWatcher, error) {
			watcher.callback = callback
			return watcher, nil
		})
		close(done)
	}()

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("runWakeupMode did not stop after signal")
	}

	if len(dialog.spoken) != 0 {
		t.Fatalf("spoken texts = %#v, want no wakeup acknowledgement", dialog.spoken)
	}
	wantPrefix := []string{"interrupt_output", "start", "reset"}
	if !opsHasPrefix(dialog.ops, wantPrefix) {
		t.Fatalf("dialog ops = %#v, want prefix %#v without wakeup acknowledgement", dialog.ops, wantPrefix)
	}
}

func TestRunWakeupModeStopsRecordingAfterSpeechThenBiasedSilence(t *testing.T) {
	sigChan := make(chan os.Signal, 1)
	vad := newTestAudioVAD(t, []float64{0.9, 0.9, 0.1, 0.1, 0.1})
	samples := append([]int16{}, alternatingSamples(vad.FrameSamples()*2, 700, 1000)...)
	samples = append(samples, constantSamples(vad.FrameSamples()*3, 700)...)

	dialog := &fakeAudioDialog{
		vad: vad,
		chunks: []*agent.AudioChunkResult{
			{PCM: pcm16BytesFromSamples(samples...)},
		},
		onUtterance: func() {
			sigChan <- syscall.SIGTERM
		},
	}
	watcher := &fakeWakeupWatcher{fireOnStart: true}

	done := make(chan struct{})
	go func() {
		runWakeupMode(agent.Config{}, dialog, nil, sigChan, func(callback func()) (wakeupWatcher, error) {
			watcher.callback = callback
			return watcher, nil
		})
		close(done)
	}()

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("runWakeupMode did not stop after VAD utterance")
	}

	if dialog.starts != 1 {
		t.Fatalf("dialog starts = %d, want 1", dialog.starts)
	}
	if dialog.stops == 0 {
		t.Fatal("expected wakeup mode to stop recording after VAD utterance")
	}
	if len(dialog.utterances) != 1 {
		t.Fatalf("utterances = %d, want 1", len(dialog.utterances))
	}
	if len(dialog.frames) != 5 {
		t.Fatalf("VAD frames = %d, want 5", len(dialog.frames))
	}
	if got, want := len(dialog.utterances[0]), len(samples); got != want {
		t.Fatalf("utterance samples = %d, want %d", got, want)
	}
	if !watcher.started || !watcher.stopped {
		t.Fatalf("watcher lifecycle started=%v stopped=%v", watcher.started, watcher.stopped)
	}
}

func TestRunWakeupModeBuffersSpeechDetectedByRKNNAfterInitialNonSpeech(t *testing.T) {
	sigChan := make(chan os.Signal, 1)
	vad := newTestAudioVAD(t, append(append(make([]float64, 10), 0.9, 0.9), 0.1, 0.1, 0.1))
	noise := alternatingSamples(vad.FrameSamples()*10, 700, 35)
	speech := alternatingSamples(vad.FrameSamples()*2, 700, 160)
	silence := constantSamples(vad.FrameSamples()*3, 700)
	samples := append([]int16{}, noise...)
	samples = append(samples, speech...)
	samples = append(samples, silence...)

	dialog := &fakeAudioDialog{
		vad: vad,
		chunks: []*agent.AudioChunkResult{
			{PCM: pcm16BytesFromSamples(samples...)},
		},
		onUtterance: func() {
			sigChan <- syscall.SIGTERM
		},
	}
	watcher := &fakeWakeupWatcher{fireOnStart: true}

	done := make(chan struct{})
	go func() {
		runWakeupMode(agent.Config{}, dialog, nil, sigChan, func(callback func()) (wakeupWatcher, error) {
			watcher.callback = callback
			return watcher, nil
		})
		close(done)
	}()

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("runWakeupMode did not stop after RKNN-detected utterance")
	}

	if dialog.starts != 1 || dialog.stops == 0 {
		t.Fatalf("dialog lifecycle starts=%d stops=%d", dialog.starts, dialog.stops)
	}
	if len(dialog.utterances) != 1 {
		t.Fatalf("utterances = %d, want 1", len(dialog.utterances))
	}
	if got, want := len(dialog.utterances[0]), len(speech)+len(silence); got != want {
		t.Fatalf("utterance samples = %d, want %d", got, want)
	}
	if !watcher.started || !watcher.stopped {
		t.Fatalf("watcher lifecycle started=%v stopped=%v", watcher.started, watcher.stopped)
	}
}

func TestRunWakeupModeStartsNewRecordingForNextWakeup(t *testing.T) {
	advanceWakeup := withWakeupDebounceClock(t, time.Unix(0, 0))
	sigChan := make(chan os.Signal, 1)
	watcher := &fakeWakeupWatcher{fireOnStart: true}
	voiceSessionDisabled := false
	var dialog *fakeAudioDialog
	dialog = &fakeAudioDialog{
		frameSamples: 2,
		chunkBatches: [][]*agent.AudioChunkResult{
			{{PCM: pcm16BytesFromSamples(100, 200)}},
			{{PCM: pcm16BytesFromSamples(300, 400)}},
		},
		utterancesToReturn: [][]int16{
			{100, 200},
			{300, 400},
		},
		onUtterance: func() {
			if len(dialog.utterances) == 2 {
				sigChan <- syscall.SIGTERM
			} else if watcher.callback != nil {
				go func() {
					time.Sleep(10 * time.Millisecond)
					advanceWakeup(wakeupDebounceInterval + time.Millisecond)
					watcher.callback()
				}()
			}
		},
	}

	done := make(chan struct{})
	go func() {
		runWakeupMode(agent.Config{VoiceFollowupEnabled: &voiceSessionDisabled}, dialog, nil, sigChan, func(callback func()) (wakeupWatcher, error) {
			watcher.callback = callback
			return watcher, nil
		})
		close(done)
	}()

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("runWakeupMode did not process two wakeups")
	}

	if dialog.starts != 2 {
		t.Fatalf("dialog starts = %d, want 2", dialog.starts)
	}
	if dialog.stops < 2 {
		t.Fatalf("dialog stops = %d, want at least 2", dialog.stops)
	}
	if len(dialog.utterances) != 2 {
		t.Fatalf("utterances = %d, want 2", len(dialog.utterances))
	}
}

func TestRunWakeupModeSTTWakeupKeepsLegacySingleTurnBehavior(t *testing.T) {
	sigChan := make(chan os.Signal, 1)
	watcher := &fakeWakeupWatcher{fireOnStart: true}
	dialog := &fakeAudioDialog{
		frameSamples: 2,
		chunks: []*agent.AudioChunkResult{
			{PCM: pcm16BytesFromSamples(100, 200)},
		},
		utterance: []int16{100, 200},
		onUtterance: func() {
			go func() {
				time.Sleep(10 * time.Millisecond)
				sigChan <- syscall.SIGTERM
			}()
		},
	}

	done := make(chan struct{})
	go func() {
		runWakeupMode(agent.Config{InputMode: "stt", STT: agent.STTConfig{Provider: "openai-whisper"}}, dialog, nil, sigChan, func(callback func()) (wakeupWatcher, error) {
			watcher.callback = callback
			return watcher, nil
		})
		close(done)
	}()

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("runWakeupMode did not stop after signal")
	}

	if dialog.starts != 1 {
		t.Fatalf("dialog starts = %d, want 1 without STT voice session", dialog.starts)
	}
	if len(dialog.utterances) != 1 {
		t.Fatalf("utterances = %d, want 1", len(dialog.utterances))
	}
}

func TestRunWakeupModeVoiceSessionProcessesFollowupWithoutSecondWakeup(t *testing.T) {
	sigChan := make(chan os.Signal, 1)
	watcher := &fakeWakeupWatcher{fireOnStart: true}
	var dialog *fakeAudioDialog
	dialog = &fakeAudioDialog{
		frameSamples: 2,
		chunkBatches: [][]*agent.AudioChunkResult{
			{{PCM: pcm16BytesFromSamples(100, 200)}},
			{{PCM: pcm16BytesFromSamples(300, 400)}},
		},
		utterancesToReturn: [][]int16{
			{100, 200},
			{300, 400},
		},
		repeatEmpty: true,
		readDelay:   time.Millisecond,
		speak: func(ctx context.Context) error {
			if len(dialog.spoken) == 2 {
				sigChan <- syscall.SIGTERM
			}
			return nil
		},
	}

	done := make(chan struct{})
	go func() {
		runWakeupMode(agent.Config{InputMode: "stt", VoiceFollowupEnabled: boolPtr(true), VoiceFollowupTimeoutMs: 100}, dialog, nil, sigChan, func(callback func()) (wakeupWatcher, error) {
			watcher.callback = callback
			return watcher, nil
		})
		close(done)
	}()

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("runWakeupMode did not process follow-up utterance")
	}

	if dialog.starts != 1 {
		t.Fatalf("dialog starts = %d, want one continuous session recording", dialog.starts)
	}
	if len(dialog.utterances) != 2 {
		t.Fatalf("utterances = %d, want 2", len(dialog.utterances))
	}
	if len(dialog.spoken) != 2 {
		t.Fatalf("spoken replies = %d, want 2 agent replies without wakeup acknowledgement", len(dialog.spoken))
	}
	if dialog.spoken[0] != "reply" || dialog.spoken[1] != "reply" {
		t.Fatalf("spoken texts = %#v, want only agent replies", dialog.spoken)
	}
}

func TestRunWakeupModeVoiceSessionStartsRecordingWithoutWakeupAck(t *testing.T) {
	sigChan := make(chan os.Signal, 1)
	watcher := &fakeWakeupWatcher{fireOnStart: true}
	var dialog *fakeAudioDialog
	dialog = &fakeAudioDialog{
		frameSamples: 2,
		chunkBatches: [][]*agent.AudioChunkResult{
			{{PCM: pcm16BytesFromSamples(100, 200)}},
		},
		utterancesToReturn: [][]int16{
			{100, 200},
		},
		speak: func(ctx context.Context) error {
			if len(dialog.spoken) == 1 {
				go func() {
					time.Sleep(10 * time.Millisecond)
					sigChan <- syscall.SIGTERM
				}()
			}
			return nil
		},
	}

	done := make(chan struct{})
	go func() {
		runWakeupMode(agent.Config{InputMode: "stt", VoiceFollowupEnabled: boolPtr(true), VoiceMaxTurns: 1}, dialog, nil, sigChan, func(callback func()) (wakeupWatcher, error) {
			watcher.callback = callback
			return watcher, nil
		})
		close(done)
	}()

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("runWakeupMode did not stop after signal")
	}

	wantPrefix := []string{"interrupt_output", "start", "reset"}
	if !opsHasPrefix(dialog.ops, wantPrefix) {
		t.Fatalf("dialog ops = %#v, want prefix %#v without wakeup acknowledgement", dialog.ops, wantPrefix)
	}
	if len(dialog.spoken) != 1 || dialog.spoken[0] != "reply" {
		t.Fatalf("spoken texts = %#v, want only the agent reply", dialog.spoken)
	}
}

func TestRunVoiceSessionClosesAfterFollowupTimeout(t *testing.T) {
	sigChan := make(chan os.Signal, 1)
	dialog := &fakeAudioDialog{
		frameSamples: 2,
		chunkBatches: [][]*agent.AudioChunkResult{
			{{PCM: pcm16BytesFromSamples(100, 200)}},
			{},
		},
		utterancesToReturn: [][]int16{
			{100, 200},
		},
		repeatEmpty: true,
		readDelay:   time.Millisecond,
	}

	exit := runVoiceSession(agent.Config{VoiceFollowupTimeoutMs: 5}, dialog, nil, sigChan, make(chan voiceEvent, 1))
	if exit {
		t.Fatal("runVoiceSession returned exit=true")
	}
	if dialog.starts != 1 {
		t.Fatalf("dialog starts = %d, want one continuous session recording", dialog.starts)
	}
	if dialog.stops != 1 {
		t.Fatalf("dialog stops = %d, want session closed once after follow-up timeout", dialog.stops)
	}
	if len(dialog.utterances) != 1 {
		t.Fatalf("utterances = %d, want 1", len(dialog.utterances))
	}
}

type failingTranscriber struct {
	agent.STTClient
	err error
}

func (s failingTranscriber) TranscribeWAV([]byte) (string, error) {
	return "", s.err
}

func TestRunVoiceSessionSTTFailure(t *testing.T) {
	for _, tc := range []struct {
		name       string
		stt        agent.STTClient
		route      agent.RealtimeAudioRoute
		wantSpeech bool
	}{
		{"gateway", failingTranscriber{err: errors.New("Bad Gateway")}, agent.RealtimeAudioRouteDevice, true},
		{"browser gateway", failingTranscriber{err: errors.New("Bad Gateway")}, agent.RealtimeAudioRouteWeb, true},
		{"missing client", nil, agent.RealtimeAudioRouteDevice, true},
		{"canceled", failingTranscriber{err: context.Canceled}, agent.RealtimeAudioRouteDevice, false},
		{"empty transcript", failingTranscriber{}, agent.RealtimeAudioRouteDevice, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := agent.DefaultConfig()
			cfg.Locale = "zh-CN"
			runtime := agent.NewRuntimeWithDeps(cfg, nil, nil, nil, agent.NewSkillIndex())
			dialog := &fakeAudioDialog{
				voice:              agent.NewRealtimeVoiceSession(fakeRouteAudio(tc.route)),
				frameSamples:       2,
				chunks:             []*agent.AudioChunkResult{{PCM: pcm16BytesFromSamples(100, 200)}},
				utterancesToReturn: [][]int16{{100, 200}},
				prepareTurnInput: func([]int16) (agent.TurnInput, error) {
					return agent.PrepareAudioInput("stt", tc.stt, nil, "", "", nil)
				},
			}
			runVoiceSession(cfg, dialog, runtime, make(chan os.Signal, 1), make(chan voiceEvent, 1))
			if len(dialog.utterances) != 1 || len(dialog.voiceTurnContexts) != 0 {
				t.Fatalf("captured %d utterances, started %d model turns", len(dialog.utterances), len(dialog.voiceTurnContexts))
			}
			var want []string
			if tc.wantSpeech {
				want = []string{"语音识别服务暂时不可用，请检查网络或模型配置。"}
			}
			if !slices.Equal(dialog.spoken, want) {
				t.Fatalf("spoken = %q, want %q", dialog.spoken, want)
			}
		})
	}
}

func TestRunVoiceSessionPersistsCompletedTurn(t *testing.T) {
	sigChan := make(chan os.Signal, 1)
	dialog := &fakeAudioDialog{
		frameSamples: 2,
		chunkBatches: [][]*agent.AudioChunkResult{
			{{PCM: pcm16BytesFromSamples(100, 200)}},
			{},
		},
		utterancesToReturn: [][]int16{
			{100, 200},
		},
		repeatEmpty: true,
		readDelay:   time.Millisecond,
		prepareTurnInput: func(utterance []int16) (agent.TurnInput, error) {
			return agent.TurnInput{InputText: "现在几点了？", Transcript: "现在几点了？"}, nil
		},
		runTurn: func(ctx context.Context) (agent.RunResult, error) {
			return agent.RunResult{EpisodeID: "ep_voice", Output: "现在是凌晨 1 点 42 分。"}, nil
		},
	}

	exit := runVoiceSession(agent.Config{VoiceFollowupTimeoutMs: 5}, dialog, nil, sigChan, make(chan voiceEvent, 1))
	if exit {
		t.Fatal("runVoiceSession returned exit=true")
	}
	if len(dialog.persistedTurns) != 1 {
		t.Fatalf("persisted turns = %d, want 1", len(dialog.persistedTurns))
	}
	turn := dialog.persistedTurns[0]
	if turn.input.Transcript != "现在几点了？" {
		t.Fatalf("persisted transcript = %q, want voice transcript", turn.input.Transcript)
	}
	if turn.result.EpisodeID != "ep_voice" || turn.result.Output != "现在是凌晨 1 点 42 分。" {
		t.Fatalf("persisted result = %#v, want completed voice result", turn.result)
	}
	if len(turn.utterance) != 2 || turn.utterance[0] != 100 || turn.utterance[1] != 200 {
		t.Fatalf("persisted utterance = %#v, want captured samples", turn.utterance)
	}
}

func TestRunVoiceSessionClosesWhenAgentRequestsWaitForWakeup(t *testing.T) {
	sigChan := make(chan os.Signal, 1)
	dialog := &fakeAudioDialog{
		frameSamples: 2,
		chunkBatches: [][]*agent.AudioChunkResult{
			{{PCM: pcm16BytesFromSamples(100, 200)}},
		},
		utterancesToReturn: [][]int16{
			{100, 200},
		},
		runTurn: func(ctx context.Context) (agent.RunResult, error) {
			return agent.RunResult{Output: "我先待命，等下次唤醒。", WaitForWakeupRequested: true}, nil
		},
	}

	exit := runVoiceSession(agent.Config{VoiceFollowupTimeoutMs: 100}, dialog, nil, sigChan, make(chan voiceEvent, 1))
	if exit {
		t.Fatal("runVoiceSession returned exit=true")
	}
	if dialog.starts != 1 {
		t.Fatalf("dialog starts = %d, want one recording for the single voice turn", dialog.starts)
	}
	if len(dialog.spoken) != 0 {
		t.Fatalf("spoken = %#v, want no final reply after wait-for-wakeup request", dialog.spoken)
	}
}

func TestRunVoiceSessionDoesNotRecordWhileSpeaking(t *testing.T) {
	sigChan := make(chan os.Signal, 1)
	dialog := &fakeAudioDialog{
		frameSamples: 2,
		chunkBatches: [][]*agent.AudioChunkResult{
			{{PCM: pcm16BytesFromSamples(100, 200)}},
			{},
		},
		utterancesToReturn: [][]int16{
			{100, 200},
		},
		repeatEmpty: true,
		readDelay:   time.Millisecond,
	}
	spokeWhileRecording := false
	dialog.speak = func(ctx context.Context) error {
		if dialog.recordingActive {
			spokeWhileRecording = true
		}
		return nil
	}

	exit := runVoiceSession(agent.Config{VoiceFollowupTimeoutMs: 5}, dialog, nil, sigChan, make(chan voiceEvent, 1))
	if exit {
		t.Fatal("runVoiceSession returned exit=true")
	}
	if !spokeWhileRecording {
		t.Fatal("continuous session should keep recording open while speaking for barge-in")
	}
	if dialog.starts != 1 {
		t.Fatalf("dialog starts = %d, want one continuous session recording", dialog.starts)
	}
	if dialog.stops != 1 {
		t.Fatalf("dialog stops = %d, want session closed once after follow-up timeout", dialog.stops)
	}
	wantOpsPrefix := []string{"start", "reset"}
	if !opsHasPrefix(dialog.ops, wantOpsPrefix) {
		t.Fatalf("dialog ops = %#v, want prefix %#v", dialog.ops, wantOpsPrefix)
	}
	if i := slices.Index(dialog.ops, "session_end_cue"); i != len(dialog.ops)-1 || dialog.ops[i-1] != "stop" {
		t.Fatalf("dialog ops = %#v, want one end cue after stopping the mic", dialog.ops)
	}
	foundSpeak := false
	for _, op := range dialog.ops {
		if op == "speak:reply" {
			foundSpeak = true
			break
		}
	}
	if !foundSpeak {
		t.Fatalf("dialog ops = %#v, want speak:reply while mic stays open", dialog.ops)
	}
}

func TestRunVoiceTurnAppendsAndConfirmsVoiceNotificationTail(t *testing.T) {
	config := agent.DefaultConfig()
	config.Locale = "zh-CN"
	runtime := agent.NewRuntimeWithDeps(config, nil, nil, nil, agent.NewSkillIndex())
	if err := runtime.VoiceNotificationSink().Publish(context.Background(), agent.VoiceNotificationEvent{
		Code: "storage", Severity: agent.SeverityWarning, State: agent.VoiceNotificationActive, DedupeKey: "storage:device",
	}); err != nil {
		t.Fatalf("Publish() error = %v", err)
	}
	dialog := &fakeAudioDialog{}

	runVoiceTurnWithInputContext(
		agent.Config{},
		dialog,
		runtime,
		agent.TurnInput{InputText: "voice"},
		nil,
		make(chan os.Signal, 1),
		make(chan voiceEvent, 1),
		agent.VoiceTurnContext{},
		true,
	)
	if len(dialog.spoken) != 1 || dialog.spoken[0] != "reply。另外提醒一下，设备存储空间不足。" {
		t.Fatalf("spoken texts = %#v", dialog.spoken)
	}

	dialog.spoken = nil
	runVoiceTurnWithInputContext(
		agent.Config{},
		dialog,
		runtime,
		agent.TurnInput{InputText: "voice"},
		nil,
		make(chan os.Signal, 1),
		make(chan voiceEvent, 1),
		agent.VoiceTurnContext{},
		true,
	)
	if len(dialog.spoken) != 1 || dialog.spoken[0] != "reply" {
		t.Fatalf("completed tail repeated in same active cycle: %#v", dialog.spoken)
	}
}

func TestRunVoiceTurnKeepsVoiceNotificationPendingWhenSpeechIsUnavailable(t *testing.T) {
	runtime := agent.NewRuntimeWithDeps(agent.DefaultConfig(), nil, nil, nil, agent.NewSkillIndex())
	if err := runtime.VoiceNotificationSink().Publish(context.Background(), agent.VoiceNotificationEvent{
		Code: "storage", Severity: agent.SeverityWarning, State: agent.VoiceNotificationActive, DedupeKey: "storage:device",
	}); err != nil {
		t.Fatalf("Publish() error = %v", err)
	}
	dialog := &fakeAudioDialog{speechUnavailable: true}

	runVoiceTurnWithInputContext(
		agent.Config{},
		dialog,
		runtime,
		agent.TurnInput{InputText: "voice"},
		nil,
		make(chan os.Signal, 1),
		make(chan voiceEvent, 1),
		agent.VoiceTurnContext{},
		true,
	)
	if len(dialog.spoken) != 1 || dialog.spoken[0] != "reply" {
		t.Fatalf("speech-unavailable turn consumed tail: %#v", dialog.spoken)
	}

	prepared := runtime.PrepareSpokenText(context.Background(), agent.SpokenTextInput{ResponseText: "next reply", TailAppendable: true})
	if prepared.Mode != agent.SpokenTextModeTail {
		t.Fatalf("pending reminder mode = %q, want %q", prepared.Mode, agent.SpokenTextModeTail)
	}
}

func TestRunVoiceTurnSpeaksReplacementForFinalLLMFailure(t *testing.T) {
	config := agent.DefaultConfig()
	config.Locale = "zh-CN"
	runtime := agent.NewRuntimeWithDeps(config, nil, nil, nil, agent.NewSkillIndex())
	dialog := &fakeAudioDialog{
		runTurn: func(context.Context) (agent.RunResult, error) {
			return agent.RunResult{TurnFailure: &agent.TurnFailure{Code: agent.TurnFailureNetworkUnavailable}}, errors.New("dial tcp: network is unreachable")
		},
	}

	runVoiceTurnWithInputContext(
		agent.Config{},
		dialog,
		runtime,
		agent.TurnInput{InputText: "voice"},
		nil,
		make(chan os.Signal, 1),
		make(chan voiceEvent, 1),
		agent.VoiceTurnContext{},
		true,
	)
	if len(dialog.spoken) != 1 || dialog.spoken[0] != "当前网络不可用，暂时无法完成这个请求。" {
		t.Fatalf("spoken replacement = %#v", dialog.spoken)
	}
}

func TestRunVoiceTurnDoesNotSpeakReplacementForNonLLMFailure(t *testing.T) {
	runtime := agent.NewRuntimeWithDeps(agent.DefaultConfig(), nil, nil, nil, agent.NewSkillIndex())
	dialog := &fakeAudioDialog{
		runTurn: func(context.Context) (agent.RunResult, error) {
			return agent.RunResult{}, errors.New("reload skills: invalid manifest")
		},
	}

	runVoiceTurnWithInputContext(
		agent.Config{},
		dialog,
		runtime,
		agent.TurnInput{InputText: "voice"},
		nil,
		make(chan os.Signal, 1),
		make(chan voiceEvent, 1),
		agent.VoiceTurnContext{},
		true,
	)
	if len(dialog.spoken) != 0 {
		t.Fatalf("non-LLM failure spoke replacement: %#v", dialog.spoken)
	}
}

func TestRunVoiceTurnSignalWaitsForThinkingGoroutine(t *testing.T) {
	sigChan := make(chan os.Signal, 1)
	events := make(chan voiceEvent, 1)
	runStarted := make(chan struct{})
	ctxCanceled := make(chan struct{})
	dialog := &fakeAudioDialog{
		runTurn: func(ctx context.Context) (agent.RunResult, error) {
			close(runStarted)
			<-ctx.Done()
			close(ctxCanceled)
			return agent.RunResult{}, ctx.Err()
		},
	}

	go func() {
		<-runStarted
		sigChan <- syscall.SIGTERM
	}()

	result := runVoiceTurn(agent.Config{}, dialog, nil, []int16{1}, sigChan, events)
	if result.interrupted || result.waitForWakeupRequested || !result.exit {
		t.Fatalf("runVoiceTurn = interrupted:%v wait:%v exit:%v, want false false true", result.interrupted, result.waitForWakeupRequested, result.exit)
	}
	select {
	case <-ctxCanceled:
	default:
		t.Fatal("RunVoiceTurn goroutine was not finished before signal return")
	}
}

func TestRunVoiceTurnWakeupDuringThinkingImmediatelyCancelsRun(t *testing.T) {
	sigChan := make(chan os.Signal, 1)
	events := make(chan voiceEvent, 1)
	runStarted := make(chan struct{})
	ctxCanceled := make(chan struct{})
	interruptOutputCalls := 0
	dialog := &fakeAudioDialog{
		runTurn: func(ctx context.Context) (agent.RunResult, error) {
			close(runStarted)
			<-ctx.Done()
			close(ctxCanceled)
			return agent.RunResult{}, ctx.Err()
		},
		interruptOutput: func() {
			interruptOutputCalls++
		},
	}

	go func() {
		<-runStarted
		events <- voiceEventWakeup
	}()

	result := runVoiceTurn(agent.Config{}, dialog, nil, []int16{1}, sigChan, events)
	if !result.interrupted || result.exit || result.waitForWakeupRequested || result.nextTurn != nil {
		t.Fatalf("runVoiceTurn = interrupted:%v exit:%v wait:%v nextTurn:%v, want true false false nil",
			result.interrupted, result.exit, result.waitForWakeupRequested, result.nextTurn)
	}
	// Verify the context includes interruption marker and original user input
	followUpContext := result.followUpContext.RuntimeContext
	if !strings.Contains(followUpContext, "Voice interruption") {
		t.Errorf("follow-up context missing interruption marker: %s", followUpContext)
	}
	if !strings.Contains(followUpContext, "voice") {
		t.Errorf("follow-up context missing original user input: %s", followUpContext)
	}
	select {
	case <-ctxCanceled:
	default:
		t.Fatal("RunAgentTurn goroutine was not canceled before result returned")
	}
	if interruptOutputCalls != 1 {
		t.Fatalf("InterruptOutput calls = %d, want 1", interruptOutputCalls)
	}
	if len(dialog.queuedSteers) != 0 {
		t.Fatalf("queued steers = %#v, want none for MCU hard interrupt during thinking", dialog.queuedSteers)
	}
	if dialog.steerInterrupts != 0 {
		t.Fatalf("steer interrupts = %d, want 0 for MCU hard interrupt during thinking", dialog.steerInterrupts)
	}
}

func TestRunVoiceTurnPersistsUserBeforeRunEvents(t *testing.T) {
	sigChan := make(chan os.Signal, 1)
	events := make(chan voiceEvent, 1)
	historyOrder := make([]string, 0, 3)
	dialog := &fakeAudioDialog{
		runTurn: func(ctx context.Context) (agent.RunResult, error) {
			historyOrder = append(historyOrder, "role_output")
			return agent.RunResult{EpisodeID: "ep-voice", Output: "reply"}, nil
		},
		persistVoiceTurn: func(input agent.TurnInput, result agent.RunResult, utterance []int16) {
			if input.InputText != "" || input.Transcript != "" {
				historyOrder = append(historyOrder, "user")
			}
			if result.Output != "" {
				historyOrder = append(historyOrder, "assistant")
			}
		},
	}

	result := runVoiceTurnWithInput(
		agent.Config{},
		dialog,
		nil,
		agent.TurnInput{InputText: "voice command"},
		[]int16{1, 2, 3},
		sigChan,
		events,
	)

	if result.interrupted || result.waitForWakeupRequested || result.exit {
		t.Fatalf("runVoiceTurnWithInput = interrupted:%v wait:%v exit:%v, want false false false", result.interrupted, result.waitForWakeupRequested, result.exit)
	}
	want := []string{"user", "role_output", "assistant"}
	if len(historyOrder) != len(want) {
		t.Fatalf("history order = %#v, want %#v", historyOrder, want)
	}
	for i := range want {
		if historyOrder[i] != want[i] {
			t.Fatalf("history order = %#v, want %#v", historyOrder, want)
		}
	}
}

func TestRunVoiceTurnSignalWaitsForSpeakingGoroutine(t *testing.T) {
	sigChan := make(chan os.Signal, 1)
	events := make(chan voiceEvent, 1)
	speakStarted := make(chan struct{})
	ctxCanceled := make(chan struct{})
	dialog := &fakeAudioDialog{
		runTurn: func(ctx context.Context) (agent.RunResult, error) {
			return agent.RunResult{Output: taggedReply("reply")}, nil
		},
		speak: func(ctx context.Context) error {
			close(speakStarted)
			<-ctx.Done()
			close(ctxCanceled)
			return ctx.Err()
		},
	}

	go func() {
		<-speakStarted
		sigChan <- syscall.SIGTERM
	}()

	result := runVoiceTurn(agent.Config{}, dialog, nil, []int16{1}, sigChan, events)
	if result.interrupted || result.waitForWakeupRequested || !result.exit {
		t.Fatalf("runVoiceTurn = interrupted:%v wait:%v exit:%v, want false false true", result.interrupted, result.waitForWakeupRequested, result.exit)
	}
	select {
	case <-ctxCanceled:
	default:
		t.Fatal("Speak goroutine was not finished before signal return")
	}
}

type batchedCaptureDialog struct {
	*fakeAudioDialog
	batches []int
}

func (d *batchedCaptureDialog) VADBatchFrames() int { return 2 }

func (d *batchedCaptureDialog) ProcessVADBatch(samples []int16) ([]int16, error) {
	frame := d.VADFrameSamples()
	d.batches = append(d.batches, len(samples)/frame)
	for len(samples) >= frame {
		if out, err := d.ProcessVADFrame(samples[:frame]); err != nil || out != nil {
			return out, err
		}
		samples = samples[frame:]
	}
	return nil, nil
}

func TestCaptureUtteranceScoresPendingFrameBeforeReport(t *testing.T) {
	for _, tc := range []struct {
		name    string
		gap     *agent.AudioChunkResult
		dueRead int
		silent  bool
	}{
		{"speech in current read", nil, 1, false},
		{"speech before nil read", nil, 2, false},
		{"speech before empty read", &agent.AudioChunkResult{}, 2, false},
		{"quiet frame yields", nil, 1, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newClassicReportFixture(t, staticTaskRunner{result: "session outcome"})
			f.create(t, "work")
			scores := []float64{0, 0, .9, .9, 0, 0, 0}
			if tc.silent {
				scores[2] = 0
			}
			d := &batchedCaptureDialog{fakeAudioDialog: &fakeAudioDialog{vad: newTestAudioVAD(t, scores)}}
			frame := d.VADFrameSamples()
			// A normal pair, then a complete frame that cannot yet form a pair.
			d.chunks = []*agent.AudioChunkResult{{PCM: pcm16BytesFromSamples(constantSamples(3*frame, 1)...)}}
			if tc.dueRead == 2 {
				d.chunks = append(d.chunks, tc.gap)
			}
			d.chunks = append(d.chunks, &agent.AudioChunkResult{PCM: pcm16BytesFromSamples(constantSamples(4*frame, 2)...)})
			reports := newClassicSessionReports(f.c, d, f.r, nil, nil)
			reports.dueCheck = time.Now().Add(time.Hour)
			reads := 0
			d.onRead = func(*fakeAudioDialog, *agent.AudioChunkResult) {
				reads++
				if reads == tc.dueRead {
					reports.dueCheck = time.Time{}
				}
			}
			got, outcome := captureUtteranceWithTimeout(d, nil, nil, time.Second, reports)
			if tc.silent {
				if outcome != captureReportDue || len(d.frames) != 3 || reads != 1 {
					t.Fatalf("quiet yield: outcome=%v frames=%d reads=%d", outcome, len(d.frames), reads)
				}
				return
			}
			if outcome != captureComplete || len(got) != 5*frame || got[0] != 1 || got[frame] != 2 {
				t.Fatalf("lost speech before report: outcome=%v samples=%d batches=%v", outcome, len(got), d.batches)
			}
			if !slices.Equal(d.batches, []int{2, 1, 2, 2}) {
				t.Fatalf("batches=%v, want pairs except when yielding", d.batches)
			}
		})
	}
}

func TestCaptureUtteranceTimeoutDiscardsSilenceWhenVADNeverDetectedSpeech(t *testing.T) {
	vad := newTestAudioVAD(t, []float64{0.1, 0.1, 0.1, 0.1})
	dialog := &fakeAudioDialog{
		vad: vad,
		chunks: []*agent.AudioChunkResult{
			{PCM: pcm16BytesFromSamples(constantSamples(vad.FrameSamples()*4, 20)...)},
		},
		repeatEmpty: true,
		readDelay:   time.Millisecond,
	}

	utterance, outcome := captureUtteranceWithTimeout(dialog, make(chan os.Signal, 1), make(chan voiceEvent, 1), time.Millisecond, nil)
	if outcome != captureComplete {
		t.Fatalf("capture outcome = %v, want normal completion", outcome)
	}
	if len(utterance) != 0 {
		t.Fatalf("utterance samples = %d, want 0 for pure silence timeout", len(utterance))
	}
}

func TestCaptureUtteranceTimeoutReturnsBufferedSpeechWhenVADStarted(t *testing.T) {
	vad := newTestAudioVAD(t, []float64{0.9, 0.9, 0.9})
	speech := alternatingSamples(vad.FrameSamples()*3, 700, 1000)
	dialog := &fakeAudioDialog{
		vad: vad,
		chunks: []*agent.AudioChunkResult{
			{PCM: pcm16BytesFromSamples(speech...)},
		},
		repeatEmpty: true,
		readDelay:   time.Millisecond,
	}

	utterance, outcome := captureUtteranceWithTimeout(dialog, make(chan os.Signal, 1), make(chan voiceEvent, 1), time.Millisecond, nil)
	if outcome != captureComplete {
		t.Fatalf("capture outcome = %v, want normal completion", outcome)
	}
	if len(utterance) == 0 {
		t.Fatal("expected buffered speech after timeout")
	}
}

func TestCaptureUtteranceWakeupWhileIdleClosesListen(t *testing.T) {
	sigChan := make(chan os.Signal, 1)
	events := make(chan voiceEvent, 1)
	firstRead := true
	dialog := &fakeAudioDialog{
		frameSamples: 2,
		chunkBatches: [][]*agent.AudioChunkResult{
			{{PCM: pcm16BytesFromSamples(100, 200)}},
		},
		repeatEmpty: true,
		readDelay:   time.Millisecond,
		onRead: func(d *fakeAudioDialog, chunk *agent.AudioChunkResult) {
			if firstRead {
				firstRead = false
				events <- voiceEventWakeup
			}
		},
	}

	utterance, outcome := captureUtteranceWithTimeout(dialog, sigChan, events, time.Second, nil)
	if outcome != captureComplete {
		t.Fatalf("capture outcome = %v, want normal completion", outcome)
	}
	if len(utterance) != 0 {
		t.Fatalf("utterance = %#v, want empty so the voice session closes", utterance)
	}
}

func TestCaptureUtteranceWakeupDuringSpeechReturnsCapturedAudio(t *testing.T) {
	sigChan := make(chan os.Signal, 1)
	events := make(chan voiceEvent, 1)
	vad := newTestAudioVAD(t, []float64{0.9, 0.9, 0.9, 0.9, 0.9, 0.9})
	frame := vad.FrameSamples()
	speech := alternatingSamples(frame*6, 700, 1000)
	reads := 0
	dialog := &fakeAudioDialog{
		vad: vad,
		chunks: []*agent.AudioChunkResult{
			{PCM: pcm16BytesFromSamples(speech...)},
		},
		repeatEmpty: true,
		readDelay:   time.Millisecond,
		onRead: func(d *fakeAudioDialog, chunk *agent.AudioChunkResult) {
			reads++
			if reads == 1 {
				// Let the first chunk mark speechDetected, then press wakeup.
				go func() {
					time.Sleep(5 * time.Millisecond)
					events <- voiceEventWakeup
				}()
			}
		},
	}

	utterance, outcome := captureUtteranceWithTimeout(dialog, sigChan, events, time.Second, nil)
	if outcome != captureComplete {
		t.Fatalf("capture outcome = %v, want normal completion", outcome)
	}
	if len(utterance) == 0 {
		t.Fatal("utterance samples = 0, want captured in-progress speech after wakeup")
	}
	if len(utterance) < frame {
		t.Fatalf("utterance samples = %d, want at least one VAD frame of speech", len(utterance))
	}
}

func TestDrainWakeupsWhileListeningClearsPendingEvents(t *testing.T) {
	events := make(chan voiceEvent, 8)
	for i := 0; i < 4; i++ {
		events <- voiceEventWakeup
	}
	drainWakeupsWhileListening(events)
	select {
	case <-events:
		t.Fatal("expected listen-time wakeups to be drained")
	default:
	}
}

func TestRunVoiceSessionRecordingFailureSkipsEndCue(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
	}{
		{"read error", errors.New("recording failed")},
		{"unexpected end of stream", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dialog := &fakeAudioDialog{frameSamples: 2, readErr: tc.err}
			if runVoiceSession(agent.Config{}, dialog, nil, nil, nil) {
				t.Fatal("a recording failure should not shut down the daemon")
			}
			if dialog.stops != 1 || slices.Contains(dialog.ops, "session_end_cue") {
				t.Fatalf("want mic cleanup without a normal end cue, got %v", dialog.ops)
			}
		})
	}
}

func TestRunVoiceSessionClosesOnIdleWakeup(t *testing.T) {
	sigChan := make(chan os.Signal, 1)
	events := make(chan voiceEvent, 1)
	dialog := &fakeAudioDialog{
		frameSamples: 2,
		chunkBatches: [][]*agent.AudioChunkResult{
			{{PCM: pcm16BytesFromSamples(0, 0)}},
		},
		repeatEmpty: true,
		readDelay:   time.Millisecond,
		onRead: func(d *fakeAudioDialog, chunk *agent.AudioChunkResult) {
			select {
			case events <- voiceEventWakeup:
			default:
			}
		},
	}

	exit := runVoiceSession(agent.Config{VoiceFollowupTimeoutMs: 2000}, dialog, nil, sigChan, events)
	if exit {
		t.Fatal("runVoiceSession returned exit=true")
	}
	if dialog.starts != 1 || dialog.stops != 1 {
		t.Fatalf("recording start/stop = %d/%d, want session open then closed by idle wakeup", dialog.starts, dialog.stops)
	}
	if len(dialog.spoken) != 0 {
		t.Fatalf("spoken = %#v, want no turn after idle wakeup closes the session", dialog.spoken)
	}
}

func TestVoiceSteerListenTimeoutIgnoresFollowupTimeout(t *testing.T) {
	cfg := agent.Config{VoiceFollowupTimeoutMs: 5}
	if got := voiceSteerListenTimeoutForConfig(cfg); got != 45*time.Second {
		t.Fatalf("voiceSteerListenTimeoutForConfig() = %s, want 45s", got)
	}
}

func TestCaptureVoiceSteerInterruptsOutputBeforeRecording(t *testing.T) {
	sigChan := make(chan os.Signal, 1)
	events := make(chan voiceEvent, 1)
	dialog := &fakeAudioDialog{
		frameSamples: 2,
		chunkBatches: [][]*agent.AudioChunkResult{
			{{PCM: pcm16BytesFromSamples(300, 400)}},
		},
		utterancesToReturn: [][]int16{
			{300, 400},
		},
		prepareTurnInput: func(utterance []int16) (agent.TurnInput, error) {
			return agent.TurnInput{InputText: "change course", Transcript: "change course"}, nil
		},
	}

	nextTurn, exit := captureVoiceSteer(agent.Config{VoiceFollowupTimeoutMs: 50}, dialog, sigChan, events)
	if exit {
		t.Fatal("captureVoiceSteer returned exit=true")
	}

	wantOps := []string{"interrupt_output", "start", "reset", "stop"}
	if len(dialog.ops) != len(wantOps) {
		t.Fatalf("dialog ops = %#v, want %#v", dialog.ops, wantOps)
	}
	for i, want := range wantOps {
		if dialog.ops[i] != want {
			t.Fatalf("dialog ops = %#v, want %#v", dialog.ops, wantOps)
		}
	}
	if nextTurn == nil || nextTurn.input.InputText != "change course" {
		t.Fatalf("next turn = %#v, want change course", nextTurn)
	}
	if len(nextTurn.utterance) != 2 || nextTurn.utterance[0] != 300 || nextTurn.utterance[1] != 400 {
		t.Fatalf("next turn utterance = %#v, want captured samples", nextTurn.utterance)
	}
	if len(dialog.queuedSteers) != 0 {
		t.Fatalf("queued steers = %#v, want daemon wakeup interrupt to bypass QueueSteer", dialog.queuedSteers)
	}
}

func TestRunVoiceSessionWakeupInterruptsSpeaking(t *testing.T) {
	sigChan := make(chan os.Signal, 1)
	events := make(chan voiceEvent, 2)
	speakStarted := make(chan struct{})
	ctxCanceled := make(chan struct{})
	speakCalls := 0
	dialog := &fakeAudioDialog{
		frameSamples: 2,
		chunkBatches: [][]*agent.AudioChunkResult{
			{{PCM: pcm16BytesFromSamples(100, 200)}},
			{},
		},
		utterancesToReturn: [][]int16{
			{100, 200},
		},
		repeatEmpty: true,
		readDelay:   time.Millisecond,
		speak: func(ctx context.Context) error {
			speakCalls++
			if speakCalls > 1 {
				return nil
			}
			close(speakStarted)
			<-ctx.Done()
			close(ctxCanceled)
			return ctx.Err()
		},
	}

	go func() {
		<-speakStarted
		events <- voiceEventWakeup
	}()

	exit := runVoiceSession(agent.Config{VoiceFollowupTimeoutMs: 5}, dialog, nil, sigChan, events)
	if exit {
		t.Fatal("runVoiceSession returned exit=true")
	}
	select {
	case <-ctxCanceled:
	default:
		t.Fatal("speaking context was not canceled")
	}
	if len(dialog.spoken) != 1 {
		t.Fatalf("spoken texts = %d, want only interrupted reply without wakeup acknowledgement", len(dialog.spoken))
	}
	if dialog.starts != 1 {
		t.Fatalf("dialog starts = %d, want continuous session recording kept open after wakeup interrupt", dialog.starts)
	}
}

func TestRunVoiceSessionSpeakingInterruptMarksNextUtteranceCorrection(t *testing.T) {
	sigChan := make(chan os.Signal, 1)
	events := make(chan voiceEvent, 1)
	speakStarted := make(chan struct{})
	ctxCanceled := make(chan struct{})
	speakCalls := 0
	dialog := &fakeAudioDialog{
		frameSamples: 2,
		chunkBatches: [][]*agent.AudioChunkResult{
			{{PCM: pcm16BytesFromSamples(100, 200)}},
			{{PCM: pcm16BytesFromSamples(300, 400)}},
		},
		utterancesToReturn: [][]int16{
			{100, 200},
			{300, 400},
		},
		prepareTurnInput: func(utterance []int16) (agent.TurnInput, error) {
			if len(utterance) > 0 && utterance[0] == 300 {
				return agent.TurnInput{InputText: "改成明天。", Transcript: "改成明天。"}, nil
			}
			return agent.TurnInput{InputText: "订今天的票。", Transcript: "订今天的票。"}, nil
		},
		speak: func(ctx context.Context) error {
			speakCalls++
			if speakCalls > 1 {
				return nil
			}
			close(speakStarted)
			<-ctx.Done()
			close(ctxCanceled)
			return ctx.Err()
		},
	}

	go func() {
		<-speakStarted
		events <- voiceEventWakeup
	}()

	exit := runVoiceSession(agent.Config{VoiceFollowupTimeoutMs: 50, VoiceMaxTurns: 1}, dialog, nil, sigChan, events)
	if exit {
		t.Fatal("runVoiceSession returned exit=true")
	}
	select {
	case <-ctxCanceled:
	default:
		t.Fatal("speaking context was not canceled")
	}
	if len(dialog.voiceTurnContexts) != 2 {
		t.Fatalf("voice turn contexts = %#v, want original turn and correction follow-up", dialog.voiceTurnContexts)
	}
	if dialog.voiceTurnContexts[0] != (agent.VoiceTurnContext{}) {
		t.Fatalf("first voice turn context = %#v, want ordinary new task", dialog.voiceTurnContexts[0])
	}
	// Verify the second turn has interruption context with preserved user input and agent response
	secondContext := dialog.voiceTurnContexts[1].RuntimeContext
	if !strings.Contains(secondContext, "Voice interruption") {
		t.Errorf("second turn context missing interruption marker: %s", secondContext)
	}
	if !strings.Contains(secondContext, "订今天的票") && !strings.Contains(secondContext, "总结这段内容") {
		t.Errorf("second turn context missing original user input: %s", secondContext)
	}
	if !strings.Contains(secondContext, "reply") {
		t.Errorf("second turn context missing agent response: %s", secondContext)
	}
}

func TestRunWakeupModeSTTSpeakingInterruptMarksNextTurnCorrection(t *testing.T) {
	advanceWakeup := withWakeupDebounceClock(t, time.Unix(0, 0))
	sigChan := make(chan os.Signal, 1)
	watcher := &fakeWakeupWatcher{fireOnStart: true}
	speakStarted := make(chan struct{})
	ctxCanceled := make(chan struct{})
	voiceSessionDisabled := false
	speakCalls := 0
	var dialog *fakeAudioDialog
	dialog = &fakeAudioDialog{
		frameSamples: 2,
		chunkBatches: [][]*agent.AudioChunkResult{
			{{PCM: pcm16BytesFromSamples(100, 200)}},
			{{PCM: pcm16BytesFromSamples(300, 400)}},
		},
		utterancesToReturn: [][]int16{
			{100, 200},
			{300, 400},
		},
		prepareTurnInput: func(utterance []int16) (agent.TurnInput, error) {
			if len(utterance) > 0 && utterance[0] == 300 {
				return agent.TurnInput{InputText: "短一点。", Transcript: "短一点。"}, nil
			}
			return agent.TurnInput{InputText: "总结这段内容。", Transcript: "总结这段内容。"}, nil
		},
		speak: func(ctx context.Context) error {
			speakCalls++
			if speakCalls > 1 {
				sigChan <- syscall.SIGTERM
				return nil
			}
			close(speakStarted)
			<-ctx.Done()
			close(ctxCanceled)
			return ctx.Err()
		},
	}

	done := make(chan struct{})
	go func() {
		runWakeupMode(agent.Config{InputMode: "stt", VoiceFollowupEnabled: &voiceSessionDisabled, VoiceFollowupTimeoutMs: 50}, dialog, nil, sigChan, func(callback func()) (wakeupWatcher, error) {
			watcher.callback = callback
			return watcher, nil
		})
		close(done)
	}()

	select {
	case <-speakStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("runWakeupMode did not start speaking")
	}
	advanceWakeup(wakeupDebounceInterval + time.Millisecond)
	watcher.callback()

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("runWakeupMode did not stop after correction turn")
	}
	select {
	case <-ctxCanceled:
	default:
		t.Fatal("speaking context was not canceled")
	}
	if len(dialog.voiceTurnContexts) != 2 {
		t.Fatalf("voice turn contexts = %#v, want original turn and correction follow-up", dialog.voiceTurnContexts)
	}
	if dialog.voiceTurnContexts[0] != (agent.VoiceTurnContext{}) {
		t.Fatalf("first voice turn context = %#v, want ordinary new task", dialog.voiceTurnContexts[0])
	}
	// Verify the second turn has interruption context with preserved user input and agent response
	secondContext := dialog.voiceTurnContexts[1].RuntimeContext
	if !strings.Contains(secondContext, "Voice interruption") {
		t.Errorf("second turn context missing interruption marker: %s", secondContext)
	}
	if !strings.Contains(secondContext, "订今天的票") && !strings.Contains(secondContext, "总结这段内容") {
		t.Errorf("second turn context missing original user input: %s", secondContext)
	}
	if !strings.Contains(secondContext, "reply") {
		t.Errorf("second turn context missing agent response: %s", secondContext)
	}
}

func pcm16Bytes(sample int16) []byte {
	return pcm16BytesFromSamples(sample)
}

func pcm16BytesFromSamples(samples ...int16) []byte {
	out := make([]byte, len(samples)*2)
	for i, sample := range samples {
		binary.LittleEndian.PutUint16(out[i*2:], uint16(sample))
	}
	return out
}

func constantSamples(samples int, value int16) []int16 {
	out := make([]int16, samples)
	for i := range out {
		out[i] = value
	}
	return out
}

func alternatingSamples(samples int, center, amplitude int16) []int16 {
	out := make([]int16, samples)
	for i := range out {
		if i%2 == 0 {
			out[i] = center + amplitude
		} else {
			out[i] = center - amplitude
		}
	}
	return out
}
