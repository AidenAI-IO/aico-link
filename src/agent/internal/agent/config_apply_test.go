package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"aico-agent/internal/agent/agentpath"
	"aico-agent/internal/agent/contextmanager"
	"aico-agent/internal/agent/model"
	"aico-agent/internal/agent/realtimevoice"
	"aico-agent/internal/agenttask"
	"aico-agent/internal/useragent"

	langtools "github.com/tmc/langchaingo/tools"

	"github.com/tmc/langchaingo/llms"
)

func waitForConfigApplied(t *testing.T, r *Runtime) ConfigApplyStatus {
	t.Helper()
	deadline := time.After(3 * time.Second)
	ticker := time.NewTicker(time.Millisecond)
	defer ticker.Stop()
	for {
		status := r.ConfigApplyStatus()
		if !status.Pending {
			if status.Error != "" {
				t.Fatalf("apply failed: %s", status.Error)
			}
			return status
		}
		select {
		case <-deadline:
			t.Fatal("config application did not finish")
		case <-ticker.C:
		}
	}
}

func TestConfigApplyWaitsForRunAndKeepsRuntimeIdentity(t *testing.T) {
	cfg := DefaultConfig()
	cfg.ConfigDir = t.TempDir()
	cfg.Model.Provider = "fake"
	r := &Runtime{config: cfg, models: NewModelManager(cfg.Model, ProxyConfig{})}
	defer r.Close()
	unlock, err := r.lockRun(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	next := cfg
	next.MaxIterations = 12
	status := r.QueueConfig(next, 1)
	if !status.Pending {
		t.Fatal("save did not queue")
	}
	if r.ConfigSnapshot().MaxIterations == 12 {
		t.Fatal("changed a running task")
	}
	identity := r.models
	unlock()
	status = waitForConfigApplied(t, r)
	if !status.Applied || status.AppliedRevision != 1 || r.ConfigSnapshot().MaxIterations != 12 || r.models != identity {
		t.Fatalf("unexpected state %+v", status)
	}
}

func TestConfigApplyPreservesUSBIdentityUntilReboot(t *testing.T) {
	cfg := DefaultConfig()
	cfg.ConfigDir = t.TempDir()
	r := &Runtime{config: cfg}
	defer r.Close()
	next := cfg
	next.Device.DeviceType = "Android"
	next.HID.KeyboardLayout = "azerty"
	next.MaxIterations = 21
	r.QueueConfig(next, 2)
	status := waitForConfigApplied(t, r)
	active := r.ConfigSnapshot()
	if !status.RebootRequired || status.Applied || status.AppliedRevision == 2 || active.Device != cfg.Device || active.HID.KeyboardLayout != cfg.HID.KeyboardLayout || active.MaxIterations != 21 {
		t.Fatalf("USB state changed: %+v", status)
	}
	// A later ordinary save must keep the pending reboot visible.
	next.MaxIterations = 22
	r.QueueConfig(next, 3)
	if !waitForConfigApplied(t, r).RebootRequired {
		t.Fatal("lost pending reboot")
	}
	next = cfg
	next.MaxIterations = 23
	r.QueueConfig(next, 4)
	if waitForConfigApplied(t, r).RebootRequired {
		t.Fatal("reverting USB settings should clear reboot")
	}
}

func TestConfigApplyFailureResumesOldComponents(t *testing.T) {
	cfg := DefaultConfig()
	cfg.ConfigDir = t.TempDir()
	r := &Runtime{config: cfg}
	defer r.Close()
	var committed bool
	r.SetConfigPreparer(func(context.Context, Config) (func(bool), error) { return func(ok bool) { committed = ok }, nil })
	next := cfg
	next.TTS.Provider = "not-a-provider"
	if err := r.ApplyConfigSnapshot(next); err == nil {
		t.Fatal("invalid provider accepted")
	}
	if committed || r.ConfigSnapshot().TTS.Provider != cfg.TTS.Provider {
		t.Fatal("failed apply replaced active settings")
	}
}

func TestConfigApplyFailureRollsBackTimezoneEnvironment(t *testing.T) {
	t.Setenv("TZ", "UTC0")
	cfg := DefaultConfig()
	cfg.ConfigDir = t.TempDir()
	cfg.Timezone = "UTC"
	r := &Runtime{config: cfg}
	defer r.Close()

	next := cfg
	next.Timezone = "Asia/Shanghai"
	next.TTS.Provider = "not-a-provider"
	if err := r.ApplyConfigSnapshot(next); err == nil {
		t.Fatal("invalid provider accepted")
	}
	if got := os.Getenv("TZ"); got != "UTC0" {
		t.Fatalf("TZ = %q, want rollback to UTC0", got)
	}
	if got := r.ConfigSnapshot().TimezoneOrDefault(); got != "UTC" {
		t.Fatalf("active timezone = %q, want UTC", got)
	}
}

func TestConfigApplyCoalescesPendingRevisions(t *testing.T) {
	cfg := DefaultConfig()
	cfg.ConfigDir = t.TempDir()
	r := &Runtime{config: cfg}
	defer r.Close()
	entered, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	r.SetConfigPreparer(func(context.Context, Config) (func(bool), error) {
		once.Do(func() { close(entered); <-release })
		return nil, nil
	})
	next := cfg
	next.MaxIterations = 1
	r.QueueConfig(next, 1)
	<-entered
	next.MaxIterations = 2
	r.QueueConfig(next, 2)
	next.MaxIterations = 3
	r.QueueConfig(next, 3)
	close(release)
	status := waitForConfigApplied(t, r)
	if status.AppliedRevision != 3 || r.ConfigSnapshot().MaxIterations != 3 {
		t.Fatalf("lost latest revision %+v", status)
	}
}

func TestConfigApplyPreparationFailureLeavesSnapshotActive(t *testing.T) {
	cfg := DefaultConfig()
	r := &Runtime{config: cfg}
	r.SetConfigPreparer(func(context.Context, Config) (func(bool), error) { return nil, errors.New("cannot open audio") })
	next := cfg
	next.Audio.Socket = "/new.sock"
	if err := r.ApplyConfigSnapshot(next); err == nil {
		t.Fatal("expected prepare failure")
	}
	if r.ConfigSnapshot().Audio.Socket != cfg.Audio.Socket {
		t.Fatal("snapshot changed before prepare succeeded")
	}
}

func TestModelConfigReplacementUpdatesExistingConsumers(t *testing.T) {
	cfg := DefaultConfig()
	cfg.Model.Provider = "fake"
	cfg.Model.Model = "first"
	manager := NewModelManager(cfg.Model, ProxyConfig{})
	before := manager.Spec()
	next := cfg.Model
	next.Model = "second"
	next.ContextWindow = 8192
	manager.replaceConfig(next, t.TempDir())
	after := manager.Spec()
	if before.Name == after.Name || after.Name != "second" || after.ContextWindow != 8192 {
		t.Fatalf("stale model spec: %+v", after)
	}
}

func TestWorkflowsUseCurrentHelperModel(t *testing.T) {
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		var body struct {
			Model string `json:"model"`
			Tools []any  `json:"tools"`
		}
		if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
			t.Error(err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if req.URL.Path != "/v1/chat/completions" || req.Header.Get("Authorization") != "Bearer test" || len(body.Tools) != 0 {
			t.Error("unexpected endpoint, credential or tools")
		}
		// Echo the selected model through each workflow's normal response.
		content := fmt.Sprintf(`{"actions":[{"action":"create","kind":"gui","task":%[1]q}],"summary":%[1]q,"ids":[%[1]q],"field_text":%[1]q,"observed_mode":"ascii","target_matched":true,"composition_pending":false}`, body.Model)
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"choices":[{"finish_reason":"stop","message":{"role":"assistant","content":%q}}]}`, content)
	}))
	defer provider.Close()
	cfg := DefaultConfig()
	cfg.ConfigDir = t.TempDir()
	cfg.Model = ModelConfig{Provider: "openai", Model: "main", BaseURL: provider.URL + "/v1", APIKey: "test",
		APIMode: "chat_completions", ContextWindow: 8192, ModelMaxOutputTokens: 1024}
	manager := NewModelManager(cfg.Model, ProxyConfig{})
	rt := NewRuntimeWithDeps(cfg, manager, nil, nil, NewSkillIndex())
	defer rt.Close()
	// These consumers live across saves. They must not pin the first helper.
	vision := newDecidingTextInputVision(manager, nil)
	merge := NewLLMSkillMergeModel(manager)
	recall := &RecallMemoryTool{}
	recall.SetRerankModel(manager)
	candidates := []MemoryResult{{ID: "main"}, {ID: "fast"}, {ID: "other"}}
	event := realtimevoice.Event{Kind: realtimevoice.EventDelegationCreated, Delegation: &realtimevoice.Delegation{ID: "request", Objective: "open settings"}}
	for _, tc := range []struct{ main, helper, want string }{
		{"main", "", "main"},
		{"main", "fast", "fast"},
		{"other", "fast", "fast"},
		{"other", "other", "other"},
		{"other", "", "other"},
	} {
		cfg.Model.Model, cfg.Model.HelperModel = tc.main, tc.helper
		if err := rt.ApplyConfigSnapshot(cfg); err != nil {
			t.Fatal(err)
		}
		decision, err := rt.DecideRealtimeDelegation(t.Context(), event, nil)
		if err != nil || len(decision) != 1 || decision[0].Task != tc.want {
			t.Fatalf("routing decision = %+v, error = %v; want %q", decision, err, tc.want)
		}
		screen, err := vision.AnalyzeScreen(t.Context(), screenshotResult{Data: "AQID"}, textInputScreenAnalysisRequest{})
		if err != nil || screen.FieldText != tc.want {
			t.Fatalf("vision model = %q, error = %v; want %q", screen.FieldText, err, tc.want)
		}
		merged, err := merge.MergeSkill(t.Context(), SkillMergeInput{})
		if err != nil || merged.Summary != tc.want {
			t.Fatalf("skill merge = %+v, error = %v; want %q", merged, err, tc.want)
		}
		ranked, err := recall.rerankRecallResults(t.Context(), MemoryQuery{}, candidates, 1)
		if err != nil || len(ranked) != 1 || ranked[0].ID != tc.want {
			t.Fatalf("rerank = %+v, error = %v; want %q", ranked, err, tc.want)
		}
		if manager.Spec().Name != tc.main {
			t.Fatal("routing changed the main model")
		}
	}
}

func TestConfigApplyToolSwapWaitsForOperationAndPreservesState(t *testing.T) {
	cfg := DefaultConfig()
	cfg.ConfigDir = t.TempDir()
	cfg.Model.Provider = "fake"
	r, err := NewRuntime(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	old := r.toolSnapshot()
	old.screen.Update(640, 480)
	old.screen.UpdateScreenshot([]byte("jpeg"), 640, 480)
	shell, _ := old.Get("shell")
	r.configOperations.RLock()
	next := r.ConfigSnapshot()
	next.HID.FrameSocket = "/new-frame.sock"
	r.QueueConfig(next, 10)
	time.Sleep(15 * time.Millisecond)
	if r.toolSnapshot() != old {
		t.Fatal("retired tools during an operation")
	}
	r.configOperations.RUnlock()
	waitForConfigApplied(t, r)
	current := r.toolSnapshot()
	if current == old {
		t.Fatal("tools were not replaced")
	}
	if got, _ := current.Get("shell"); got != shell {
		t.Fatal("replaced persistent shell tool")
	}
	if _, _, ok := current.screen.Dimensions(); ok {
		t.Fatal("kept old capture calibration")
	}
	if _, _, _, _, ok := current.screen.LatestScreenshot(0); ok {
		t.Fatal("kept retired screenshot")
	}
	if current.phoneBridge != r.phoneBridge {
		t.Fatal("lost Phone Bridge identity")
	}
}

func TestModelConfigReplacementKeepsInflightRequest(t *testing.T) {
	entered, release := make(chan struct{}), make(chan struct{})
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		var body struct {
			Model string `json:"model"`
		}
		if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
			t.Error(err)
			w.WriteHeader(400)
			return
		}
		if body.Model == "first" {
			close(entered)
			<-release
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"id": "test", "object": "chat.completion", "choices": []any{map[string]any{"index": 0, "finish_reason": "stop", "message": map[string]any{"role": "assistant", "content": body.Model}}}})
	}))
	defer provider.Close()
	cfg := ModelConfig{Provider: "openai", Model: "first", APIKey: "test", BaseURL: provider.URL + "/v1", APIMode: "chat_completions", ContextWindow: 8192, ModelMaxOutputTokens: 1024}
	manager := NewModelManager(cfg, ProxyConfig{})
	type result struct {
		text string
		err  error
	}
	done := make(chan result, 1)
	go func() { value, err := manager.Call(context.Background(), "hello"); done <- result{value, err} }()
	select {
	case <-entered:
	case <-time.After(3 * time.Second):
		t.Fatal("first request never arrived")
	}
	cfg.Model = "second"
	commit, err := manager.prepareReplacement(cfg, t.TempDir())
	if err != nil {
		close(release)
		t.Fatal(err)
	}
	commit()
	value, err := manager.Call(context.Background(), "hello")
	close(release)
	if err != nil || !strings.Contains(value, "second") {
		t.Fatalf("new request=%q %v", value, err)
	}
	previous := <-done
	if previous.err != nil || !strings.Contains(previous.text, "first") {
		t.Fatalf("inflight request=%+v", previous)
	}
}

func TestConfigApplyTogglesLiveActivityAndNotifications(t *testing.T) {
	cfg := DefaultConfig()
	cfg.ConfigDir = t.TempDir()
	cfg.Model.Provider = "fake"
	cfg.LiveActivity.Enabled = new(bool)
	r, err := NewRuntime(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	s := NewServer(r, ":0")
	defer s.Close()
	r.SetConfigPreparer(s.PrepareConfig)
	identity := s.liveActivity
	if identity.StartTask("disabled", "test") != nil {
		t.Fatal("disabled activity started")
	}
	next := r.ConfigSnapshot()
	next.LiveActivity.Enabled = nil
	next.VoiceNotifications.Enabled = new(bool)
	if err := r.ApplyConfigSnapshot(next); err != nil {
		t.Fatal(err)
	}
	if identity != s.liveActivity || identity.StartTask("enabled", "test") == nil {
		t.Fatal("activity did not enable online")
	}
	event := VoiceNotificationEvent{Code: "storage", Severity: SeverityWarning, State: VoiceNotificationActive, DedupeKey: "storage:device"}
	if err := r.voiceNotifications.Publish(context.Background(), event); err != nil {
		t.Fatal(err)
	}
	if r.voiceNotifications.PrepareNotification(context.Background()).Text != "" {
		t.Fatal("disabled notifications delivered")
	}
	next.VoiceNotifications.Enabled = nil
	if err := r.ApplyConfigSnapshot(next); err != nil {
		t.Fatal(err)
	}
	if err := r.voiceNotifications.Publish(context.Background(), event); err != nil {
		t.Fatal(err)
	}
	if r.voiceNotifications.PrepareNotification(context.Background()).Text == "" {
		t.Fatal("notifications did not enable online")
	}
}

func TestConfigApplyUpdatesLogLevelWithoutConfigDir(t *testing.T) {
	var output bytes.Buffer
	cfg := DefaultConfig()
	cfg.ConfigDir = ""
	r := &Runtime{config: cfg, logger: &Logger{logger: log.New(&output, "", 0), minimumLevel: configuredLoggingLevel("info")}}
	defer r.logger.SetLevel("info")
	next := cfg
	next.Log.Level = "debug"

	if err := r.ApplyConfigSnapshot(next); err != nil {
		t.Fatal(err)
	}
	if !r.logger.allows(configuredLoggingLevel("debug")) {
		t.Fatal("debug logging remains disabled after an online log-level update")
	}
}

func TestConfigApplyRebuildsStorageCleanersForNotificationRetention(t *testing.T) {
	cfg := DefaultConfig()
	cfg.ConfigDir = t.TempDir()
	r := &Runtime{config: cfg, storageMonitor: newRuntimeStorageMonitor(cfg, nil)}
	next := cfg
	next.VoiceNotifications.RetentionDays = 30

	if err := r.ApplyConfigSnapshot(next); err != nil {
		t.Fatal(err)
	}
	found := false
	for _, cleaner := range r.storageMonitor.cleaners {
		if cleaner.Name() == "notification_context_30d" {
			found = true
			break
		}
	}
	if !found {
		t.Fatal("notification retention cleaner was not rebuilt with the new retention period")
	}
}

// TestConfigApplyWorkerLogsOutcome keeps online application observable in
// agent.log: a successful reload used to leave no trace there, so a field
// report of "the setting did not take effect" could not be told apart from a
// save that never reached the runtime.
func TestConfigApplyWorkerLogsOutcome(t *testing.T) {
	// The worker publishes the status before it logs, so the log assertion
	// joins the goroutine instead of polling the buffer.
	settle := func(r *Runtime) ConfigApplyStatus {
		deadline := time.Now().Add(3 * time.Second)
		for time.Now().Before(deadline) {
			status := r.ConfigApplyStatus()
			if !status.Pending {
				return status
			}
			time.Sleep(time.Millisecond)
		}
		t.Fatal("config application did not finish")
		return ConfigApplyStatus{}
	}

	t.Run("applied", func(t *testing.T) {
		var output bytes.Buffer
		r := &Runtime{config: Config{ConfigDir: t.TempDir()}}
		r.logger = &Logger{logger: log.New(&output, "", 0)}
		next := r.ConfigSnapshot()
		next.Locale = "zh-CN"
		r.QueueConfig(next, 987654321)
		waitForConfigApplied(t, r)
		r.StopConfigReloads()
		for _, want := range []string{"[INFO][agent][runtime] config_applied", "revision=987654321", "reboot_required=false"} {
			if line := output.String(); !strings.Contains(line, want) {
				t.Fatalf("log %q missing %q", line, want)
			}
		}
	})

	t.Run("failed", func(t *testing.T) {
		var output bytes.Buffer
		r := &Runtime{config: Config{ConfigDir: t.TempDir()}}
		r.logger = &Logger{logger: log.New(&output, "", 0)}
		next := r.ConfigSnapshot()
		next.ConfigDir = t.TempDir()
		r.QueueConfig(next, 42)
		if status := settle(r); status.State != "failed" {
			t.Fatalf("status=%+v", status)
		}
		r.StopConfigReloads()
		for _, want := range []string{"[WARN][agent][runtime] config_apply_failed", "revision=42", "config directory cannot be reloaded"} {
			if line := output.String(); !strings.Contains(line, want) {
				t.Fatalf("log %q missing %q", line, want)
			}
		}
	})
}

// TestConfigApplyLogsRebootStatusPerRevision covers a revision queued while an
// earlier apply is still draining. The status a queued revision publishes must
// not leak into the event of the revision that was actually applied, so each
// event is checked against its own reboot outcome.
func TestConfigApplyLogsRebootStatusPerRevision(t *testing.T) {
	var output bytes.Buffer
	base := DefaultConfig()
	base.ConfigDir = t.TempDir()
	r := &Runtime{config: base}
	r.logger = &Logger{logger: log.New(&output, "", 0)}

	entered, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	r.SetConfigPreparer(func(ctx context.Context, cfg Config) (func(bool), error) {
		once.Do(func() { close(entered) })
		<-release
		return func(bool) {}, nil
	})

	// Revision 1 changes the USB keyboard layout, so it stays pending a reboot.
	// It also changes an ordinary limit: a USB-only edit is normalized back to
	// the active layout and would apply as a no-op.
	first := base
	first.HID.KeyboardLayout = "azerty"
	first.MaxIterations = 7
	r.QueueConfig(first, 1)
	<-entered
	// Revision 2 changes an ordinary limit and needs no reboot.
	second := base
	second.MaxIterations = 5
	r.QueueConfig(second, 2)
	close(release)
	waitForConfigApplied(t, r)
	r.StopConfigReloads()

	eventFor := func(revision uint64) string {
		for _, line := range strings.Split(output.String(), "\n") {
			if strings.Contains(line, fmt.Sprintf("config_applied revision=%d ", revision)) {
				return line
			}
		}
		return ""
	}
	firstEvent := eventFor(1)
	if !strings.Contains(firstEvent, "reboot_required=true") {
		t.Fatalf("revision 1 event = %q, want its own reboot status", firstEvent)
	}
	secondEvent := eventFor(2)
	if !strings.Contains(secondEvent, "reboot_required=false") {
		t.Fatalf("revision 2 event = %q, want its own reboot status", secondEvent)
	}
}

func TestConfigApplyPromptSettingKeepsConversation(t *testing.T) {
	for _, tc := range []struct {
		name         string
		change       func(*Config)
		keepsHistory bool
	}{
		{"locale", func(c *Config) { c.Locale = "en-US" }, true},
		{"timezone", func(c *Config) { c.Timezone = "Asia/Tokyo" }, true},
		{"model", func(c *Config) { c.Model.Model = "other-model" }, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			configDir := ensureTestConfigDir(t, t.TempDir())
			llmModel := &scriptedModel{responses: []*llms.ContentResponse{contentResponse("first answer"), contentResponse("GUI answer"), contentResponse("second answer")}}
			cfg := Config{
				ConfigDir:     configDir,
				Model:         ModelConfig{Provider: "fake", Model: "test-model"},
				Locale:        "zh-CN",
				Timezone:      "UTC",
				Instruction:   "Answer directly.",
				MaxIterations: 1,
			}
			runtime := NewRuntimeWithDeps(cfg, &testModelResolver{model: llmModel, spec: model.ModelSpec{ContextWindow: 1_000_000}}, NewMemoryManager(""), &ToolSet{tools: map[string]langtools.Tool{}}, NewSkillIndex())
			defer runtime.Close()
			runtime.logger = nil

			if _, err := runtime.Run(context.Background(), RunRequest{Input: "first question"}); err != nil {
				t.Fatalf("first Run() error = %v", err)
			}
			firstSessionID := runtime.contextManager.GetSessionID()
			next := runtime.ConfigSnapshot()
			tc.change(&next)
			if err := runtime.ApplyConfigSnapshot(next); err != nil {
				t.Fatalf("ApplyConfigSnapshot() error = %v", err)
			}
			if _, err := runtime.Run(context.Background(), RunRequest{Input: "separate task", Worker: &agenttask.Request{Kind: agenttask.KindGUI}}); err != nil {
				t.Fatalf("GUI Run() error = %v", err)
			}
			if _, err := runtime.Run(context.Background(), RunRequest{Input: "second question"}); err != nil {
				t.Fatalf("second Run() error = %v", err)
			}

			sent := messageText(llmModel.messages[len(llmModel.messages)-1])
			if got := strings.Contains(sent, "first question") && strings.Contains(sent, "first answer"); got != tc.keepsHistory {
				t.Fatalf("second request carries first turn = %t, want %t:\n%s", got, tc.keepsHistory, sent)
			}
			system := runtime.contextManager.MessageListDump().Messages[0].Content
			want := runtime.buildAgentProfile(runtime.skills, nil, "").SystemPrompt
			if systemPromptIdentity(system) != systemPromptIdentity(want) {
				t.Fatalf("session system prompt was not updated:\n%s", system)
			}
			ancestor, err := runtime.contextManager.HasSessionAncestor(firstSessionID)
			if err != nil {
				t.Fatal(err)
			}
			if ancestor != tc.keepsHistory {
				t.Fatalf("new session descends from the first = %t, want %t", ancestor, tc.keepsHistory)
			}
		})
	}
}

func TestRestartAfterOfflineConfigChange(t *testing.T) {
	for _, tc := range []struct {
		name         string
		change       func(*Config)
		keepsHistory bool
	}{
		{"locale", func(c *Config) { c.Locale = "en-US" }, true},
		{"model", func(c *Config) { c.Model.Model = "other-model" }, false},
		{"model and locale", func(c *Config) { c.Model.Model = "other-model"; c.Locale = "en-US" }, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			configDir := ensureTestConfigDir(t, t.TempDir())
			cfg := Config{
				ConfigDir:     configDir,
				Model:         ModelConfig{Provider: "fake", Model: "test-model"},
				Locale:        "zh-CN",
				Timezone:      "UTC",
				Instruction:   "Answer directly.",
				MaxIterations: 1,
			}
			start := func(cfg Config, llmModel *scriptedModel) *Runtime {
				runtime := NewRuntimeWithDeps(cfg, &testModelResolver{model: llmModel, spec: model.ModelSpec{ContextWindow: 1_000_000}}, NewMemoryManager(""), &ToolSet{tools: map[string]langtools.Tool{}}, NewSkillIndex())
				runtime.logger = nil
				return runtime
			}

			first := start(cfg, &scriptedModel{responses: []*llms.ContentResponse{contentResponse("first answer")}})
			if _, err := first.Run(context.Background(), RunRequest{Input: "first question"}); err != nil {
				t.Fatalf("first Run() error = %v", err)
			}
			firstSessionID := first.contextManager.GetSessionID()
			first.Close()

			// The change is saved while the Agent is stopped, so no live config
			// apply sees it.
			tc.change(&cfg)
			llmModel := &scriptedModel{responses: []*llms.ContentResponse{contentResponse("second answer")}}
			second := start(cfg, llmModel)
			defer second.Close()
			if _, err := second.Run(context.Background(), RunRequest{Input: "second question"}); err != nil {
				t.Fatalf("second Run() error = %v", err)
			}

			sent := messageText(llmModel.messages[len(llmModel.messages)-1])
			if got := strings.Contains(sent, "first question") && strings.Contains(sent, "first answer"); got != tc.keepsHistory {
				t.Fatalf("second request carries first turn = %t, want %t:\n%s", got, tc.keepsHistory, sent)
			}
			ancestor, err := second.contextManager.HasSessionAncestor(firstSessionID)
			if err != nil {
				t.Fatal(err)
			}
			if ancestor != tc.keepsHistory {
				t.Fatalf("session descends from the first = %t, want %t", ancestor, tc.keepsHistory)
			}
		})
	}
}

// The realtime user context holds plain messages any voice provider can
// replay, so only a backend model change starts a new one. Switching the voice
// provider (for example to one that then fails to start) keeps it, whether the
// change is applied live, saved while stopped, or recorded by an older build.
func TestUserContextSurvivesVoiceModelChange(t *testing.T) {
	cfg := DefaultConfig()
	cfg.ConfigDir = t.TempDir()
	cfg.Model.Provider = "fake"
	cfg.VoiceModel.Provider = "qwen"
	r, err := NewRuntime(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	folder := agentpath.UserContextManagerSessionFolder(cfg.ConfigDir)
	if err := r.PrepareUserContext("system"); err != nil {
		t.Fatal(err)
	}
	if _, err := contextmanager.NewContextManager(folder, "system"); err != nil {
		t.Fatal(err)
	}
	conversation := contextmanager.CurrentSessionID(folder)
	keeps := func(step string) {
		t.Helper()
		if err := r.PrepareUserContext("system"); err != nil {
			t.Fatal(err)
		}
		if got := contextmanager.CurrentSessionID(folder); got != conversation {
			t.Fatalf("%s started user context %q, want %q kept", step, got, conversation)
		}
	}

	next := r.ConfigSnapshot()
	next.VoiceModel.Provider = "moss"
	if err := r.ApplyConfigSnapshot(next); err != nil {
		t.Fatal(err)
	}
	keeps("live voice model change")

	if err := os.WriteFile(filepath.Join(folder, conversationIdentityFile), []byte(legacyUserConversationIdentity(r.ConfigSnapshot())), 0o600); err != nil {
		t.Fatal(err)
	}
	keeps("identity recorded before the voice model stopped counting")

	next = r.ConfigSnapshot()
	next.Model.Model = "another-model"
	if err := r.ApplyConfigSnapshot(next); err != nil {
		t.Fatal(err)
	}
	if err := r.PrepareUserContext("system"); err != nil {
		t.Fatal(err)
	}
	if contextmanager.CurrentSessionID(folder) == conversation {
		t.Fatal("backend model change kept the old user context")
	}
}

func TestConfigApplyCancellationWhileWaitingForWorkerPreservesDevices(t *testing.T) {
	cfg := DefaultConfig()
	cfg.ConfigDir = t.TempDir()
	r := &Runtime{config: cfg, userController: useragent.New[RunRequest, RunResult](useragent.Classic)}
	defer r.Close()
	r.workerOperations.RLock()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	next := cfg
	next.Audio.SampleRate = cfg.Audio.SampleRateOrDefault() + 1000
	done := make(chan error, 1)
	go func() { done <- r.applyConfig(ctx, next) }()
	deadline := time.After(time.Second)
	for {
		// A pending writer blocks new readers. The held read lock prevents
		// acquisition, so this proves applyConfig passed its initial ctx check
		// and reached the Worker write-lock wait.
		if !r.workerOperations.TryRLock() {
			break
		}
		r.workerOperations.RUnlock()
		select {
		case <-deadline:
			r.workerOperations.RUnlock()
			t.Fatal("reload did not reach Worker wait")
		case <-time.After(time.Millisecond):
		}
	}
	cancel()
	r.workerOperations.RUnlock()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("cancelled reload returned %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("reload did not stop after Worker exit")
	}
	if r.ConfigSnapshot().Audio != cfg.Audio {
		t.Fatal("cancelled reload replaced audio configuration")
	}
}

// A background worker can use device tools without a user agent, so a
// hardware reload waits for workers in that mode too before closing the old
// devices.
func TestHardwareReloadWaitsForWorkersWithoutAUserAgent(t *testing.T) {
	cfg := DefaultConfig()
	cfg.ConfigDir = t.TempDir()
	r := &Runtime{config: cfg}
	defer r.Close()
	r.workerOperations.RLock()
	next := cfg
	next.Audio.SampleRate = cfg.Audio.SampleRateOrDefault() + 1000
	done := make(chan error, 1)
	go func() { done <- r.applyConfig(context.Background(), next) }()
	deadline := time.After(time.Second)
	for {
		// A pending writer blocks new readers, which shows the reload is
		// waiting for the Worker lock.
		if !r.workerOperations.TryRLock() {
			break
		}
		r.workerOperations.RUnlock()
		select {
		case err := <-done:
			r.workerOperations.RUnlock()
			t.Fatalf("reload replaced devices while a worker held them: %v", err)
		case <-deadline:
			r.workerOperations.RUnlock()
			t.Fatal("reload did not reach the Worker wait")
		case <-time.After(time.Millisecond):
		}
	}
	r.workerOperations.RUnlock()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("reload failed after worker released devices: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("reload did not finish after the worker released its devices")
	}
	if r.ConfigSnapshot().Audio != next.Audio {
		t.Fatalf("reload did not apply audio config: got %+v, want %+v", r.ConfigSnapshot().Audio, next.Audio)
	}
}
