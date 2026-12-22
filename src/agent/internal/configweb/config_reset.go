package configweb

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strings"

	"aico-agent/internal/agent"
	"github.com/BurntSushi/toml"
)

const configResetConfirmToken = "reset-config"

// handleConfigReset restores Agent configuration to an unset/setup state for
// the next companion-app onboarding pass, clears memory/task history and
// schedules via the Agent, strips credential environment variables, and
// restarts the Agent. Wi-Fi, the device password, OTA identity, and MCP access
// tokens are kept.
//
// Order matters for handoff safety: persist the unset config and strip
// credential env first, then clear user data, then always restart so an
// in-memory credential cannot outlive a successful disk reset.
func (s *Server) handleConfigReset(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if !isSameOriginBrowserRequest(r) {
		http.Error(w, "Forbidden", http.StatusForbidden)
		return
	}

	var request struct {
		Confirm string `json:"confirm"`
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, 4096))
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, "reset request could not be read")
		return
	}
	if len(bytes.TrimSpace(body)) > 0 {
		if err := json.Unmarshal(body, &request); err != nil {
			writeJSONError(w, http.StatusBadRequest, "invalid reset request")
			return
		}
	}
	if request.Confirm == "factory-reset" {
		s.handleFactoryReset(w, r)
		return
	}
	if request.Confirm != configResetConfirmToken {
		writeJSONError(w, http.StatusBadRequest, `confirm must be "`+configResetConfirmToken+`"`)
		return
	}

	lease, err := s.maintenance.begin("config-reset", "config-reset", false)
	if err != nil {
		s.writeMaintenanceLocked(w)
		return
	}
	defer lease.Release()
	s.configSaveMu.Lock()
	defer s.configSaveMu.Unlock()

	target, mode, err := resolveAgentConfigTarget(s.options.AgentConfigPath)
	if err != nil {
		writeJSONError(w, http.StatusServiceUnavailable, "agent configuration path is unavailable")
		return
	}
	currentData, currentReadErr := readFileLimited(target, maxAgentConfigSize)
	if currentReadErr != nil && !os.IsNotExist(currentReadErr) {
		writeJSONError(w, http.StatusServiceUnavailable, "agent configuration is unavailable")
		return
	}
	current, currentErr := agent.LoadResolvedConfig(target)
	resetData, err := buildHandoffResetAgentTOML(currentData)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "configuration reset could not be built: "+err.Error())
		return
	}
	candidate, err := validateAgentConfigBackup(filepath.Dir(target), resetData, mode)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "configuration reset is invalid: "+err.Error())
		return
	}
	if err := atomicWriteFile(target, resetData, mode); err != nil {
		writeJSONError(w, http.StatusServiceUnavailable, "configuration reset could not be saved")
		return
	}
	if directory, openErr := os.Open(filepath.Dir(target)); openErr == nil {
		_ = directory.Sync()
		_ = directory.Close()
	}

	// After agent.toml is on disk, always finish with clear + restart so an
	// in-memory credential cannot outlive a successful config write — even when
	// stripping the system env file fails.
	credentialEnvCleared, stripErr := s.stripCredentialSystemEnv()

	revision := agent.ConfigRevision(resetData)
	s.configMu.Lock()
	s.configSavePending = true
	if currentErr != nil || current.FrameService != candidate.FrameService {
		s.frameApplyPending = true
	}
	if currentErr != nil || !reflect.DeepEqual(current.Storage, candidate.Storage) {
		s.storageApplyPending = true
	}
	s.configMu.Unlock()
	defer s.finishConfigSave()

	applyErr := s.applyConfigServices()
	// A disconnected client cannot undo the config write. Finish the
	// bounded Agent cleanup even if the response can no longer be sent.
	clearedOK := s.proxyAgentReset(w, r.WithContext(context.WithoutCancel(r.Context())), "/api/handoff-reset", "config reset")
	// Cleanup has finished. Drop the lease so the restart can run immediately
	// if maintenance is idle.
	lease.Release()
	restartErr := s.scheduleAgentRestart()
	if !clearedOK {
		// proxyAgentReset already wrote the failure response.
		return
	}
	if stripErr != nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{
			"ok":                      false,
			"persisted":               true,
			"applied":                 applyErr == nil,
			"agent_restart_scheduled": restartErr == nil,
			"error":                   "configuration was reset, but credential environment could not be cleared: " + stripErr.Error(),
			"credential_env_cleared":  false,
			"revision":                revision,
		})
		return
	}
	if applyErr != nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{
			"ok":                      false,
			"persisted":               true,
			"applied":                 false,
			"agent_restart_scheduled": restartErr == nil,
			"error":                   applyErr.Error(),
			"credential_env_cleared":  credentialEnvCleared,
			"revision":                revision,
		})
		return
	}
	if restartErr != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{
			"ok":                      false,
			"persisted":               true,
			"applied":                 true,
			"agent_restart_scheduled": false,
			"error":                   "configuration was reset, but Agent restart failed: " + restartErr.Error(),
			"credential_env_cleared":  credentialEnvCleared,
			"revision":                revision,
		})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":                      true,
		"agent_restart_scheduled": true,
		"credential_env_cleared":  credentialEnvCleared,
		"cleared": []string{
			"config", "memory", "episodes", "routines",
			"mcp-servers", "quick_actions", "android_search_entries",
			"skills", "skill-state", "skill-utg", "phone_screen",
			"phone-bridge", "proactive_feed",
		},
		"kept": []string{"wifi", "admin_password", "ota", "identity", "mcp_tokens", "tls", "usb_boot"},
	})
}

