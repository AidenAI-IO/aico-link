package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"aico-agent/internal/agent/agentpath"
	"aico-agent/internal/agent/contextmanager"
	"aico-agent/internal/agenttask"
	"aico-agent/internal/mcu"
	"aico-agent/internal/routines"
	"github.com/tmc/langchaingo/llms"
	langtools "github.com/tmc/langchaingo/tools"
)

type scheduleTestMCU struct{ timer *mcu.Timer }

func (f *scheduleTestMCU) GetState(context.Context) (*mcu.State, error) {
	return &mcu.State{Generation: "g"}, nil
}
func (f *scheduleTestMCU) GetWakeupTimer(context.Context) (*mcu.Timer, error) {
	if f.timer == nil {
		return &mcu.Timer{}, nil
	}
	return f.timer, nil
}
func (f *scheduleTestMCU) SetWakeupTimer(_ context.Context, s int64, _, _ string) (*mcu.Timer, error) {
	f.timer = &mcu.Timer{Active: true, RemainingS: uint32(s)}
	return f.timer, nil
}
func (f *scheduleTestMCU) CancelWakeupTimer(context.Context, string, string) (*mcu.Timer, error) {
	f.timer = &mcu.Timer{}
	return f.timer, nil
}
func (f *scheduleTestMCU) EventsSince(ctx context.Context, _, _ string, _, _ int) (*mcu.EventPage, error) {
	<-ctx.Done()
	return nil, ctx.Err()
}

func TestScheduleToolCreateListUpdateCancel(t *testing.T) {
	configDir := t.TempDir()
	config := Config{ConfigDir: configDir, InputMode: "realtime", VoiceModel: VoiceModelConfig{UseBackendAgent: true}}
	session, err := contextmanager.NewContextManager(agentpath.ContextManagerSessionFolder(configDir), "system")
	if err != nil {
		t.Fatal(err)
	}
	manager, err := routines.Open(filepath.Join(configDir, "routines", "state.json"), &scheduleTestMCU{}, func(context.Context, routines.Routine) (string, error) { return "", nil })
	if err != nil {
		t.Fatal(err)
	}
	defer manager.Close()
	tool := &ScheduleTool{manager: manager, runtime: &Runtime{config: config}, now: time.Now}
	output, err := tool.Call(context.Background(), `{"action":"create","task":"Check the shipment","delay_s":60,"interval_s":3600}`)
	if err != nil {
		t.Fatal(err)
	}
	var saved struct {
		Result     routines.Routine `json:"result"`
		TimerError string           `json:"timer_error"`
	}
	if err := json.Unmarshal([]byte(output), &saved); err != nil {
		t.Fatal(err)
	}
	if saved.Result.SessionID != session.GetSessionID() || saved.Result.IntervalS != 3600 || saved.TimerError != "" {
		t.Fatalf("saved=%+v", saved)
	}
	output, err = tool.Call(context.Background(), `{"action":"list"}`)
	if err != nil || !strings.Contains(output, saved.Result.ID) {
		t.Fatalf("list=%s err=%v", output, err)
	}
	for _, input := range []map[string]any{
		{"action": "update", "id": saved.Result.ID, "task": "Check again", "delay_s": 120},
		{"action": "cancel", "id": saved.Result.ID},
	} {
		encoded, _ := json.Marshal(input)
		if _, err := tool.Call(context.Background(), string(encoded)); err != nil {
			t.Fatal(err)
		}
	}
	items, _ := manager.List()
	if items[0].Status != "cancelled" || items[0].Task != "Check again" || items[0].IntervalS != 0 {
		t.Fatalf("items=%+v", items)
	}
}

