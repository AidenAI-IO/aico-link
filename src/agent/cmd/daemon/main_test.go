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
	"image"
	"image/jpeg"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"aico-agent/internal/agent"
	"aico-agent/internal/agent/agentpath"
	"aico-agent/internal/agent/contextmanager"
	"aico-agent/internal/agent/messages"
	"aico-agent/internal/agent/realtimevoice"
	"aico-agent/internal/agent/screenprovider"
	"aico-agent/internal/agenttask"
	"aico-agent/internal/logging"
	streamcontract "aico-agent/internal/stream"
	"aico-agent/internal/util"

	langtools "github.com/tmc/langchaingo/tools"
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
	emotion := false
	cfg := agent.Config{
		Prompt: "speak naturally",
		VoiceModel: agent.VoiceModelConfig{
			Provider:               realtimevoice.ProviderQwen,
			Voice:                  "custom-voice",
			EnableSpeechEmotion:    &emotion,
			InputAudioFormat:       "pcm",
			OutputAudioFormat:      "pcm",
			TurnDetection:          "smart_turn",
			TurnDetectionThreshold: floatPtr(0.2),
			TurnDetectionSilenceMs: 900,
		},
	}
	got := realtimeProviderSessionConfig(cfg, nil)
	wantInstructionsPrefix := agent.DefaultRealtimeToolExecutionInstructions + "\n\n" + cfg.Prompt
	if got.Voice != "custom-voice" || !strings.HasPrefix(got.Instructions, wantInstructionsPrefix) || got.TurnDetection != "smart_turn" {
		t.Fatalf("unexpected realtime session config: %+v", got)
	}
	if got.TurnDetectionSilenceMs != 900 || got.TurnDetectionThresh == nil || *got.TurnDetectionThresh != 0.2 {
		t.Fatalf("unexpected turn detection config: %+v", got.TurnDetection)
	}
	if got.EnableSpeechEmotion == nil || *got.EnableSpeechEmotion {
		t.Fatalf("enable_speech_emotion = %#v, want false", got.EnableSpeechEmotion)
	}
	wantTools := []string{
		"get_current_time", "recall_memory", "save_memory", "forget_memory",
		"recall_session_chunks", "audio_volume", "end_conversation",
	}
	if len(got.Tools) != len(wantTools) {
		t.Fatalf("realtime tools = %#v, want %v", got.Tools, wantTools)
	}
	for i, want := range wantTools {
		if got.Tools[i].Name != want {
			t.Fatalf("realtime tool[%d] = %q, want %q", i, got.Tools[i].Name, want)
		}
	}
}

func TestRealtimeSessionConfigSwitchesBackendCommunicationTools(t *testing.T) {
	backendTools := map[string]bool{
		realtimeCreateTaskTool:         true,
		realtimeCancelTaskTool:         true,
		realtimeUpdateTaskTool:         true,
		realtimeQueryTaskTool:          true,
		realtimeResponseUserActionTool: true,
	}
	backendDisabledConfigs := []agent.Config{
		{VoiceModel: agent.VoiceModelConfig{Provider: "gemini", Model: "gemini-3.8-live-extended-thinking"}},
		{VoiceModel: agent.VoiceModelConfig{Provider: "gemini", Model: "gemini-3.8-live"}},
	}
	for _, cfg := range backendDisabledConfigs {
		got := realtimeProviderSessionConfig(cfg, nil)
		for _, tool := range got.Tools {
			if backendTools[tool.Name] {
				t.Fatalf("backend-disabled setup exposed communication tool %q", tool.Name)
			}
		}
		if strings.Contains(got.Instructions, "query_agent_task") {
			t.Fatalf("backend-disabled instructions still reference communication tools: %s", got.Instructions)
		}
	}

	retainedConfigs := []struct {
		name string
		cfg  agent.Config
	}{
		{name: "thinking model", cfg: agent.Config{VoiceModel: agent.VoiceModelConfig{Provider: "gemini", Model: "gemini-3.8-live-extended-thinking", UseBackendAgent: true}}},
		{name: "regular 3.8 live", cfg: agent.Config{VoiceModel: agent.VoiceModelConfig{Provider: "gemini", Model: "gemini-3.8-live", UseBackendAgent: true}}},
		{
			name: "named provider",
			cfg: agent.Config{
				VoiceModel:          agent.VoiceModelConfig{Provider: "gemini-main", UseBackendAgent: true},
				VoiceModelProviders: map[string]agent.VoiceModelProvider{"gemini-main": {Type: "gemini", Model: "models/gemini-3.8-live-extended-thinking"}},
			},
		},
	}
	for _, tc := range retainedConfigs {
		t.Run(tc.name, func(t *testing.T) {
			got := realtimeProviderSessionConfig(tc.cfg, nil)
			toolNames := make(map[string]bool, len(got.Tools))
			for _, tool := range got.Tools {
				toolNames[tool.Name] = true
			}
			for name := range backendTools {
				if !toolNames[name] {
					t.Fatalf("backend-agent mode lost tool %q", name)
				}
			}
			if !strings.Contains(got.Instructions, "query_agent_task") {
				t.Fatalf("backend-agent mode lost backend instructions: %s", got.Instructions)
			}
		})
	}
}

