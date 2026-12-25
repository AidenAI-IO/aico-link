package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"aico-agent/internal/agent/agentpath"
	"aico-agent/internal/routines"
)

// ClearHandoffData clears conversation/memory, schedules/routines, and the
// Agent-owned sidecar files that should not survive a Config Web configuration
// reset between users. Device identity, Wi-Fi, admin password, TLS, and
// extraction.yaml are intentionally left alone.
//
// Routines are cleared before memory so a schedule that becomes due during the
// reset cannot acquire the run gate and write a fresh episode after memory has
// already been removed.
func (r *Runtime) ClearHandoffData(ctx context.Context) error {
	if r == nil {
		return fmt.Errorf("runtime is not configured")
	}
	if err := r.ClearRoutines(ctx); err != nil {
		return err
	}
	if err := r.ClearAllMemory(ctx); err != nil {
		return err
	}
	return r.clearHandoffSidecars()
}

// ClearRoutines cancels every schedule/routine and releases the MCU timer.
// A runtime without a routines manager and without a persisted state file is a
// no-op (tests and hosts that never started hardware consumers). When the
// manager failed to start but state.json still exists, the previous user's
// schedules are cleared on disk so a successful handoff reset cannot leave them
// visible after restart.
func (r *Runtime) ClearRoutines(ctx context.Context) error {
	if r == nil {
		return nil
	}
	if r.routines != nil {
		return r.routines.Clear(ctx)
	}
	return r.clearPersistedRoutinesState()
}

func (r *Runtime) clearPersistedRoutinesState() error {
	cfg := r.ConfigSnapshot()
	if strings.TrimSpace(cfg.ConfigDir) == "" {
		return nil
	}
	path := filepath.Join(cfg.ConfigDir, "routines", "state.json")
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return fmt.Errorf("read routines state for handoff clear: %w", err)
	}
	var state routines.State
	if err := json.Unmarshal(data, &state); err != nil {
		// Unreadable state still carries previous-user schedules. Replace it
		// with an empty list without claiming timer ownership: ownership is
		// unknown, and inventing OwnsTimer:true could cancel an independently
		// programmed MCU countdown on the next start.
		return writeHandoffClearedRoutinesState(path, routines.State{Version: 1})
	}
	version := state.Version
	if version == 0 {
		version = 1
	}
	// Empty the schedule list but keep timer ownership/due so a later
	// StartRoutines reconcile can cancel an armed MCU countdown. Keep the
	// event cursor when the file was still parseable.
	return writeHandoffClearedRoutinesState(path, routines.State{
		Version:    version,
		Routines:   nil,
		Generation: state.Generation,
		Cursor:     state.Cursor,
		OwnsTimer:  state.OwnsTimer,
		TimerDue:   state.TimerDue,
	})
}

func writeHandoffClearedRoutinesState(path string, cleared routines.State) error {
	encoded, err := json.MarshalIndent(cleared, "", "  ")
	if err != nil {
		return err
	}
	encoded = append(encoded, '\n')
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return fmt.Errorf("persist cleared routines state: %w", err)
	}
	// Mirror routines.Manager.commit: write a complete temp file, then rename.
	temporary, err := os.CreateTemp(filepath.Dir(path), ".routines-*")
	if err != nil {
		return fmt.Errorf("persist cleared routines state: %w", err)
	}
	temporaryPath := temporary.Name()
	defer os.Remove(temporaryPath)
	if err := temporary.Chmod(0o600); err != nil {
		_ = temporary.Close()
		return fmt.Errorf("persist cleared routines state: %w", err)
	}
	var writeErr error
	if _, writeErr = temporary.Write(encoded); writeErr == nil {
		writeErr = temporary.Sync()
	}
	writeErr = errors.Join(writeErr, temporary.Close())
	if writeErr != nil {
		return fmt.Errorf("persist cleared routines state: %w", writeErr)
	}
	if err := os.Rename(temporaryPath, path); err != nil {
		return fmt.Errorf("persist cleared routines state: %w", err)
	}
	return nil
}

func (r *Runtime) clearHandoffSidecars() error {
	cfg := r.ConfigSnapshot()
	if strings.TrimSpace(cfg.ConfigDir) == "" {
		return nil
	}
	// The phone bridge may be saving the previous phone's report; the
	// reset removes its directory while no write can run.
	if err := r.phoneBridge.ResetCompanionFacts(filepath.Join(cfg.ConfigDir, "phone-bridge")); err != nil {
		return err
	}
	for _, path := range []string{
		agentpath.RealtimeEventQueueFile(cfg.ConfigDir),
		filepath.Join(cfg.ConfigDir, "mcp-servers.json"),
		filepath.Join(cfg.ConfigDir, QuickActionsFileName),
		filepath.Join(cfg.ConfigDir, androidSearchEntriesFileName),
		filepath.Join(cfg.ConfigDir, phoneScreenCacheFileName),
		filepath.Join(cfg.ConfigDir, "memory", "skill-utg"),
		filepath.Join(cfg.ConfigDir, "skills"),
		filepath.Join(cfg.ConfigDir, "skill-state"),
	} {
		if err := os.RemoveAll(path); err != nil {
			return fmt.Errorf("remove handoff path %q: %w", path, err)
		}
	}
	return nil
}