func TestGUIScheduleResumesItsOwnConversationAfterRestart(t *testing.T) {
	cfg := withTestConfigDir(t, Config{Model: ModelConfig{Provider: "fake"}, InputMode: "realtime", VoiceModel: VoiceModelConfig{UseBackendAgent: true}})
	path := filepath.Join(cfg.ConfigDir, "routines", "state.json")
	open := func(model *scriptedModel) (*Runtime, *routines.Manager) {
		t.Helper()
		rt := NewRuntimeWithDeps(cfg, &testModelResolver{model: model}, NewMemoryManager(""), &ToolSet{tools: map[string]langtools.Tool{}}, NewSkillIndex())
		manager, err := routines.Open(path, &scheduleTestMCU{}, rt.runScheduledRoutine)
		if err != nil {
			t.Fatal(err)
		}
		rt.routines = manager
		rt.tools.tools["schedule"] = &ScheduleTool{manager: manager, runtime: rt, now: time.Now}
		return rt, manager
	}
	creator, pending := open(&scriptedModel{responses: []*llms.ContentResponse{
		toolCallResponse("schedule-1", "schedule", `{"action":"create","task":"read the result","delay_s":1}`),
		contentResponse("pickup code from original run: 4729"),
	}})
	if _, err := creator.Run(context.Background(), RunRequest{Input: "schedule a check", Worker: &agenttask.Request{
		Kind: agenttask.KindGUI, SystemPrompt: "Use this private GUI conversation.", Tools: agenttask.NamedTools("schedule"),
	}}); err != nil {
		t.Fatal(err)
	}
	items, _ := pending.List()
	if len(items) != 1 || items[0].GUI == nil {
		t.Fatalf("GUI routine missing: %+v", items)
	}
	if err := creator.Close(); err != nil {
		t.Fatal(err)
	}

	model := &scriptedModel{responses: []*llms.ContentResponse{contentResponse("shared result"), contentResponse("collected")}}
	resumed, due := open(model)
	defer resumed.Close()
	if _, err := resumed.Run(context.Background(), RunRequest{Input: "unrelated shared conversation"}); err != nil {
		t.Fatal(err)
	}
	// The simulated MCU reports an inactive timer after restart. The manager
	// reconciles the expired countdown and executes its persisted occurrence.
	time.Sleep(time.Until(items[0].RunAt.Add(time.Second)))
	due.Start()
	deadline := time.Now().Add(4 * time.Second)
	for {
		items, _ = due.List()
		if items[0].Status == "completed" {
			break
		}
		if items[0].Status == "failed" || time.Now().After(deadline) {
			t.Fatalf("due routine: %+v", items[0])
		}
		time.Sleep(10 * time.Millisecond)
	}
	if items[0].Result != "collected" || len(model.messages) != 2 ||
		!runtimeModelCallContains(model.messages[1], "4729") || runtimeModelCallContains(model.messages[1], "unrelated shared conversation") {
		t.Fatalf("scheduled run resumed wrong conversation: %+v", items[0])
	}
	if len(model.tools[1]) != 1 || model.tools[1][0].Function.Name != "schedule" {
		t.Fatalf("scheduled worker tools = %+v", model.tools[1])
	}
}

func TestScheduleToolRejectsInvalidInput(t *testing.T) {
	manager, err := routines.Open(filepath.Join(t.TempDir(), "state.json"), &scheduleTestMCU{}, func(context.Context, routines.Routine) (string, error) { return "", nil })
	if err != nil {
		t.Fatal(err)
	}
	defer manager.Close()
	tool := &ScheduleTool{manager: manager, runtime: &Runtime{config: Config{ConfigDir: t.TempDir()}}, now: func() time.Time { return time.Now() }}
	for _, input := range []string{
		`{"action":"create","task":"x","delay_s":0}`,
		`{"action":"create","task":"x","delay_s":1,"run_at":"2026-10-23T10:00:00Z"}`,
		`{"action":"create","task":"x","delay_s":864001}`,
		`{"action":"create","task":"x","delay_s":1,"unknown":true}`,
		`{"action":"create","task":"x","delay_s":1} {}`,
		`{"action":"nope"}`,
	} {
		if _, err := tool.Call(context.Background(), input); err == nil {
			t.Errorf("accepted %s", input)
		}
	}
}

func TestScheduleToolRequiresBackendForRealtime(t *testing.T) {
	manager, err := routines.Open(filepath.Join(t.TempDir(), "state.json"), &scheduleTestMCU{}, func(context.Context, routines.Routine) (string, error) { return "", nil })
	if err != nil {
		t.Fatal(err)
	}
	defer manager.Close()
	tool := &ScheduleTool{manager: manager, runtime: &Runtime{config: Config{ConfigDir: t.TempDir(), InputMode: "realtime"}}, now: time.Now}
	_, err = tool.Call(context.Background(), `{"action":"create","task":"x","delay_s":10}`)
	if err == nil || !strings.Contains(err.Error(), "backend agent") {
		t.Fatalf("error=%v", err)
	}
}

func TestStartRoutinesRegistersToolAndPreservesMCUError(t *testing.T) {
	configDir := t.TempDir()
	t.Setenv("AICO_MCU_SERVICE_SOCKET", filepath.Join(configDir, "missing.sock"))
	runtime := NewRuntimeWithDeps(Config{ConfigDir: configDir}, nil, nil, &ToolSet{tools: map[string]langtools.Tool{}}, NewSkillIndex())
	defer runtime.Close()
	if err := runtime.StartRoutines(); err != nil {
		t.Fatal(err)
	}
	first := runtime.routines
	if err := runtime.StartRoutines(); err != nil || first != runtime.routines {
		t.Fatal("startup not idempotent")
	}
	tool, ok := runtime.Tool("schedule")
	if !ok {
		t.Fatal("schedule tool not installed")
	}
	if _, err := contextmanager.NewContextManager(agentpath.ContextManagerSessionFolder(configDir), "system"); err != nil {
		t.Fatal(err)
	}
	if _, err := tool.Call(context.Background(), `{"action":"create","task":"Check it","delay_s":10}`); err == nil {
		t.Fatal("reported success without MCU")
	}
}