func TestRealtimeSessionConfigTransfersRuntimeToolsWhenBackendDisabled(t *testing.T) {
	toolSet := agent.NewBuiltinToolSet(
		agent.HIDConfig{},
		agent.AudioConfig{},
		agent.SearchConfig{},
		agent.ProxyConfig{},
		agent.WithWaitForWakeupController(agent.NewWaitForWakeupController()),
	)
	runtime := agent.NewRuntimeWithDeps(agent.Config{InputMode: "realtime"}, nil, nil, toolSet, agent.NewSkillIndex())
	defer runtime.Close()

	backendDisabledConfigs := []agent.Config{
		{VoiceModel: agent.VoiceModelConfig{Provider: "gemini", Model: "gemini-3.8-live-extended-thinking"}},
		{VoiceModel: agent.VoiceModelConfig{Provider: "gemini", Model: "gemini-3.8-live"}},
		{
			VoiceModel:          agent.VoiceModelConfig{Provider: "seed"},
			VoiceModelProviders: map[string]agent.VoiceModelProvider{"seed": {Type: "volcengine"}},
		},
	}
	for _, cfg := range backendDisabledConfigs {
		t.Run(cfg.VoiceModel.Provider+cfg.VoiceModel.Model, func(t *testing.T) {
			got := realtimeProviderSessionConfig(cfg, runtime)
			definitions := make(map[string]realtimevoice.Tool, len(got.Tools))
			counts := make(map[string]int, len(got.Tools))
			for _, definition := range got.Tools {
				definitions[definition.Name] = definition
				counts[definition.Name]++
			}
			if _, exposed := definitions[realtimeDelayTestTool]; exposed != (cfg.RealtimeProviderType() == realtimevoice.ProviderVolcengine) {
				t.Fatalf("delay probe exposed=%t for %s", exposed, cfg.VoiceModel.Provider)
			}
			for _, name := range []string{"weather", "web_search", "shell"} {
				if _, ok := definitions[name]; !ok {
					t.Fatalf("backend-disabled setup missing transferred runtime tool %q", name)
				}
			}
			for _, name := range []string{realtimeCreateTaskTool, realtimeCancelTaskTool, realtimeUpdateTaskTool, realtimeQueryTaskTool, realtimeResponseUserActionTool, "request_user_action", "wait_for_wakeup", "screenshot", "touch_gesture", "open_app"} {
				if _, ok := definitions[name]; ok {
					t.Fatalf("backend-disabled setup exposed control tool %q", name)
				}
			}
			if counts[realtimeAudioVolumeTool] != 1 {
				t.Fatalf("audio_volume declaration count = %d, want 1", counts[realtimeAudioVolumeTool])
			}
			if cfg.VoiceModel.Model == "gemini-3.8-live-extended-thinking" {
				weather, ok := runtime.Tool("weather")
				if !ok {
					t.Fatal("runtime is missing weather tool")
				}
				wantSchema, err := json.Marshal(agent.NewToolSpec(weather).LLMSchema())
				if err != nil {
					t.Fatal(err)
				}
				if !bytes.Equal(definitions["weather"].Parameters, wantSchema) {
					t.Fatalf("weather schema = %s, want %s", definitions["weather"].Parameters, wantSchema)
				}
			}
		})
	}

	for _, voice := range []agent.VoiceModelConfig{
		{Provider: "gemini", Model: "gemini-3.8-live-extended-thinking", UseBackendAgent: true},
		{Provider: "gemini", Model: "gemini-3.8-live", UseBackendAgent: true},
		{Provider: "volcengine", Model: "1.3.0.0", UseBackendAgent: true},
	} {
		retained := realtimeProviderSessionConfig(agent.Config{VoiceModel: voice}, runtime)
		retainedNames := make(map[string]bool, len(retained.Tools))
		for _, definition := range retained.Tools {
			retainedNames[definition.Name] = true
		}
		for _, name := range []string{"weather", "web_search", "shell"} {
			if retainedNames[name] {
				t.Fatalf("backend-agent mode unexpectedly exposed runtime tool %q for model %q", name, voice.Model)
			}
		}
		for _, name := range []string{realtimeCreateTaskTool, realtimeCancelTaskTool, realtimeUpdateTaskTool, realtimeQueryTaskTool, realtimeResponseUserActionTool} {
			if !retainedNames[name] {
				t.Fatalf("backend-agent mode lost communication tool %q for model %q", name, voice.Model)
			}
		}
	}
}

func TestRealtimeSessionConfigAppliesTurnDetectionToQwenAndOpenAITypes(t *testing.T) {
	threshold := 0.2
	for _, provider := range []string{"gemini", "xai", "speko"} {
		t.Run(provider, func(t *testing.T) {
			cfg := agent.Config{VoiceModel: agent.VoiceModelConfig{
				Provider: provider, TurnDetection: "smart_turn",
				TurnDetectionThreshold: &threshold, TurnDetectionSilenceMs: 900,
			}}
			got := realtimeProviderSessionConfig(cfg, nil)
			if got.TurnDetection != "" || got.TurnDetectionThresh != nil || got.TurnDetectionSilenceMs != 0 {
				t.Fatalf("%s received Qwen turn detection settings: %+v", provider, got)
			}
		})
	}

	got := realtimeProviderSessionConfig(agent.Config{VoiceModel: agent.VoiceModelConfig{Provider: realtimevoice.ProviderQwen}}, nil)
	if got.TurnDetection != "smart_turn_v2" {
		t.Fatalf("Qwen default turn detection = %q, want smart_turn_v2", got.TurnDetection)
	}

	t.Run(realtimevoice.ProviderOpenAI, func(t *testing.T) {
		session := func(voice agent.VoiceModelConfig) realtimevoice.SessionConfig {
			voice.Provider = realtimevoice.ProviderOpenAI
			return realtimeProviderSessionConfig(agent.Config{VoiceModel: voice}, nil)
		}
		if got := session(agent.VoiceModelConfig{TurnDetectionThreshold: &threshold, TurnDetectionSilenceMs: 500}); got.TurnDetection != "semantic_vad" || got.TurnDetectionThresh != nil || got.TurnDetectionSilenceMs != 0 {
			t.Fatalf("default turn detection = %+v, want semantic_vad without server_vad tuning", got)
		}
		if got := session(agent.VoiceModelConfig{TurnDetection: "semantic_vad", TurnDetectionEagerness: "low", TurnDetectionThreshold: &threshold, TurnDetectionSilenceMs: 500}); got.TurnDetection != "semantic_vad" || got.TurnDetectionEagerness != "low" || got.TurnDetectionThresh != nil || got.TurnDetectionSilenceMs != 0 {
			t.Fatalf("semantic VAD = %+v, want eagerness only", got)
		}
		if got := session(agent.VoiceModelConfig{TurnDetection: "server_vad", TurnDetectionEagerness: "low", TurnDetectionThreshold: &threshold}); got.TurnDetectionEagerness != "" || got.TurnDetectionThresh == nil {
			t.Fatalf("server VAD = %+v, want threshold without eagerness", got)
		}
	})
}