// buildHandoffResetAgentTOML keeps device/storage/frame/OTA tables from the
// current grouped document and drops everything else so runtime defaults and
// companion-app setup run again without changing USB identity.
func buildHandoffResetAgentTOML(current []byte) ([]byte, error) {
	reset := map[string]any{}
	if len(bytes.TrimSpace(current)) > 0 {
		var grouped map[string]any
		if _, err := toml.Decode(string(current), &grouped); err != nil {
			return nil, fmt.Errorf("decode current config: %w", err)
		}
		if err := agentValidateGroupedRoots(grouped); err != nil {
			return nil, err
		}
		copyGroupedPath(reset, grouped, "basic_settings", "device")
		copyGroupedPath(reset, grouped, "storage_settings")
		copyGroupedPath(reset, grouped, "advanced_settings", "hardware", "frame_service")
		copyGroupedPath(reset, grouped, "advanced_settings", "runtime", "ota")
	}
	if len(reset) == 0 {
		// validateCanonicalConfigBackup rejects an empty document; keep a
		// minimal grouped table so LoadResolvedConfig can apply defaults.
		reset["basic_settings"] = map[string]any{"device": map[string]any{}}
	}
	var buf bytes.Buffer
	buf.WriteString("# Reset for companion-app setup. Device identity tables are preserved when present.\n")
	if err := toml.NewEncoder(&buf).Encode(reset); err != nil {
		return nil, fmt.Errorf("encode reset config: %w", err)
	}
	return buf.Bytes(), nil
}

func agentValidateGroupedRoots(grouped map[string]any) error {
	// Mirror agent.validateGroupedConfigRoot without exporting it: only the
	// product grouped roots may appear in a persisted agent.toml.
	allowed := map[string]struct{}{
		"basic_settings": {}, "conversation_settings": {}, "model_settings": {},
		"voice_settings": {}, "memory_settings": {}, "storage_settings": {},
		"advanced_settings": {}, "about": {},
	}
	for key := range grouped {
		if _, ok := allowed[key]; !ok {
			return fmt.Errorf("unsupported top-level TOML key %q", key)
		}
	}
	return nil
}

func copyGroupedPath(dst, src map[string]any, path ...string) {
	if len(path) == 0 {
		return
	}
	cur := src
	for _, key := range path {
		next, ok := cur[key].(map[string]any)
		if !ok {
			return
		}
		cur = next
	}
	write := dst
	for i, key := range path {
		if i == len(path)-1 {
			write[key] = cur
			return
		}
		next, ok := write[key].(map[string]any)
		if !ok {
			next = map[string]any{}
			write[key] = next
		}
		write = next
	}
}

func (s *Server) stripCredentialSystemEnv() (bool, error) {
	path := strings.TrimSpace(s.options.SystemEnvPath)
	if path == "" {
		return false, nil
	}
	// Match handleSystemEnv: configSaveMu is already held by the caller; take
	// systemEnvMu second so a concurrent env save cannot be overwritten by a
	// stale reset snapshot.
	s.systemEnvMu.Lock()
	defer s.systemEnvMu.Unlock()
	data, err := readFileLimited(path, maxSystemEnvSize)
	if err != nil {
		if os.IsNotExist(err) {
			return false, nil
		}
		return false, err
	}
	assignments, err := parseSystemEnv(string(data))
	if err != nil {
		return false, err
	}
	kept := make([]EnvAssignment, 0, len(assignments))
	cleared := false
	for _, assignment := range assignments {
		if isCredentialSystemEnvKey(assignment.Key) {
			cleared = true
			continue
		}
		kept = append(kept, assignment)
	}
	if !cleared {
		return false, nil
	}
	var rendered strings.Builder
	for _, assignment := range kept {
		rendered.WriteString(assignment.Key)
		rendered.WriteByte('=')
		rendered.WriteString(quoteSystemEnvValue(assignment.Value))
		rendered.WriteByte('\n')
	}
	if err := atomicWriteFile(path, []byte(rendered.String()), 0o600); err != nil {
		return false, err
	}
	return true, nil
}

func isCredentialSystemEnvKey(key string) bool {
	switch key {
	case "http_proxy", "HTTP_PROXY", "https_proxy", "HTTPS_PROXY",
		"all_proxy", "ALL_PROXY", "no_proxy", "NO_PROXY",
		"ANTHROPIC_BASE_URL", "ANDROID_SERIAL", "AICO_ADB_SERIAL",
		"AICO_POINTER_MODE", "AICO_WIFI_PROXY_ENABLED":
		return false
	}
	return strings.HasSuffix(key, "_KEY") ||
		strings.HasSuffix(key, "_TOKEN") ||
		strings.HasSuffix(key, "_SECRET")
}

func quoteSystemEnvValue(value string) string {
	if value == "" {
		return `""`
	}
	needsQuote := strings.IndexFunc(value, func(r rune) bool {
		switch r {
		case ' ', '\t', '"', '\'', '#', '$', '`', '\\',
			'&', ';', '|', '<', '>', '(', ')':
			return true
		default:
			return r >= 0x80
		}
	}) >= 0
	if !needsQuote {
		return value
	}
	// parseSystemEnv copies single-quoted content verbatim and rejects
	// backslash/$/backtick inside double quotes, so prefer single quotes when
	// the value has no apostrophe.
	if !strings.ContainsRune(value, '\'') {
		return "'" + value + "'"
	}
	var b strings.Builder
	b.WriteByte('"')
	for _, r := range value {
		switch r {
		case '\\', '"':
			b.WriteByte('\\')
			b.WriteRune(r)
		default:
			b.WriteRune(r)
		}
	}
	b.WriteByte('"')
	return b.String()
}
