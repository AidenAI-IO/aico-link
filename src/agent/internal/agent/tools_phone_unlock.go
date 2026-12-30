package agent

import (
	"context"
	"encoding/json"
	"strings"

	"aico-agent/internal/agenttask"
)

const toolRequestPhoneUnlock = "request_phone_unlock"

func phoneUnlockRequestsAllowed(cfg Config) bool {
	platform := cfg.DevicePlatformOrDefault()
	return cfg.Device.AllowUnlockRequests && (platform == "ios" || platform == "android")
}

type requestPhoneUnlockTool struct{ runtime *Runtime }

func (requestPhoneUnlockTool) Name() string { return toolRequestPhoneUnlock }
func (requestPhoneUnlockTool) Description() string {
	return `Only when a visible phone lock screen blocks the task, end this run and ask the user to unlock the phone on-device. Never ask for a passcode. On continuation check the screen again.`
}
func (requestPhoneUnlockTool) ArgsSchema() map[string]any { return objectArgsSchema(map[string]any{}) }

func (t requestPhoneUnlockTool) Call(ctx context.Context, input string) (string, error) {
	var args map[string]json.RawMessage
	if json.Unmarshal([]byte(input), &args) != nil || args == nil || len(args) != 0 {
		return toolErrorResultString(ctx, CodeInvalidArguments, "Phone unlock requests take no arguments."), nil
	}
	cfg := t.runtime.ConfigSnapshot()
	if !phoneUnlockRequestsAllowed(cfg) {
		return toolErrorResultString(ctx, CodePermissionDenied, "Phone unlock requests are disabled for this device."), nil
	}
	if reason := t.runtime.PhoneBridge().phoneUnlockBlocker(cfg.DevicePlatformOrDefault()); reason != "" {
		return toolErrorResultString(ctx, CodeModuleUnavailable, reason), nil
	}
	instruction := "Please unlock your phone, then tell Aico to continue."
	if strings.HasPrefix(cfg.LocaleOrDefault(), "zh") {
		instruction = "请在手机上解锁，然后告诉 Aico 继续。"
	}
	// Use the same validated finish payload and final steer check as other handoffs.
	payload, err := json.Marshal(map[string]string{
		"status": "waiting_for_user", "outcome": finishOutcomeTakeover,
		"type": string(agenttask.TakeoverUserAction), "reason": "authentication",
		"instruction": instruction, "result": instruction,
	})
	return string(payload), err
}

func (pb *PhoneBridge) phoneUnlockBlocker(platform string) string {
	if pb == nil || pb.proxyMode {
		return "Local phone connection unavailable."
	}
	// A cached connection survives unknown reads. Require a fresh positive read here.
	if !pb.refreshHIDConnectionWithForce(true) {
		return "USB connection state unknown."
	}
	pb.mu.Lock()
	defer pb.mu.Unlock()
	if !pb.hidConnected {
		return "No USB host connected."
	}
	if pb.hidConnectionPhone == "" || !strings.EqualFold(pb.platform, platform) {
		return "No matching phone identified on this USB connection."
	}
	return ""
}
