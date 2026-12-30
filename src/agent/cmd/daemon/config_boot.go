package main

import (
	"context"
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
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	status, err := ble.RequestStatus(ctx, socket)
	if err != nil || status.HIDPointerMode == "" {
		return cfg, nil
	}
	mode := status.HIDPointerMode
	bootID, err := os.ReadFile("/proc/sys/kernel/random/boot_id")
	if err != nil {
		return cfg, err
	}
	return agent.ConfigForBLEBoot(cfg, filepath.Join(cfg.ConfigDir, "cache", "ble-boot.json"), strings.TrimSpace(string(bootID)), mode)
}
