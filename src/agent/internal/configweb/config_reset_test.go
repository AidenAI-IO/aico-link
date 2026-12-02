package configweb

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"

	"aico-agent/internal/agent"
	"aico-agent/internal/configupdate"
	"github.com/BurntSushi/toml"
)

func TestBuildHandoffResetAgentTOMLKeepsDeviceAndDropsCredentials(t *testing.T) {
	current := []byte(`
[basic_settings.device]
device_type = "iOS"
[basic_settings.device.hid]
keyboard_layout = "qwerty"
[basic_settings.language_timezone]
locale = "zh-CN"
[model_settings.providers.openai-main]
type = "openai"
api_key = "sk-live"
[model_settings.model]
provider = "openai-main"
model = "gpt-test"
[storage_settings.storage]
mount_point = "/mnt/sdcard"
[advanced_settings.hardware.frame_service]
keep_streamon = true
`)
	reset, err := buildHandoffResetAgentTOML(current)
	if err != nil {
		t.Fatal(err)
	}
	var grouped map[string]any
	if _, err := toml.Decode(string(reset), &grouped); err != nil {
		t.Fatal(err)
	}
	if _, ok := grouped["model_settings"]; ok {
		t.Fatalf("model_settings should be cleared: %#v", grouped["model_settings"])
	}
	if _, ok := grouped["basic_settings"].(map[string]any)["language_timezone"]; ok {
		t.Fatal("language_timezone should be cleared for setup again")
	}
	device := grouped["basic_settings"].(map[string]any)["device"].(map[string]any)
	if device["device_type"] != "iOS" {
		t.Fatalf("device_type = %#v", device["device_type"])
	}
	hid := device["hid"].(map[string]any)
	if hid["keyboard_layout"] != "qwerty" {
		t.Fatalf("keyboard_layout = %#v", hid["keyboard_layout"])
	}
	storage := grouped["storage_settings"].(map[string]any)["storage"].(map[string]any)
	if storage["mount_point"] != "/mnt/sdcard" {
		t.Fatalf("storage = %#v", storage)
	}
	frame := grouped["advanced_settings"].(map[string]any)["hardware"].(map[string]any)["frame_service"].(map[string]any)
	if frame["keep_streamon"] != true {
		t.Fatalf("frame_service = %#v", frame)
	}
	if err := validateCanonicalConfigBackup(reset); err != nil {
		t.Fatal(err)
	}
}

func TestConfigResetProxiesHandoffResetRewritesConfigAndSchedulesRestart(t *testing.T) {
	var handoffCalls atomic.Int64
	var sawKeyOnDisk atomic.Bool
	configPath := ""
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/api/handoff-reset" {
			t.Fatalf("upstream request = %s %s", r.Method, r.URL.Path)
		}
		handoffCalls.Add(1)
		data, _ := os.ReadFile(configPath)
		if !strings.Contains(string(data), "sk-live") {
			sawKeyOnDisk.Store(true)
		}
		writeJSON(w, http.StatusOK, map[string]any{"status": "ok"})
	}))
	defer upstream.Close()

	options := testOptions(t)
	options.AgentHTTPBaseURL = upstream.URL
	options.AgentInitScript = "/bin/true"
	configPath = options.AgentConfigPath
	if err := os.WriteFile(options.AgentConfigPath, []byte(`
[basic_settings.device]
device_type = "Android"
[model_settings.providers.openai-main]
type = "openai"
api_key = "sk-live"
[model_settings.model]
provider = "openai-main"
model = "gpt-test"
`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(options.SystemEnvPath, []byte("OPENAI_API_KEY=live\nHTTP_PROXY=http://proxy.example\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	server, err := NewServer(options)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := server.Shutdown(context.Background()); err != nil {
			t.Error(err)
		}
	})
	req := httptest.NewRequest(http.MethodPost, "/api/config/reset", strings.NewReader(`{"confirm":"reset-config"}`))
	req.Header.Set("Content-Type", "application/json")
	ctx, cancel := context.WithCancel(req.Context())
	cancel()
	resp := httptest.NewRecorder()
	server.APIHandler().ServeHTTP(resp, req.WithContext(ctx))
	if resp.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", resp.Code, resp.Body.String())
	}
	var payload map[string]any
	if err := json.Unmarshal(resp.Body.Bytes(), &payload); err != nil {
		t.Fatal(err)
	}
	if payload["agent_restart_scheduled"] != true || payload["credential_env_cleared"] != true {
		t.Fatalf("payload=%v", payload)
	}
	if handoffCalls.Load() != 1 {
		t.Fatalf("handoff-reset calls = %d, want 1", handoffCalls.Load())
	}
	if !sawKeyOnDisk.Load() {
		t.Fatal("expected credentials to be removed from disk before handoff-reset")
	}
	data, err := os.ReadFile(options.AgentConfigPath)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(data), "sk-live") || strings.Contains(string(data), "openai-main") {
		t.Fatalf("credentials remained in config:\n%s", data)
	}
	cfg, err := agent.LoadResolvedConfig(options.AgentConfigPath)
	if err != nil {
		t.Fatal(err)
	}
	dto := configupdate.FromAgentConfig(cfg)
	for name, provider := range dto.ModelProviders {
		if provider.HasAPIKey {
			t.Fatalf("provider %q still reports has_api_key", name)
		}
	}
	if cfg.Device.DeviceType != "Android" {
		t.Fatalf("device_type = %q, want Android", cfg.Device.DeviceType)
	}
	env, err := os.ReadFile(options.SystemEnvPath)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(env), "OPENAI_API_KEY") {
		t.Fatalf("credential env remained: %s", env)
	}
	if !strings.Contains(string(env), "HTTP_PROXY=") {
		t.Fatalf("proxy env was removed: %s", env)
	}
}

