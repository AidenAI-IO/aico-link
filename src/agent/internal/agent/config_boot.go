package agent

import (
	"encoding/json"
	"fmt"
	"os"
)

// bootBLEConfig keeps reboot-only settings tied to a device boot, not an Agent
// process. It contains no credentials and is stored separately from agent.toml.
type bootBLEConfig struct {
	BootID         string `json:"boot_id"`
	DeviceType     string `json:"device_type"`
	KeyboardLayout string `json:"keyboard_layout"`
}

// ConfigForBLEBoot keeps the runtime consistent with the bound Bluetooth descriptor
// across Agent restarts. A new boot accepts the newly configured keyboard layout.
func ConfigForBLEBoot(cfg Config, statePath, bootID, pointerMode string) (Config, error) {
	if bootID == "" || (pointerMode != "absolute" && pointerMode != "touchscreen" && pointerMode != "touchpad") {
		return Config{}, fmt.Errorf("invalid Bluetooth boot identity")
	}
	state := bootBLEConfig{}
	data, err := os.ReadFile(statePath)
	if err == nil {
		if err := json.Unmarshal(data, &state); err != nil {
			return Config{}, fmt.Errorf("read Bluetooth boot settings: %w", err)
		}
	} else if !os.IsNotExist(err) {
		return Config{}, err
	}
	if state.BootID != bootID {
		state = bootBLEConfig{BootID: bootID, DeviceType: cfg.DeviceTypeOrDefault(), KeyboardLayout: cfg.HID.KeyboardLayoutOrDefault()}
	}
	// The descriptor is authoritative even on the first Agent start after an
	// installation, when the config may already differ from the running BLE service.
	// The pointer mode follows the device type, so an iOS config on a BLE service
	// still bound as the absolute mouse runs as macOS: that drives the bound
	// descriptor correctly, and InitializeConfigApplication reports the
	// pending reboot that brings up the touchpad.
	if (DeviceConfig{DeviceType: state.DeviceType}).PointerModeOrDefault() != pointerMode {
		switch pointerMode {
		case "touchscreen":
			state.DeviceType = "Android"
		case "absolute":
			state.DeviceType = "macOS"
		default:
			state.DeviceType = "iOS"
		}
	}
	encoded, err := json.Marshal(state)
	if err != nil {
		return Config{}, err
	}
	if err := writeFileAtomic(statePath, encoded, 0600); err != nil {
		return Config{}, fmt.Errorf("write Bluetooth boot settings: %w", err)
	}
	if cfg.PointerModeOrDefault() != pointerMode {
		cfg.Device.DeviceType = state.DeviceType
	}
	cfg.HID.PointerMode = pointerMode
	cfg.HID.KeyboardLayout = state.KeyboardLayout
	return cfg, nil
}
