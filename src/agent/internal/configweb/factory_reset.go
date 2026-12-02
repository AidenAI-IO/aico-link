package configweb

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"syscall"
	"time"

	"aico-agent/internal/lanaccess"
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
	// Serialize with the portal's hybrid update queue. Use its nonblocking
	// lock because a running worker may already be waiting for maintenance.
	otaLock, err := s.acquireOTALock()
	if err != nil {
		if errors.Is(err, syscall.EWOULDBLOCK) || errors.Is(err, syscall.EAGAIN) {
			writeJSONError(w, http.StatusConflict, "finish OTA update before factory reset")
		} else {
			writeJSONError(w, http.StatusServiceUnavailable, "OTA update lock is unavailable")
		}
		return
	}
	defer otaLock.Close()
	if _, err := os.Stat(s.options.HybridUpdateMarkerPath); err == nil {
		writeJSONError(w, http.StatusConflict, "finish OTA update before factory reset")
		return
	} else if !os.IsNotExist(err) {
		writeJSONError(w, http.StatusServiceUnavailable, "OTA update status is unavailable")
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

type factoryResetCompletion struct {
	Generation string   `json:"generation"`
	Warnings   []string `json:"warnings,omitempty"`
}

type factoryResetStatus struct {
	BoardID       string `json:"board_id"`
	SetupRequired bool   `json:"setup_required"`
	factoryResetCompletion
}

// The identifier is scoped to this API and contains no raw serial number.
// Generation is empty on boards that have not completed a reset.
func (s *Server) handleFactoryResetStatus(w http.ResponseWriter, r *http.Request) {
	if s.options.LocalAgent || s.options.ContainerAgent {
		writeJSONError(w, http.StatusNotFound, "factory reset is available on boards only")
		return
	}
	if !lanaccess.IsUSB(r) && !s.lanAccessRequestFromUSB(r) {
		writeJSONError(w, http.StatusForbidden, "USB connection required")
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	if s.blockWorkDuringFactoryReset(w) {
		return
	}
	id := "hardware:" + s.readHardwareID()
	if id == "hardware:" {
		id = "machine:" + s.readMachineID()
		if id == "machine:" {
			writeJSONError(w, http.StatusServiceUnavailable, "board identity unavailable")
			return
		}
	}
	sum := sha256.Sum256([]byte("aico-factory-reset:" + id))
	completion, err := s.readFactoryResetCompletion()
	if err != nil {
		writeJSONError(w, http.StatusServiceUnavailable, "factory reset status unavailable")
		return
	}
	status := factoryResetStatus{
		BoardID: hex.EncodeToString(sum[:]), factoryResetCompletion: completion,
	}
	if completion.Generation != "" {
		cfg, err := readFileLimited(s.options.AgentConfigPath, maxAgentConfigSize)
		status.SetupRequired = err == nil && bytes.Equal(bytes.TrimSpace(cfg), []byte("[basic_settings.device]"))
	}
	writeJSON(w, http.StatusOK, status)
}

func (s *Server) readFactoryResetCompletion() (factoryResetCompletion, error) {
	var completion factoryResetCompletion
	data, err := readFileLimited(filepath.Join(s.options.BackupUserdataRoot, "system", "factory-reset-completed"), 4096)
	if os.IsNotExist(err) {
		return completion, nil
	}
	if err != nil {
		return completion, err
	}
	if err := json.Unmarshal(data, &completion); err != nil {
		return completion, err
	}
	generation, err := hex.DecodeString(completion.Generation)
	if err != nil || len(generation) != 16 {
		return completion, errors.New("invalid factory reset generation")
	}
	return completion, nil
}
