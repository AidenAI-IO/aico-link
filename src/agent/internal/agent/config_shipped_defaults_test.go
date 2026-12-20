package agent

import (
	"os"
	"path/filepath"
	"testing"
)

// shippedConfigPaths are the agent.toml files published with the firmware.
// The Debian image installs an external agent.toml into userdata; the file here
// is the documented example and the canonical shipped device profile.
var shippedConfigPaths = []string{
	filepath.Join("src", "agent", "config", "agent.toml"),
}

func repoRootForTest(t *testing.T) string {
	t.Helper()
	root, err := filepath.Abs(filepath.Join("..", "..", "..", ".."))
	if err != nil {
		t.Fatalf("resolve repo root: %v", err)
	}
	return root
}

// TestShippedConfigsAgreeWithDefaults pins every value the shipped agent.toml
// files spell out to the canonical default. A value that differs is a silent
// trap: the config web UI shows the file's value but labels the field with the
// DefaultConfig() one, and a config lacking the section resolves to something
// else again.
func TestShippedConfigsAgreeWithDefaults(t *testing.T) {
	repoRoot := repoRootForTest(t)
	defaults := DefaultConfig()

	for _, relative := range shippedConfigPaths {
		path := filepath.Join(repoRoot, relative)
		if _, err := os.Stat(path); err != nil {
			t.Fatalf("stat %s: %v", relative, err)
		}
		shipped, err := LoadResolvedConfig(path)
		if err != nil {
			t.Fatalf("load %s: %v", relative, err)
		}

		// Fields whose defaults are resolved at load time rather than in
		// DefaultConfig() are compared through their accessors.
		if got, want := shipped.QuickCapture.GPIOPin, defaults.QuickCapture.GPIOPin; got != want {
			t.Errorf("%s: quick_capture.gpio_pin = %d, DefaultConfig() = %d", relative, got, want)
		}
		if got, want := shipped.QuickCapture.EnabledOrDefault(), defaults.QuickCapture.EnabledOrDefault(); got != want {
			t.Errorf("%s: quick_capture.enabled = %v, DefaultConfig() = %v", relative, got, want)
		}
		if got, want := shipped.QuickCapture.ScreenMemoryTTLOrDefault(), defaults.QuickCapture.ScreenMemoryTTLOrDefault(); got != want {
			t.Errorf("%s: quick_capture.screen_memory_ttl = %q, DefaultConfig() = %q", relative, got, want)
		}
		// Exercise startup with the template's environment references, not
		// just the editor's saved selection.
		t.Setenv("DASHSCOPE_API_KEY", "test-key")
		t.Setenv("DASHSCOPE_WORKSPACE_ID", "")
		if got := shipped.InputModeOrDefault(); got == "realtime" {
			t.Fatal("Qwen Live must not be auto-selected without a workspace")
		}
		t.Setenv("DASHSCOPE_WORKSPACE_ID", "ws-sample")
		runtime, err := LoadRuntimeConfig(path)
		if err != nil {
			t.Fatal(err)
		}
		if runtime.VoiceModel.WorkspaceID != "ws-sample" {
			t.Fatal("Qwen Live workspace ID was not resolved")
		}
		if got := runtime.InputModeOrDefault(); got != shipped.InputModeOrDefault() || got != defaultInputMode {
			t.Errorf("%s: runtime mode %q, editor mode %q, want %q", relative, got, shipped.InputModeOrDefault(), defaultInputMode)
		}
	}
}
