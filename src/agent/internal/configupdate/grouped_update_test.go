package configupdate

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"aico-agent/internal/wakeup"
)

func TestUpdateWritesWakeupSettingsToClassicRuntime(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "agent.toml")
	const source = `[model_settings.providers.local]
type = "openai"
api_key = "secret"

[model_settings.model]
provider = "local"
model = "gpt-old"

[voice_settings.classic.stt]
provider = "openai-whisper"
api_key = "key"

[voice_settings.classic.tts]
provider = "minimax-cn"
api_key = "key"

[voice_settings.mode]
input_mode = "stt"

[voice_settings.classic.runtime]
tap_wakeup_enabled = true
`
	if err := os.WriteFile(path, []byte(source), 0o600); err != nil {
		t.Fatal(err)
	}
	result, err := NewService().Update(path, []byte(`{"config":{"agent":{"wakeup_mode":"keyword"}}}`))
	if err != nil {
		t.Fatalf("Update() error = %v", err)
	}
	if !result.OK {
		t.Fatalf("Update() OK = false error=%q", result.Error)
	}
	if mode, err := wakeup.Load(path); err != nil || mode != wakeup.Keyword {
		t.Fatalf("MCU policy read %q, %v after saving keyword mode", mode, err)
	}
	if _, err := NewService().Update(path, []byte(`{"config":{"agent":{"wakeup_mode":"none"}}}`)); err == nil {
		t.Fatal("update allowed disabling all wake sources")
	}
	if mode, err := wakeup.Load(path); err != nil || mode != wakeup.Keyword {
		t.Fatalf("invalid update changed MCU policy to %q, %v", mode, err)
	}
	for _, value := range []string{`"none"`, `""`} {
		if err := os.WriteFile(path, []byte(source+"wakeup_mode = "+value+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := wakeup.Load(path); err == nil {
			t.Fatalf("MCU accepted invalid mode %s", value)
		}
		if _, err := NewService().Update(path, []byte(`{"config":{"agent":{"wakeup_mode":"both"}}}`)); err != nil {
			t.Fatalf("repairing stored mode %s: %v", value, err)
		}
		if mode, err := wakeup.Load(path); err != nil || mode != wakeup.Both {
			t.Fatalf("MCU policy read %q, %v after repair", mode, err)
		}
	}
}

func TestUpdateWritesMCPEnabledToConversationAgent(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "agent.toml")
	const source = `[model_settings.providers.local]
type = "openai"
api_key = "secret"

[model_settings.model]
provider = "local"
model = "gpt-old"

[voice_settings.classic.stt]
provider = "openai-whisper"
api_key = "key"

[voice_settings.classic.tts]
provider = "minimax-cn"
api_key = "key"

[voice_settings.mode]
input_mode = "stt"

[conversation_settings.agent]
mcp_enabled = true
`
	if err := os.WriteFile(path, []byte(source), 0o600); err != nil {
		t.Fatal(err)
	}
	result, err := NewService().Update(path, []byte(`{"config":{"agent":{"mcp_enabled":false}}}`))
	if err != nil {
		t.Fatalf("Update() error = %v", err)
	}
	if !result.OK {
		t.Fatalf("Update() OK = false error=%q", result.Error)
	}
	updated, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	text := string(updated)
	if !strings.Contains(text, "[conversation_settings.agent]") || !strings.Contains(text, "mcp_enabled = false") {
		t.Fatalf("mcp_enabled missing from conversation_settings.agent: %s", text)
	}
	if strings.Contains(text, "[voice_settings.classic.runtime]") && strings.Contains(text, "mcp_enabled") {
		t.Fatalf("mcp_enabled written under classic.runtime: %s", text)
	}
}

func TestUpdateWritesGroupedTOMLPaths(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "agent.toml")
	const source = `[model_settings.providers.local]
type = "openai"
api_key = "secret"

[model_settings.model]
provider = "local"
model = "gpt-old"

[voice_settings.classic.stt]
provider = "openai-whisper"
api_key = "key"

[voice_settings.classic.tts]
provider = "minimax-cn"
api_key = "key"

[voice_settings.mode]
input_mode = "stt"
`
	if err := os.WriteFile(path, []byte(source), 0o600); err != nil {
		t.Fatal(err)
	}
	result, err := NewService().Update(path, []byte(`{"config":{"model":{"model":"gpt-new"}}}`))
	if err != nil {
		t.Fatalf("Update() error = %v", err)
	}
	if !result.OK {
		t.Fatalf("Update() OK = false, want true")
	}
	// ChangedPaths includes both the explicit change and legacy provider sync paths
	foundModelChange := false
	for _, p := range result.ChangedPaths {
		if p == "model_settings.model.model" {
			foundModelChange = true
			break
		}
	}
	if !foundModelChange {
		t.Fatalf("model_settings.model.model not in ChangedPaths: %v", result.ChangedPaths)
	}
	updated, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	text := string(updated)
	if !strings.Contains(text, "[model_settings.model]") || !strings.Contains(text, `model = "gpt-new"`) {
		t.Fatalf("grouped model section missing from %s", text)
	}
	if strings.Contains(text, "[model]\n") {
		t.Fatalf("legacy model section was written: %s", text)
	}
}