func TestRealtimeDelegatedToolSchemasMatchRuntimeTools(t *testing.T) {
	canonical := []langtools.Tool{
		agent.NewRecallMemoryTool(nil),
		agent.NewSaveMemoryTool(nil),
		agent.NewForgetMemoryTool(nil),
		agent.NewRecallSessionChunksTool(nil),
		agent.NewAudioVolumeTool(""),
	}
	definitions := make(map[string]realtimevoice.Tool)
	for _, definition := range realtimeVoiceToolDefinitions(agent.Config{}, nil) {
		definitions[definition.Name] = definition
	}
	for _, tool := range canonical {
		t.Run(tool.Name(), func(t *testing.T) {
			definition, ok := definitions[tool.Name()]
			if !ok {
				t.Fatalf("realtime tool definition missing %q", tool.Name())
			}
			want, err := json.Marshal(agent.NewToolSpec(tool).LLMSchema())
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(definition.Parameters, want) {
				t.Fatalf("realtime schema for %s = %s, want %s", tool.Name(), definition.Parameters, want)
			}
		})
	}
}

func TestRealtimeSessionConfigUsesDedicatedDefaultInstructions(t *testing.T) {
	cfg := agent.Config{Instruction: "legacy phone automation prompt", Prompt: "Use concise replies."}
	got := realtimeProviderSessionConfig(cfg, nil)
	wantPrefix := agent.DefaultRealtimeToolExecutionInstructions + "\n\n" + cfg.Prompt
	if !strings.HasPrefix(got.Instructions, wantPrefix) {
		t.Fatalf("instructions = %q, want direct-tool default followed by configured prompt and shared guidance", got.Instructions)
	}
	if strings.Contains(got.Instructions, cfg.Instruction) {
		t.Fatal("realtime session reused the legacy agent instruction")
	}
}

func TestRealtimeSessionConfigIncludesConfiguredResponseLanguage(t *testing.T) {
	for _, tc := range []struct {
		locale, language string
	}{
		{locale: "zh-CN", language: "Simplified Chinese"},
		{locale: "en-US", language: "English"},
	} {
		t.Run(tc.locale, func(t *testing.T) {
			cfg := agent.Config{Locale: tc.locale, Prompt: "speak naturally"}
			got := realtimeProviderSessionConfig(cfg, nil)
			if !strings.Contains(got.Instructions, "The configured response locale is "+tc.locale+".") {
				t.Fatalf("realtime instructions missing configured locale: %q", got.Instructions)
			}
			if !strings.Contains(got.Instructions, "Keep explanatory prose in "+tc.language) {
				t.Fatalf("realtime instructions missing fixed response language: %q", got.Instructions)
			}
			// The realtime model speaks directly; a <tts> requirement belongs
			// to the backend agent's text output only.
			for _, useBackend := range []bool{true, false} {
				cfg.VoiceModel.UseBackendAgent = useBackend
				if got := realtimeProviderSessionConfig(cfg, nil).Instructions; strings.Contains(got, "<tts>") {
					t.Fatalf("use_backend_agent=%t: realtime instructions require <tts>: %q", useBackend, got)
				}
			}
		})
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
	got := realtimeProviderSessionConfig(agent.Config{ConfigDir: configDir}, runtime).Instructions
	if !strings.HasSuffix(got, "\n- (preference) Prefers metric units.") || !strings.Contains(got, "\n\n## User profile\n") {
		t.Fatalf("realtime instructions do not end with the user profile:\n%s", got)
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
	if kept := realtimeProviderSessionConfig(agent.Config{ConfigDir: configDir}, runtime).Instructions; kept != got {
		t.Fatalf("failed profile read changed the instructions:\n%s", kept)
	}
}

func TestRealtimeSessionConfigPreservesSpekoAutomaticVoice(t *testing.T) {
	cfg := agent.Config{VoiceModel: agent.VoiceModelConfig{Provider: "speko"}}
	got := realtimeProviderSessionConfig(cfg, nil)
	if got.Voice != "" {
		t.Fatalf("Speko voice = %q, want empty automatic selection", got.Voice)
	}
}

func TestRealtimeSessionConfigResolvesNamedSpekoProviderForDefaults(t *testing.T) {
	cfg := agent.Config{
		VoiceModel:          agent.VoiceModelConfig{Provider: "speko-main"},
		VoiceModelProviders: map[string]agent.VoiceModelProvider{"speko-main": {Type: "speko"}},
	}
	got := realtimeProviderSessionConfig(cfg, nil)
	if got.Voice != "" {
		t.Fatalf("named Speko voice = %q, want empty automatic selection", got.Voice)
	}
}

func TestRealtimeSessionConfigLeavesProviderNativeRatesToAdapters(t *testing.T) {
	cases := []struct {
		provider, upstream string
	}{
		{provider: "qwen"},
		{provider: "gemini"},
		{provider: "openai"},
		{provider: "xai"},
		{provider: "speko", upstream: "google"},
		{provider: "speko", upstream: "xai"},
		{provider: "speko"},
	}
	for _, tc := range cases {
		t.Run(tc.provider+"/"+tc.upstream, func(t *testing.T) {
			cfg := agent.Config{VoiceModel: agent.VoiceModelConfig{Provider: tc.provider, UpstreamProvider: tc.upstream}}
			got := realtimeProviderSessionConfig(cfg, nil)
			if got.InputSampleRate != 0 || got.OutputSampleRate != 0 {
				t.Fatalf("provider rates = %d/%d, want adapter-owned defaults", got.InputSampleRate, got.OutputSampleRate)
			}
		})
	}
}

func TestRealtimeSessionConfigDoesNotApplyQwenVoiceToNativeProviders(t *testing.T) {
	for _, provider := range []string{"openai", "gemini", "xai"} {
		t.Run(provider, func(t *testing.T) {
			cfg := agent.Config{VoiceModel: agent.VoiceModelConfig{Provider: provider}}
			got := realtimeProviderSessionConfig(cfg, nil)
			if got.Voice != "" {
				t.Fatalf("voice = %q, want native provider default", got.Voice)
			}
		})
	}
}

func TestRealtimeClientTurnEndpointDetectsSilenceAfterSpeech(t *testing.T) {
	endpoint := newRealtimeClientTurnEndpoint(100)
	speech := make([]byte, 640)
	for i := 0; i < len(speech); i += 2 {
		binary.LittleEndian.PutUint16(speech[i:], uint16(1000))
	}
	start := time.Unix(0, 0)
	if !endpoint.Observe(speech, start) {
		t.Fatal("speech PCM was not detected")
	}
	if endpoint.Due(start.Add(99 * time.Millisecond)) {
		t.Fatal("endpoint became due before the configured silence duration")
	}
	if !endpoint.Due(start.Add(100 * time.Millisecond)) {
		t.Fatal("endpoint did not become due after the configured silence duration")
	}
	endpoint.Reset()
	if endpoint.Due(start.Add(time.Second)) {
		t.Fatal("reset endpoint remained active")
	}
}

func TestRealtimeDelayTestTool(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		call := realtimevoice.Event{CallID: "probe", Name: realtimeDelayTestTool, Arguments: `{}`}
		results := make(chan realtimeToolResult, 1)
		start := time.Now()
		startRealtimeToolCall(t.Context(), realtimeVoiceToolExecutor{}, call, results, func() {})
		result := <-results
		if elapsed := time.Since(start); elapsed != 20*time.Second {
			t.Fatalf("tool returned after %s", elapsed)
		}
		var reply struct{ Number int }
		if result.isError || result.call.CallID != call.CallID || json.Unmarshal([]byte(result.output), &reply) != nil || reply.Number < 1000 || reply.Number > 9999 {
			t.Fatalf("unexpected delay test result: %+v", result)
		}

		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		start = time.Now()
		canceled := (realtimeVoiceToolExecutor{}).result(ctx, call)
		if !canceled.isError || time.Since(start) != time.Second {
			t.Fatalf("delay test ignored cancellation: %+v", canceled)
		}
	})
}

