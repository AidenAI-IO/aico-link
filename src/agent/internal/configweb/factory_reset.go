package configweb

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"time"

	"aico-agent/internal/agent"
)

func (s *Server) factoryResetMarkerPath() string {
	return filepath.Join(s.options.BackupUserdataRoot, "system", "factory-reset.pending")
}

func (s *Server) factoryResetPending() (bool, error) {
	if s.options.LocalAgent || s.options.ContainerAgent {
		return false, nil
	}
	_, err := os.Lstat(s.factoryResetMarkerPath())
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	return err == nil, err
}

func (s *Server) blockWorkDuringFactoryReset(w http.ResponseWriter) bool {
	pending, err := s.factoryResetPending()
	if err != nil {
		writeJSONError(w, http.StatusServiceUnavailable, "reset state is unavailable")
		return true
	}
	if pending {
		writeJSON(w, http.StatusLocked, map[string]any{"ok": false, "reset_pending": true, "error": "factory reset pending; restart the board"})
	}
	return pending
}

// Queue the destructive work for early boot: no live writer or disconnected
// browser can interrupt cleanup. The durable marker is removed only on success.
func (s *Server) handleFactoryReset(w http.ResponseWriter, r *http.Request) {
	if s.options.LocalAgent || s.options.ContainerAgent {
		writeJSONError(w, http.StatusBadRequest, "factory reset is available on boards only")
		return
	}
	lease, err := s.maintenance.begin("factory-reset", "factory-reset", false)
	if err != nil {
		s.writeMaintenanceLocked(w)
		return
	}
	release := true
	defer func() {
		if release {
			lease.Release()
		}
	}()
	s.configSaveMu.Lock()
	defer s.configSaveMu.Unlock()
	// The boot worker deliberately supports the production layout only.
	if s.options.AgentConfigPath != defaultAgentConfigPath {
		writeJSONError(w, http.StatusServiceUnavailable, "factory reset requires the board data layout")
		return
	}
	if s.options.BackupUserdataRoot != "/userdata" {
		writeJSONError(w, http.StatusServiceUnavailable, "factory reset requires the board data root")
		return
	}
	if _, err := os.Stat("/usr/lib/aico/aico-factory-reset"); err != nil {
		writeJSONError(w, http.StatusServiceUnavailable, "factory reset worker is not installed")
		return
	}
	cfg, err := agent.LoadResolvedConfig(s.options.AgentConfigPath)
	if err != nil || cfg.Storage.MountPointOrDefault() != "/mnt/sdcard" {
		writeJSONError(w, http.StatusServiceUnavailable, "restore the default SD mount before factory reset")
		return
	}
	// Reject already-pending OTA here. The boot worker checks again under the
	// updater's lock before cleanup, covering updates started after this read.
	if data, err := os.ReadFile(s.options.OTAStatePath); err == nil {
		var state struct {
			Phase string `json:"phase"`
		}
		if json.Unmarshal(data, &state) != nil || (state.Phase != "" && state.Phase != "idle" && state.Phase != "factory" && state.Phase != "committed" && state.Phase != "rolled-back") {
			writeJSONError(w, http.StatusConflict, "finish OTA recovery before factory reset")
			return
		}
	} else if !os.IsNotExist(err) {
		writeJSONError(w, http.StatusServiceUnavailable, "OTA state is unavailable")
		return
	}
	pending, err := s.factoryResetPending()
	if err != nil {
		writeJSONError(w, http.StatusServiceUnavailable, "reset state is unavailable")
		return
	}
	if pending {
		writeJSON(w, http.StatusConflict, map[string]any{"ok": false, "reset_pending": true, "error": "factory reset already queued; restart the board"})
		return
	}
	marker := s.factoryResetMarkerPath()
	if err := os.Remove(filepath.Join(filepath.Dir(marker), "factory-reset-sd")); err != nil && !os.IsNotExist(err) {
		writeJSONError(w, http.StatusServiceUnavailable, "could not initialize reset state")
		return
	}
	if err := atomicWriteFile(marker, []byte("1\n"), 0o600); err != nil {
		writeJSONError(w, http.StatusServiceUnavailable, "could not persist factory reset")
		return
	}
	release = false // A durable request must block further mutations even on error.
	lease.Update("reboot-pending")
	dir, err := os.Open(filepath.Dir(marker))
	if err == nil {
		err = dir.Sync()
		_ = dir.Close()
	}
	if err != nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"ok": false, "reset_pending": true, "error": "factory reset durability could not be confirmed; reboot to resume"})
		return
	}
	// Independent of the HTTP request lifetime. The service provides a brief
	// grace period for the accepted response and companion-app handoff.
	result := runCommandContext(context.Background(), 10*time.Second, nil, nil,
		s.options.SystemctlBinary, "start", "--no-block", "aico-factory-reset-reboot.service")
	if result.ExitCode != 0 {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{
			"ok": false, "reset_pending": true,
			"error": "factory reset is queued; restart the board to continue",
		})
		return
	}
	writeJSON(w, http.StatusAccepted, map[string]any{
		"ok": true, "reset_pending": true, "status": "accepted",
	})
}
