package configweb

import (
	"context"
	"net/http"
	"strings"
	"time"
)

// wifiInterfaceDisabled is the supplicant's state while the interface is down.
// The switch keeps no state of its own: aico-power and the Wi-Fi guard leave
// an interface in this state alone, and a reboot brings it back up.
const wifiInterfaceDisabled = "INTERFACE_DISABLED"

const wifiRadioSettleTimeout = 5 * time.Second

// handleWiFiRadio turns Wi-Fi off or on without touching the saved networks.
// Turning it on returns once the supplicant is running again; the association
// follows a few seconds later and shows up in the Wi-Fi status.
func (s *Server) handleWiFiRadio(w http.ResponseWriter, r *http.Request) {
	var request struct {
		Enabled *bool `json:"enabled"`
	}
	if !readJSONBody(w, r, &request) {
		return
	}
	if request.Enabled == nil {
		writeJSONError(w, http.StatusBadRequest, "enabled is required")
		return
	}
	if !s.wifiOpMu.TryLock() {
		writeJSONError(w, http.StatusConflict, "another Wi-Fi configuration operation is already running")
		return
	}
	defer s.wifiOpMu.Unlock()

	// A client on Wi-Fi loses this very connection; finish regardless.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), 2*wifiRadioSettleTimeout)
	defer cancel()
	direction := "down"
	if *request.Enabled {
		direction = "up"
	}
	name, args := "ip", []string{"link", "set", "dev", s.options.WiFiInterface, direction}
	if s.options.WiFiBackend != "systemd-networkd" {
		name, args = "ifconfig", []string{s.options.WiFiInterface, direction}
	}
	result := runCommandContext(ctx, wifiRadioSettleTimeout, nil, nil, name, args...)
	if result.ExitCode != 0 {
		message := "failed to turn Wi-Fi " + map[bool]string{true: "on", false: "off"}[*request.Enabled]
		if detail := strings.TrimSpace(string(result.Output)); detail != "" {
			message += ": " + detail
		}
		writeJSONError(w, http.StatusInternalServerError, message)
		return
	}
	for deadline := time.Now().Add(wifiRadioSettleTimeout); ; {
		status, _ := s.observeWiFiStatusContext(ctx, time.Second, 250*time.Millisecond)
		if enabled, known := status["enabled"].(bool); known && enabled == *request.Enabled {
			writeJSON(w, http.StatusOK, map[string]any{"ok": true, "wifi_status": status})
			return
		}
		if time.Now().After(deadline) || !waitContext(ctx, 100*time.Millisecond) {
			writeJSONError(w, http.StatusInternalServerError, "Wi-Fi did not change state in time")
			return
		}
	}
}