func TestRealtimeCurrentTimeTool(t *testing.T) {
	// The process clock is UTC; the reply follows the configured zone.
	utc := time.Date(2026, time.August, 20, 6, 30, 0, 0, time.UTC)
	executor := realtimeVoiceToolExecutor{now: func() time.Time { return utc }, timezone: func() string { return "Asia/Shanghai" }}
	output := executor.call(context.Background(), realtimeCurrentTimeTool, `{}`)
	var got struct {
		Datetime         string `json:"datetime"`
		Timezone         string `json:"timezone"`
		UTCOffsetSeconds int    `json:"utc_offset_seconds"`
	}
	if err := json.Unmarshal([]byte(output), &got); err != nil {
		t.Fatalf("decode output: %v", err)
	}
	if got.Datetime != "2026-08-20T14:30:00+08:00" || got.Timezone != "CST" || got.UTCOffsetSeconds != 8*60*60 {
		t.Fatalf("current time output = %+v", got)
	}
}

func TestRealtimeRecallToolDelegatesToRuntimeTool(t *testing.T) {
	recall := &fakeRealtimeTool{output: `{"results":[{"content":"likes concise replies"}]}`}
	executor := realtimeVoiceToolExecutor{
		delegated: map[string]langtools.Tool{realtimeRecallTool: recall},
		now:       time.Now,
	}
	input := `{"tags":["preference"],"limit":3}`
	if got := executor.call(context.Background(), realtimeRecallTool, input); got != recall.output {
		t.Fatalf("recall output = %q, want %q", got, recall.output)
	}
	if recall.input != input {
		t.Fatalf("recall input = %q, want %q", recall.input, input)
	}
}

func TestRealtimeDelegatedToolsReuseRuntimeImplementations(t *testing.T) {
	for _, name := range []string{
		realtimeSaveMemoryTool,
		realtimeForgetMemoryTool,
		realtimeRecallChunksTool,
		realtimeAudioVolumeTool,
	} {
		t.Run(name, func(t *testing.T) {
			tool := &fakeRealtimeTool{output: `{"status":"saved"}`}
			executor := realtimeVoiceToolExecutor{
				delegated: map[string]langtools.Tool{name: tool},
				now:       time.Now,
			}
			input := `{"content":"prefers metric units"}`
			if got := executor.call(context.Background(), name, input); got != tool.output {
				t.Fatalf("%s output = %q, want %q", name, got, tool.output)
			}
			if tool.input != input {
				t.Fatalf("%s input = %q, want %q", name, tool.input, input)
			}
		})
	}
}

