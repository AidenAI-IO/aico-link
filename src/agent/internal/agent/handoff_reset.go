package agent

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// ClearHandoffData clears conversation/memory, schedules/routines, and the
// Agent-owned sidecar files that should not survive a Config Web configuration
// reset between users. Device identity, Wi-Fi, admin password, TLS, and
// extraction.yaml are intentionally left alone.
func (r *Runtime) ClearHandoffData(ctx context.Context) error {
	if r == nil {
		return fmt.Errorf("runtime is not configured")
	}
	if err := r.ClearAllMemory(ctx); err != nil {
		return err
	}
	if err := r.ClearRoutines(ctx); err != nil {
		return err
	}
	return r.clearHandoffSidecars()
}

// ClearRoutines cancels every schedule/routine and releases the MCU timer.
// A runtime without a routines manager is a no-op (tests and hosts that never
// started hardware consumers).
func (r *Runtime) ClearRoutines(ctx context.Context) error {
	if r == nil || r.routines == nil {
		return nil
	}
	return r.routines.Clear(ctx)
}

func (r *Runtime) clearHandoffSidecars() error {
	cfg := r.ConfigSnapshot()
	if strings.TrimSpace(cfg.ConfigDir) == "" {
		return nil
	}
	for _, path := range []string{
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
