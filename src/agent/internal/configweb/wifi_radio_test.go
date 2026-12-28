package configweb

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// radioServer stands in for a board whose interface state is a file that the
// fake `ip` writes and the fake `wpa_cli` reports.
func radioServer(t *testing.T, ip string) *Server {
	t.Helper()
	options := testOptions(t)
	options.WiFiBackend = "systemd-networkd"
	bin := t.TempDir()
	state := filepath.Join(bin, "state")
	if err := os.WriteFile(state, []byte("COMPLETED"), 0o600); err != nil {
		t.Fatal(err)
	}
	for name, script := range map[string]string{
		"ip":      strings.ReplaceAll(ip, "STATE", state),
		"wpa_cli": "echo \"wpa_state=$(/bin/cat '" + state + "')\"\necho ssid=Office\n",
	} {
		if err := os.WriteFile(filepath.Join(bin, name), []byte("#!/bin/sh\n"+script), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", bin)
	server, err := NewServer(options)
	if err != nil {
		t.Fatal(err)
	}
	return server
}

func putRadio(server *Server, body string) (int, map[string]any) {
	response := httptest.NewRecorder()
	request := httptest.NewRequest(http.MethodPut, "/api/network/wifi/radio", strings.NewReader(body))
	request.Header.Set("Content-Type", "application/json")
	server.APIHandler().ServeHTTP(response, request)
	var payload map[string]any
	_ = json.Unmarshal(response.Body.Bytes(), &payload)
	return response.Code, payload
}

func TestWiFiRadioTurnsOffAndOn(t *testing.T) {
	server := radioServer(t, `[ "$1 $2 $3 $4" = "link set dev wlan0" ] || exit 2
case "$5" in down) echo INTERFACE_DISABLED > 'STATE' ;; up) echo SCANNING > 'STATE' ;; esac
`)
	for _, enabled := range []bool{false, true} {
		body, _ := json.Marshal(map[string]bool{"enabled": enabled})
		code, payload := putRadio(server, string(body))
		status, _ := payload["wifi_status"].(map[string]any)
		if code != http.StatusOK || status["enabled"] != enabled || status["connected"] != false {
			t.Fatalf("enabled=%t: code=%d payload=%v", enabled, code, payload)
		}
		if live := server.queryWiFiStatus(); live["enabled"] != enabled {
			t.Fatalf("enabled=%t: live status=%v", enabled, live)
		}
	}
}

func TestWiFiRadioReportsFailures(t *testing.T) {
	server := radioServer(t, "echo 'Operation not possible due to RF-kill'\nexit 2\n")
	if code, _ := putRadio(server, `{}`); code != http.StatusBadRequest {
		t.Fatalf("missing enabled: code=%d", code)
	}
	code, payload := putRadio(server, `{"enabled":true}`)
	if message, _ := payload["error"].(string); code != http.StatusInternalServerError || !strings.Contains(message, "RF-kill") {
		t.Fatalf("failed command: code=%d payload=%v", code, payload)
	}
	server.wifiOpMu.Lock()
	defer server.wifiOpMu.Unlock()
	if code, _ := putRadio(server, `{"enabled":false}`); code != http.StatusConflict {
		t.Fatalf("busy: code=%d", code)
	}
}