func TestQuoteSystemEnvValueQuotesShellOperators(t *testing.T) {
	quoted := quoteSystemEnvValue(`http://user:p&ss@proxy.example:8080`)
	if quoted != `'http://user:p&ss@proxy.example:8080'` {
		t.Fatalf("proxy with & = %s", quoted)
	}
	if got := quoteSystemEnvValue("plain"); got != "plain" {
		t.Fatalf("plain value = %q", got)
	}
}

func TestQuoteSystemEnvValueRoundTripsThroughParseSystemEnv(t *testing.T) {
	cases := []struct {
		key   string
		value string
	}{
		{"HTTP_PROXY", `http://user:p$ss@proxy.example:8080`},
		{"HTTP_PROXY", `http://user:p&ss@proxy.example:8080`},
		{"ANDROID_SERIAL", `say "hi"`},
		{"ANDROID_SERIAL", `path\with\slash`},
		{"ANDROID_SERIAL", `has'quote`},
		{"ANDROID_SERIAL", "测试设备"},
	}
	for _, tc := range cases {
		line := tc.key + "=" + quoteSystemEnvValue(tc.value) + "\n"
		assignments, err := parseSystemEnv(line)
		if err != nil {
			t.Fatalf("parse %s=%q rendered as %s: %v", tc.key, tc.value, line, err)
		}
		if len(assignments) != 1 || assignments[0].Key != tc.key || assignments[0].Value != tc.value {
			t.Fatalf("round-trip %s=%q via %s => %#v", tc.key, tc.value, strings.TrimSpace(line), assignments)
		}
	}
}

type resetRequestReader func([]byte) (int, error)

func (read resetRequestReader) Read(p []byte) (int, error) { return read(p) }

func TestConfigResetDoesNotWriteWhenBackupStartsAfterDispatch(t *testing.T) {
	options := testOptions(t)
	files := map[string]string{
		options.AgentConfigPath: "[basic_settings.device]\ndevice_type = \"Android\"\n",
		options.SystemEnvPath:   "OPENAI_API_KEY=synthetic\n",
	}
	for path, content := range files {
		if err := os.WriteFile(path, []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
	}
	server, err := NewServer(options)
	if err != nil {
		t.Fatal(err)
	}
	// Join the storage poller before TempDir removes its state directory.
	t.Cleanup(func() {
		if err := server.Shutdown(context.Background()); err != nil {
			t.Error(err)
		}
	})

	body := strings.NewReader(`{"confirm":"reset-config"}`)
	var backupLease *maintenanceLease
	request := httptest.NewRequest(http.MethodPost, "/api/config/reset", resetRequestReader(func(p []byte) (int, error) {
		// API dispatch has already checked maintenance when the body is read.
		if backupLease == nil {
			lease, err := server.maintenance.begin("backup", "test-backup", true)
			if err != nil {
				t.Fatal(err)
			}
			backupLease = lease
			t.Cleanup(lease.Release)
		}
		return body.Read(p)
	}))
	response := httptest.NewRecorder()
	server.APIHandler().ServeHTTP(response, request)
	if response.Code != http.StatusLocked {
		t.Fatalf("status=%d body=%s", response.Code, response.Body.String())
	}
	for path, before := range files {
		after, err := os.ReadFile(path)
		if err != nil || string(after) != before {
			t.Fatalf("reset changed %s during backup: %v", path, err)
		}
	}
}

func TestConfigResetRequiresConfirmToken(t *testing.T) {
	server, err := NewServer(testOptions(t))
	if err != nil {
		t.Fatal(err)
	}
	resp := httptest.NewRecorder()
	server.APIHandler().ServeHTTP(resp, httptest.NewRequest(http.MethodPost, "/api/config/reset", strings.NewReader(`{}`)))
	if resp.Code != http.StatusBadRequest {
		t.Fatalf("status=%d body=%s", resp.Code, resp.Body.String())
	}
}

func TestConfigResetRejectsCrossOriginBrowserRequests(t *testing.T) {
	var calls atomic.Int64
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		writeJSON(w, http.StatusOK, map[string]any{"status": "ok"})
	}))
	defer upstream.Close()
	options := testOptions(t)
	options.AgentHTTPBaseURL = upstream.URL
	server, err := NewServer(options)
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPost, "http://device.local/api/config/reset", strings.NewReader(`{"confirm":"reset-config"}`))
	req.Header.Set("Origin", "https://attacker.example")
	req.Header.Set("Content-Type", "application/json")
	resp := httptest.NewRecorder()
	server.APIHandler().ServeHTTP(resp, req)
	if resp.Code != http.StatusForbidden {
		t.Fatalf("status=%d body=%s", resp.Code, resp.Body.String())
	}
	if calls.Load() != 0 {
		t.Fatalf("handoff-reset calls = %d, want 0", calls.Load())
	}
}
