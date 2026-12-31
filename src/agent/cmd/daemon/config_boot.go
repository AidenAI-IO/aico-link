package main

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"aico-agent/internal/agent"
	"aico-agent/internal/ble"
)

func configForRunningBLE(cfg agent.Config) (agent.Config, error) {
	if cfg.EnvironmentBridge.Enabled || cfg.DeviceTypeOverride != "" || cfg.HID.InputBackendADB() {
		return cfg, nil
	}
	socket := os.Getenv("AICO_BLE_SERVICE_SOCKET")
	if socket == "" {
		return cfg, nil
	}
	// The BLE service can still be binding its socket at boot. Never
	// substitute the next boot's persisted layout for the active descriptor.
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	var mode string
	for {
		status, err := ble.RequestStatus(ctx, socket)
		if err == nil && status.HIDPointerMode != "" {
			mode = status.HIDPointerMode
			break
		}
		select {
		case <-ctx.Done():
			if err != nil {
				return cfg, fmt.Errorf("read BLE descriptor: %w", err)
			}
			return cfg, fmt.Errorf("BLE service did not report a pointer mode")
		case <-time.After(200 * time.Millisecond):
		}
	}
	bootID, err := os.ReadFile("/proc/sys/kernel/random/boot_id")
	if err != nil {
		return cfg, err
	}
	return agent.ConfigForBLEBoot(cfg, filepath.Join(cfg.ConfigDir, "cache", "ble-boot.json"), strings.TrimSpace(string(bootID)), mode)
}