func TestRealtimeRuntimeToolCallsReuseUnderlyingTool(t *testing.T) {
	tool := &fakeRealtimeTool{name: "weather", output: `{"location":"Guangzhou"}`}
	executor := realtimeVoiceToolExecutor{
		delegated: map[string]langtools.Tool{"weather": tool},
		now:       time.Now,
	}
	input := `{"location":"Guangzhou"}`
	if got := executor.call(context.Background(), "weather", input); got != tool.output {
		t.Fatalf("weather output = %q, want %q", got, tool.output)
	}
	if tool.input != input {
		t.Fatalf("weather input = %q, want %q", tool.input, input)
	}
}

func TestRealtimeDelegatedToolReportsUnavailableWithoutRuntime(t *testing.T) {
	executor := realtimeVoiceToolExecutor{now: time.Now}
	for _, name := range realtimeDelegatedTools {
		output := executor.call(context.Background(), name, `{}`)
		var got struct {
			Error string `json:"error"`
		}
		if err := json.Unmarshal([]byte(output), &got); err != nil {
			t.Fatalf("decode %s output: %v", name, err)
		}
		if !strings.Contains(got.Error, name) {
			t.Fatalf("%s error = %q, want it to name the tool", name, got.Error)
		}
	}
}

func TestRealtimeEndConversationToolDefersTeardownToSessionLoop(t *testing.T) {
	executor := realtimeVoiceToolExecutor{now: time.Now}
	output := executor.call(context.Background(), realtimeEndConversationTool, `{}`)
	var got struct {
		Status string `json:"status"`
		Error  string `json:"error"`
	}
	if err := json.Unmarshal([]byte(output), &got); err != nil {
		t.Fatalf("decode output: %v", err)
	}
	// The tool must succeed without a runtime or task manager: the session
	// loop performs the teardown after the farewell finishes speaking.
	if got.Status != "ending" || got.Error != "" {
		t.Fatalf("end_conversation output = %+v", got)
	}
}

func TestRealtimeAgentTaskToolsAreNonBlocking(t *testing.T) {
	runner := &fakeBackgroundTaskRunner{
		started: make(chan string, 1),
		release: make(chan struct{}),
	}
	manager := agenttask.NewManager(runner)
	defer manager.Close()
	executor := realtimeVoiceToolExecutor{tasks: manager, now: time.Now}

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

func TestRealtimeQueryTaskWithoutTaskIDListsOutstandingWork(t *testing.T) {
	runner := &fakeBackgroundTaskRunner{started: make(chan string, 1), release: make(chan struct{})}
	manager := agenttask.NewManager(runner)
	defer manager.Close()
	executor := realtimeVoiceToolExecutor{tasks: manager, now: time.Now}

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
			result := executor.result(t.Context(), realtimevoice.Event{Name: tool, Arguments: args})
			var missing struct {
				Error string           `json:"error"`
				Tasks []agenttask.Task `json:"tasks"`
			}
			if err := json.Unmarshal([]byte(result.output), &missing); err != nil {
				t.Fatal(err)
			}
			if !result.isError || missing.Error != "agent task not found" {
				t.Fatalf("missing ID was not reported as an error: %s", result.output)
			}
			if len(missing.Tasks) != 2 || missing.Tasks[0].ID != queued.ID || missing.Tasks[0].Status != agenttask.StatusQueued ||
				missing.Tasks[1].ID != created.ID || missing.Tasks[1].Status != agenttask.StatusRunning || missing.Tasks[1].Prompt != created.Prompt {
				t.Fatalf("expected only the queued and running user tasks: %s", result.output)
			}
		})
	}
}

func TestRealtimeCancelCompletedTaskSuppressesAndRedactsPendingResult(t *testing.T) {
	manager := agenttask.NewManager(staticTaskRunner{result: "stale private result"})
	defer manager.Close()
	executor := realtimeVoiceToolExecutor{tasks: manager, now: time.Now}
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
}