func TestStartRoutinesInvalidStateLeavesRuntimeUsable(t *testing.T) {
	for _, data := range []string{`{broken`, `{"version":99}`} {
		t.Run(data, func(t *testing.T) {
			configDir := t.TempDir()
			path := filepath.Join(configDir, "routines", "state.json")
			if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, []byte(data), 0600); err != nil {
				t.Fatal(err)
			}
			model := &interruptTestModel{generate: func(context.Context, []llms.MessageContent) (*llms.ContentResponse, error) {
				return contentResponse("still available"), nil
			}}
			runtime := NewRuntimeWithDeps(Config{ConfigDir: configDir, Model: ModelConfig{Provider: "fake"}}, &testModelResolver{model: model}, NewMemoryManager(""), &ToolSet{tools: map[string]langtools.Tool{}}, NewSkillIndex())
			defer runtime.Close()
			if err := runtime.StartRoutines(); err == nil {
				t.Fatal("accepted invalid routines state")
			}
			if _, ok := runtime.Tool("schedule"); ok || runtime.routines != nil {
				t.Fatal("failed startup installed scheduling")
			}
			result, err := runtime.Run(context.Background(), RunRequest{Input: "Reply still available."})
			if err != nil || result.Output != "still available" {
				t.Fatalf("ordinary task failed: result=%+v err=%v", result, err)
			}
			stored, err := os.ReadFile(path)
			if err != nil || string(stored) != data {
				t.Fatalf("failed startup modified the routines file: data=%q err=%v", stored, err)
			}
		})
	}
}

func TestScheduleOwnsManualMCUTimerHTTP(t *testing.T) {
	manager, err := routines.Open(filepath.Join(t.TempDir(), "state.json"), &scheduleTestMCU{}, func(context.Context, routines.Routine) (string, error) { return "", nil })
	if err != nil {
		t.Fatal(err)
	}
	defer manager.Close()
	routine, err := manager.Save(context.Background(), routines.Routine{Task: "check", SessionID: "s_original", RunAt: time.Now().Add(time.Hour)})
	if err != nil {
		t.Fatal(err)
	}
	calls := 0
	s := &Server{runtime: &Runtime{routines: manager}, mcuRequest: func(context.Context, mcu.Request) (mcu.Response, error) {
		calls++
		return mcu.Response{Status: "OK", Timer: &mcu.Timer{}}, nil
	}}
	for _, method := range []string{"PUT", "DELETE"} {
		r := httptest.NewRequest(method, "/api/mcu/wakeup-timer", strings.NewReader(`{"generation":"g","request_id":"manual","delay_s":10}`))
		r.RemoteAddr = "127.0.0.1:1234"
		w := httptest.NewRecorder()
		s.handleMCU(w, r)
		if w.Code != 409 {
			t.Fatalf("%s status=%d body=%s", method, w.Code, w.Body.String())
		}
	}
	if calls != 0 {
		t.Fatal("manual request changed scheduler timer")
	}
	if _, err := manager.Cancel(context.Background(), routine.ID); err != nil {
		t.Fatal(err)
	}
	r := httptest.NewRequest("PUT", "/api/mcu/wakeup-timer", strings.NewReader(`{"generation":"g","request_id":"manual","delay_s":10}`))
	r.RemoteAddr = "127.0.0.1:1234"
	w := httptest.NewRecorder()
	s.handleMCU(w, r)
	if w.Code != 200 || calls != 1 {
		t.Fatalf("released timer status=%d calls=%d", w.Code, calls)
	}
}

// Updating a stopped GUI routine whose private conversation was already
// cleaned up fails at once, instead of at expiry.
func TestUpdatingARetiredGUIRoutineNeedsItsConversation(t *testing.T) {
	ctx := context.Background()
	cfg := withTestConfigDir(t, Config{Model: ModelConfig{Provider: "fake"}, InputMode: "realtime", VoiceModel: VoiceModelConfig{UseBackendAgent: true}})
	model := &scriptedModel{responses: []*llms.ContentResponse{
		toolCallResponse("schedule-1", "schedule", `{"action":"create","task":"read the result","delay_s":3600}`),
		contentResponse("scheduled"),
		contentResponse("hello"),
	}}
	rt := NewRuntimeWithDeps(cfg, &testModelResolver{model: model}, NewMemoryManager(""), &ToolSet{tools: map[string]langtools.Tool{}}, NewSkillIndex())
	t.Cleanup(func() { _ = rt.Close() })
	manager, err := routines.Open(filepath.Join(cfg.ConfigDir, "routines", "state.json"), &scheduleTestMCU{}, rt.runScheduledRoutine)
	if err != nil {
		t.Fatal(err)
	}
	defer manager.Close()
	manager.SetOnRetire(func(routine routines.Routine) {
		_ = rt.sessionChunkWriter().cleanupGUIConversation(routine.GUI.Folder, guiOwnerScheduled)
	})
	rt.routines = manager
	tool := &ScheduleTool{manager: manager, runtime: rt, now: time.Now}
	rt.tools.tools["schedule"] = tool
	if _, err := rt.Run(ctx, RunRequest{Input: "schedule a check", Worker: &agenttask.Request{
		Kind: agenttask.KindGUI, SystemPrompt: "Use this private GUI conversation.", Tools: agenttask.NamedTools("schedule"),
	}}); err != nil {
		t.Fatal(err)
	}
	items, _ := manager.List()
	if len(items) != 1 || items[0].GUI == nil {
		t.Fatalf("GUI routine missing: %+v", items)
	}
	if _, err := manager.Cancel(ctx, items[0].ID); err != nil {
		t.Fatal(err)
	}
	if _, err := rt.Run(ctx, RunRequest{Input: "hi"}); err != nil {
		t.Fatal(err)
	}
	_, err = tool.Call(ctx, fmt.Sprintf(`{"action":"update","id":%q,"task":"read the result","delay_s":60}`, items[0].ID))
	if err == nil || !strings.Contains(err.Error(), "create a new schedule") {
		t.Fatalf("update of a cleaned-up GUI routine: %v", err)
	}
}

// A rejected update of a stopped GUI routine leaves no schedule hold on its
// conversation.
func TestRejectedGUIRoutineUpdateReleasesItsHold(t *testing.T) {
	ctx := context.Background()
	cfg := withTestConfigDir(t, Config{Model: ModelConfig{Provider: "fake"}, InputMode: "realtime", VoiceModel: VoiceModelConfig{UseBackendAgent: true}})
	model := &scriptedModel{responses: []*llms.ContentResponse{
		toolCallResponse("schedule-1", "schedule", `{"action":"create","task":"read the result","delay_s":3600}`),
		contentResponse("scheduled"),
		contentResponse("hello"),
	}}
	rt := NewRuntimeWithDeps(cfg, &testModelResolver{model: model}, NewMemoryManager(""), &ToolSet{tools: map[string]langtools.Tool{}}, NewSkillIndex())
	t.Cleanup(func() { _ = rt.Close() })
	manager, err := routines.Open(filepath.Join(cfg.ConfigDir, "routines", "state.json"), &scheduleTestMCU{}, rt.runScheduledRoutine)
	if err != nil {
		t.Fatal(err)
	}
	defer manager.Close()
	manager.SetOnRetire(func(routine routines.Routine) {
		_ = rt.sessionChunkWriter().cleanupGUIConversation(routine.GUI.Folder, guiOwnerScheduled)
	})
	rt.routines = manager
	tool := &ScheduleTool{manager: manager, runtime: rt, now: time.Now}
	rt.tools.tools["schedule"] = tool
	if _, err := rt.Run(ctx, RunRequest{Input: "schedule a check", Worker: &agenttask.Request{
		Kind: agenttask.KindGUI, SystemPrompt: "Use this private GUI conversation.", Tools: agenttask.NamedTools("schedule"),
	}}); err != nil {
		t.Fatal(err)
	}
	items, _ := manager.List()
	dir := filepath.Join(agentpath.ContextManagerSessionFolder(cfg.ConfigDir), "gui-worker", items[0].GUI.Folder)
	// A paused task still holds the conversation after the routine stops.
	if err := markGUIConversation(dir, guiOwnerPaused); err != nil {
		t.Fatal(err)
	}
	if _, err := manager.Cancel(ctx, items[0].ID); err != nil {
		t.Fatal(err)
	}
	if _, err := rt.Run(ctx, RunRequest{Input: "hi"}); err != nil {
		t.Fatal(err)
	}
	if _, err := tool.Call(ctx, fmt.Sprintf(`{"action":"update","id":%q,"task":"read the result","delay_s":60,"interval_s":999999}`, items[0].ID)); err == nil {
		t.Fatal("invalid update was accepted")
	}
	if _, err := os.Stat(filepath.Join(dir, guiOwnerScheduled)); !os.IsNotExist(err) {
		t.Fatalf("rejected update left a schedule hold: %v", err)
	}
}