func TestRealtimeQueryTaskAcceptsOmittedTaskID(t *testing.T) {
	definitions := make(map[string]realtimevoice.Tool)
	for _, definition := range realtimeVoiceToolDefinitions(agent.Config{VoiceModel: agent.VoiceModelConfig{UseBackendAgent: true}}, nil) {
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

func TestRealtimeUpdateTaskRequiresCompleteGoal(t *testing.T) {
	definitions := make(map[string]realtimevoice.Tool)
	for _, definition := range realtimeVoiceToolDefinitions(agent.Config{VoiceModel: agent.VoiceModelConfig{UseBackendAgent: true}}, nil) {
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
	message := formatRealtimeTaskUpdates([]agenttask.Task{
		{ID: "task_1", Request: agenttask.Request{Prompt: "first"}, Status: agenttask.StatusCompleted, Result: "done"},
		{ID: "task_2", Request: agenttask.Request{Prompt: "second"}, Status: agenttask.StatusFailed, Error: "boom"},
	}, map[string]realtimeRetelling{"task_2": realtimeRetell})
	for _, value := range []string{"task_1", "task_2", "done", "boom"} {
		if !strings.Contains(message, value) {
			t.Fatalf("aggregated message missing %q: %s", value, message)
		}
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

type realtimeFixtureScreen []byte

func (s realtimeFixtureScreen) LatestFrameWithFormat(string, int, bool, screenprovider.CropHint) (*screenprovider.FrameMetadata, []byte, screenprovider.CaptureInfo, error) {
	return &screenprovider.FrameMetadata{Width: 8, Height: 12, PixelFormat: "jpeg", Bytes: uint64(len(s))}, s, screenprovider.CaptureInfo{}, nil
}

func TestRealtimeDeviceCLIShellReturnsScreenshot(t *testing.T) {
	if _, err := exec.LookPath("curl"); err != nil {
		t.Skip("curl required")
	}
	var frame bytes.Buffer
	if err := jpeg.Encode(&frame, image.NewRGBA(image.Rect(0, 0, 8, 12)), nil); err != nil {
		t.Fatal(err)
	}
	cfg := agent.Config{InputMode: "realtime"}
	tools := agent.NewBuiltinToolSetFromConfig(cfg, agent.ProxyConfig{}, agent.WithScreenProvider(realtimeFixtureScreen(frame.Bytes())))
	runtime := agent.NewRuntimeWithDeps(cfg, nil, nil, tools, agent.NewSkillIndex())
	defer runtime.Close()
	executor := newRealtimeVoiceToolExecutor(runtime, nil, runtime.AvailableTools())
	// Exercise the CLI's scoped request protocol without requiring an installed binary.
	args, err := json.Marshal(map[string]string{"command": `curl -fsS -H "Authorization: Bearer $AICO_DEVICE_CLI_TOKEN" -d '["wait","0"]' "$AICO_DEVICE_CLI_URL/command"`})
	if err != nil {
		t.Fatal(err)
	}
	result := executor.result(context.Background(), realtimevoice.Event{Name: "shell", CallID: "call_1", Arguments: string(args)})
	if result.visual == nil || !strings.Contains(result.output, "[Image omitted:") {
		t.Fatalf("expected a screenshot with text-only fallback, got %q", result.output)
	}
	sender := &recordingToolResultSender{}
	if err := sendRealtimeToolResult(context.Background(), sender, sender, result); err != nil {
		t.Fatal(err)
	}
	if len(sender.images) != 1 || !bytes.Equal(sender.images[0].Data, frame.Bytes()) ||
		!strings.Contains(sender.images[0].Caption, "Device CLI screenshot.") {
		t.Fatalf("expected one Device CLI screenshot, got %d images", len(sender.images))
	}

	failure := executor.result(context.Background(), realtimevoice.Event{Name: "shell", Arguments: `{"command":"echo failed >&2; exit 1"}`})
	var output map[string]string
	if err := json.Unmarshal([]byte(failure.output), &output); err != nil || !strings.Contains(output["error"], "failed") {
		t.Fatalf("expected shell failure to reach the provider, got %q", failure.output)
	}
}

// A visual tool's image never reaches the provider or the user context as
// base64: the context stores it as the backend loop does, a model without
// image input gets a placeholder, and one with image input gets the image.
func TestRealtimeVisualToolResultHandlesImages(t *testing.T) {
	encoded := base64.StdEncoding.EncodeToString([]byte("jpeg-bytes"))
	tool := &fakeRealtimeVisualTool{fakeRealtimeTool{name: "screenshot",
		output: `{"action_output":"ok","width":120,"height":80,"format":"jpeg","size":10,"data":"` + encoded + `"}`}}
	executor := realtimeVoiceToolExecutor{delegated: map[string]langtools.Tool{"screenshot": tool}, now: time.Now}
	call := realtimevoice.Event{Kind: realtimevoice.EventToolCall, CallID: "call_1", Name: "screenshot", Arguments: `{}`}

	result := executor.result(context.Background(), call)
	if result.visual == nil || strings.Contains(result.output, encoded) ||
		!strings.Contains(result.output, "Screenshot size: 120x80 px") || !strings.Contains(result.output, "[Image omitted: "+agent.ImageOmittedModelUnsupported) {
		t.Fatalf("output = %q, want caption and placeholder without image data", result.output)
	}

	// Without action_output the tool content is the observation itself; it
	// still must not carry the image data.
	bare := &fakeRealtimeVisualTool{fakeRealtimeTool{name: "screenshot",
		output: `{"width":120,"height":80,"format":"jpeg","size":10,"data":"` + encoded + `"}`}}
	if observation, ok := agent.SplitVisualToolOutput(bare, bare.output); !ok || strings.Contains(observation.ToolContent(), encoded) {
		t.Fatalf("tool content = %q, want no image data", observation.ToolContent())
	}

	sender := &recordingToolResultSender{}
	if err := sendRealtimeToolResult(context.Background(), sender, nil, result); err != nil {
		t.Fatal(err)
	}
	if sender.output != result.output || sender.images != nil {
		t.Fatalf("text-only send = %+v", sender)
	}
	if err := sendRealtimeToolResult(context.Background(), sender, sender, result); err != nil {
		t.Fatal(err)
	}
	if sender.output != "ok" || len(sender.images) != 1 || string(sender.images[0].Data) != "jpeg-bytes" ||
		!strings.Contains(sender.images[0].Caption, "Screenshot size: 120x80 px") {
		t.Fatalf("image send = %+v, want backend tool content and captioned image", sender)
	}

	manager, err := contextmanager.NewContextManager(t.TempDir(), "system")
	if err != nil {
		t.Fatal(err)
	}
	if err := appendRealtimeToolExecution(manager, call, result.output, result.visual); err != nil {
		t.Fatal(err)
	}
	got := manager.MessageListDump().Messages
	if len(got) != 4 || got[2].ToolResults[0].Content != "ok" || got[3].Role != messages.MessageRoleState {
		t.Fatalf("messages = %+v", got)
	}
	if len(got[3].Attachments) != 1 || got[3].Attachments[0].MIMEType != "image/jpeg" || strings.Contains(got[3].Content, encoded) {
		t.Fatalf("state message = %+v, want stored image attachment", got[3])
	}

	// A state message that does not follow a tool result is replayed as a
	// message of its own.
	if err := manager.AppendMessages([]messages.Message{
		{Role: messages.MessageRoleAssistant, Content: "done"},
		{Role: messages.MessageRoleState, Content: "app_connected: true"},
	}); err != nil {
		t.Fatal(err)
	}
	for _, imageInput := range []bool{false, true} {
		replayer := &recordingContextReplayer{}
		if err := replayRealtimeContext(context.Background(), replayer, manager, nil, imageInput, time.Now(), "UTC"); err != nil {
			t.Fatal(err)
		}
		// The fifth item is the closing time note.
		if len(replayer.items) != 5 || replayer.items[1].Type != "function_call_output" ||
			replayer.items[3].Role != "user" || !strings.Contains(replayer.items[3].Content, "app_connected: true") {
			t.Fatalf("imageInput=%t replayed = %+v", imageInput, replayer.items)
		}
		output := replayer.items[1]
		if imageInput && (len(output.Images) != 1 || string(output.Images[0].Data) != "jpeg-bytes" || output.Output != "ok") {
			t.Fatalf("image replay = %+v", output)
		}
		if !imageInput && (output.Images != nil || !strings.Contains(output.Output, "[Image omitted: ")) {
			t.Fatalf("text replay = %+v", output)
		}
	}
}

func TestRealtimeNoticePersistsAsNoticeInUserContext(t *testing.T) {
	manager, err := contextmanager.NewContextManager(t.TempDir(), "system")
	if err != nil {
		t.Fatal(err)
	}
	notice := formatRealtimeTaskUpdates([]agenttask.Task{{ID: "task_news", Status: agenttask.StatusCompleted, Request: agenttask.Request{Prompt: "read the news"}, Result: "three headlines"}}, nil)
	if err := appendRealtimeNoticeMessage(manager, notice); err != nil {
		t.Fatal(err)
	}
	got := manager.MessageListDump().Messages
	if len(got) != 2 || got[1].Role != messages.MessageRoleNotice || got[1].Content != notice {
		t.Fatalf("messages = %+v, want notice role", got)
	}

	// A recent conversation is replayed with the notice kept apart from user
	// speech, then closed with the time since it ended.
	replayer := &recordingContextReplayer{}
	now := got[1].Timestamp.Add(10 * time.Minute)
	if err := replayRealtimeContext(context.Background(), replayer, manager, nil, false, now, "UTC"); err != nil {
		t.Fatal(err)
	}
	if len(replayer.items) != 2 || !replayer.items[0].ReplayReference || replayer.items[0].Content != util.STag("notice", notice) {
		t.Fatalf("replayed = %+v, want tagged notice then time note", replayer.items)
	}
	if note := replayer.items[1].Content; !replayer.items[1].ReplayReference || replayer.items[1].Role != "user" || !strings.Contains(note, "elapsed: 10m0s") ||
		!strings.Contains(note, "current_time: "+agent.ControllerTimeState(now, "UTC")) {
		t.Fatalf("time note = %q", note)
	}

	// A conversation resumed after a long gap is not replayed as live turns:
	// it comes back as one transcript marked old, then the time note. The
	// work update keeps its outcome, not its instructions for the live turn.
	replayer = &recordingContextReplayer{}
	if err := replayRealtimeContext(context.Background(), replayer, manager, nil, false, got[1].Timestamp.Add(2*time.Hour), "UTC"); err != nil {
		t.Fatal(err)
	}
	instructions, _, _ := strings.Cut(notice, "\n")
	if len(replayer.items) != 2 || !replayer.items[0].ReplayReference || !replayer.items[1].ReplayReference ||
		!strings.HasPrefix(replayer.items[0].Content, "<earlier_conversation>") ||
		!strings.Contains(replayer.items[0].Content, got[1].Timestamp.UTC().Format("2006-01-02")+"\nwork update:") ||
		!strings.Contains(replayer.items[0].Content, `work update: task_id=task_news status=completed task="read the news" result="three headlines"`) ||
		strings.Contains(replayer.items[0].Content, instructions) ||
		!strings.Contains(replayer.items[1].Content, "elapsed: 2h0m0s") {
		t.Fatalf("replayed after gap = %+v, want the old transcript then the time note", replayer.items)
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
	// user-action update, or a finished query result for another task whose
	// goal mentions this one, does not.
	if err := appendRealtimeNoticeMessage(manager, "- task_id=task_done status=completed task=\"read the news\" result=\"three headlines\"\n"+
		"- task_id=task_gone status=running task=\"browse the feed\" pending_user_action=\"unlock the phone\""); err != nil {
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
	// Long turns are kept whole in the old transcript.
	detail := strings.Repeat("keep every detail ", 30) + "end of request"
	if err := manager.AppendMessage(messages.Message{Role: messages.MessageRoleUser, Content: detail}); err != nil {
		t.Fatal(err)
	}
	replayer := &recordingContextReplayer{}
	if err := replayRealtimeContext(context.Background(), replayer, manager, tasks, false, time.Now(), "UTC"); err != nil {
		t.Fatal(err)
	}
	note := replayer.items[len(replayer.items)-1].Content
	for _, want := range []string{
		`work: "browse the feed" stopped without a result when the device restarted`,
		`work: "open the files" was stopped; it is not running.`,
		`work: "read the news" finished and its result was reported earlier`,
		`work: "check the calendar for tomorrow" status=`,
	} {
		if !strings.Contains(note, want) {
			t.Fatalf("time note = %q, want %q", note, want)
		}
	}

	// After a long gap a queried outcome stays in the old transcript, since
	// it may be the only copy of that result.
	replayer = &recordingContextReplayer{}
	if err := replayRealtimeContext(context.Background(), replayer, manager, tasks, false, time.Now().Add(2*time.Hour), "UTC"); err != nil {
		t.Fatal(err)
	}
	transcript := replayer.items[0].Content
	if strings.Contains(transcript, "work update: task_id=task_gone status=completed") {
		t.Fatalf("invalid-ID suggestion was replayed as a result: %q", transcript)
	}
	for _, want := range []string{
		`work update: task_id=task_other status=completed task="inspect task_gone" result="no change"`,
		"user: " + detail,
	} {
		if !strings.Contains(transcript, want) {
			t.Fatalf("old transcript = %q, want %q", transcript, want)
		}
	}
}

func TestRecentRealtimeContextMessagesKeepsLatestTenUserTurns(t *testing.T) {
	var all []messages.Message
	// Each turn's state comes before its user message; a tool image's state
	// follows the tool result. The turn keeps its own state at the cutoff.
	for i := 1; i <= 12; i++ {
		all = append(all,
			messages.Message{Role: messages.MessageRoleState, Content: fmt.Sprintf("turn-state-%d", i)},
			messages.Message{Role: messages.MessageRoleUser, Content: fmt.Sprintf("user-%d", i)},
			messages.Message{Role: messages.MessageRoleToolCall, ToolCalls: []messages.ToolCall{{ID: fmt.Sprintf("call-%d", i)}}},
			messages.Message{Role: messages.MessageRoleToolResult, ToolResults: []messages.ToolResult{{ToolCallID: fmt.Sprintf("call-%d", i)}}},
			messages.Message{Role: messages.MessageRoleState, Content: fmt.Sprintf("tool-state-%d", i)},
			messages.Message{Role: messages.MessageRoleAssistant, Content: fmt.Sprintf("assistant-%d", i)},
		)
	}
	got := recentRealtimeContextMessages(all, 10)
	if len(got) != 60 || got[0].Content != "turn-state-3" || got[1].Content != "user-3" || got[len(got)-1].Content != "assistant-12" {
		t.Fatalf("recent messages = %+v", got)
	}
	// A tool state is not taken for the next turn's state at the cutoff.
	withoutAssistant := append([]messages.Message(nil), all[:5]...)
	withoutAssistant = append(withoutAssistant, all[7:]...)
	if got := recentRealtimeContextMessages(withoutAssistant, 11); got[0].Content != "user-2" {
		t.Fatalf("cutoff after a tool state starts at %+v", got[0])
	}
	for i := 0; i < len(got); i++ {
		if got[i].Role != messages.MessageRoleToolCall {
			continue
		}
		if i+1 >= len(got) || got[i+1].Role != messages.MessageRoleToolResult ||
			got[i].ToolCalls[0].ID != got[i+1].ToolResults[0].ToolCallID {
			t.Fatalf("tool exchange was split: %+v", got[i:])
		}
	}
}

func TestRotateRealtimeContextForReplayStartsRevisionWhenTruncated(t *testing.T) {
	sessionFolder := t.TempDir()
	manager, err := contextmanager.NewContextManager(sessionFolder, "system")
	if err != nil {
		t.Fatal(err)
	}
	for i := 1; i <= 3; i++ {
		if err := manager.AppendMessages([]messages.Message{
			{Role: messages.MessageRoleUser, Content: fmt.Sprintf("user-%d", i)},
			{Role: messages.MessageRoleAssistant, Content: fmt.Sprintf("assistant-%d", i)},
		}); err != nil {
			t.Fatal(err)
		}
	}
	originalSessionID := manager.GetSessionID()

	rotated, err := rotateRealtimeContextForReplay(manager, 2)
	if err != nil {
		t.Fatal(err)
	}
	if rotated.GetSessionID() == originalSessionID {
		t.Fatal("truncated context reused the original session")
	}
	if rotated != manager {
		t.Fatal("context manager pointer changed during replay rotation")
	}
	dump := rotated.MessageListDump()
	if dump.ParentSessionID != originalSessionID {
		t.Fatalf("parent session = %q, want %q", dump.ParentSessionID, originalSessionID)
	}
	if len(dump.Messages) != 5 ||
		dump.Messages[0].Role != messages.MessageRoleSystem ||
		dump.Messages[1].Content != "user-2" ||
		dump.Messages[4].Content != "assistant-3" {
		t.Fatalf("rotated messages = %+v", dump.Messages)
	}
	current, err := contextmanager.LoadContextManagerFromCurrentSession(sessionFolder)
	if err != nil {
		t.Fatal(err)
	}
	if current.GetSessionID() != rotated.GetSessionID() {
		t.Fatalf("current session = %q, want %q", current.GetSessionID(), rotated.GetSessionID())
	}
}

func TestRotateRealtimeContextForReplayReusesSessionWithoutTruncation(t *testing.T) {
	manager, err := contextmanager.NewContextManager(t.TempDir(), "system")
	if err != nil {
		t.Fatal(err)
	}
	if err := manager.AppendMessage(messages.Message{Role: messages.MessageRoleUser, Content: "hello"}); err != nil {
		t.Fatal(err)
	}

	got, err := rotateRealtimeContextForReplay(manager, 10)
	if err != nil {
		t.Fatal(err)
	}
	if got.GetSessionID() != manager.GetSessionID() {
		t.Fatal("untruncated context started a new session")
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
	return realtimeRecallTool
}
func (t *fakeRealtimeTool) Description() string { return "fake recall" }
func (t *fakeRealtimeTool) Call(_ context.Context, input string) (string, error) {
	t.input = input
	return t.output, nil
}

type fakeRealtimeVisualTool struct{ fakeRealtimeTool }

func (t *fakeRealtimeVisualTool) ReturnsVisualObservation() bool { return true }

type recordingToolResultSender struct {
	output string
	images []realtimevoice.Image
}

func (r *recordingToolResultSender) SendToolResult(_ context.Context, _ string, output string) error {
	r.output, r.images = output, nil
	return nil
}

func (r *recordingToolResultSender) SendToolResultWithImages(_ context.Context, _ string, output string, images []realtimevoice.Image) error {
	r.output, r.images = output, images
	return nil
}

type recordingContextReplayer struct{ items []realtimevoice.ContextItem }

func (r *recordingContextReplayer) ReplayContext(_ context.Context, items []realtimevoice.ContextItem) error {
	r.items = append(r.items, items...)
	return nil
}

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
