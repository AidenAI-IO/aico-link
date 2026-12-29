package configweb

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestRecoveryRebootUsesUSBLoaderAndRespectsUpdateLock(t *testing.T) {
	options := testOptions(t)
	root := t.TempDir()
	options.SystemctlBinary = filepath.Join(root, "systemctl")
	argsPath := filepath.Join(root, "args")
	t.Setenv("TEST_SYSTEMCTL_ARGS", argsPath)
	script := "#!/bin/sh\nprintf '%s\\n' \"$@\" >> \"$TEST_SYSTEMCTL_ARGS\"\n"
	if err := os.WriteFile(options.SystemctlBinary, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	server, err := NewServer(options)
	if err != nil {
		t.Fatal(err)
	}
	reboot := func(want int) {
		t.Helper()
		response := httptest.NewRecorder()
		server.APIHandler().ServeHTTP(response, httptest.NewRequest(http.MethodPost, "/api/device/reboot-recovery", nil))
		if response.Code != want {
			t.Fatalf("status=%d want=%d body=%s", response.Code, want, response.Body.String())
		}
	}
	lock, err := server.acquireOTALock()
	if err != nil {
		t.Fatal(err)
	}
	reboot(http.StatusConflict)
	lock.Close()
	server.options.SystemctlBinary = "/bin/false"
	reboot(http.StatusServiceUnavailable)
	server.options.SystemctlBinary = options.SystemctlBinary
	reboot(http.StatusAccepted)

	// Simulate a competing update that passed dispatch before the reboot.
	response := httptest.NewRecorder()
	server.handleOTAUpdate(response, httptest.NewRequest(http.MethodPost, "/api/ota/updates", nil))
	if response.Code != http.StatusLocked || server.otaUpdateRunning() {
		t.Fatalf("OTA after accepted reboot: status=%d body=%s", response.Code, response.Body.String())
	}
	args, err := os.ReadFile(argsPath)
	if err != nil || string(args) != "reboot\n--no-block\n--reboot-argument=loader\n" {
		t.Fatalf("systemctl args=%q err=%v", args, err)
	}
}

func TestHybridUpdateQueuesSystemdAndRejectsDuplicateAcrossRestart(t *testing.T) {
	options := testOptions(t)
	root := t.TempDir()
	options.SystemctlBinary = filepath.Join(root, "systemctl")
	t.Setenv("TEST_HYBRID_MARKER", options.HybridUpdateMarkerPath)
	t.Setenv("TEST_SYSTEMCTL_ARGS", filepath.Join(root, "args"))
	script := "#!/bin/sh\n[ -s \"$TEST_HYBRID_MARKER\" ] || exit 4\nprintf '%s\\n' \"$@\" > \"$TEST_SYSTEMCTL_ARGS\"\n"
	if err := os.WriteFile(options.SystemctlBinary, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	server, err := NewServer(options)
	if err != nil {
		t.Fatal(err)
	}
	response := httptest.NewRecorder()
	server.APIHandler().ServeHTTP(response, httptest.NewRequest(http.MethodPost, "/api/ota/updates", nil))
	if response.Code != http.StatusAccepted {
		t.Fatalf("status=%d body=%s", response.Code, response.Body.String())
	}
	args, err := os.ReadFile(filepath.Join(root, "args"))
	if err != nil || string(args) != "start\n--no-block\naico-hybrid-update.service\n" {
		t.Fatalf("systemctl args=%q err=%v", args, err)
	}
	server, err = NewServer(options)
	if err != nil {
		t.Fatal(err)
	}
	if !server.otaUpdateRunning() {
		t.Fatal("queued update disappeared after Config Web restart")
	}
	for _, path := range []string{"/api/ota/updates", "/api/device/reboot-recovery"} {
		response = httptest.NewRecorder()
		server.APIHandler().ServeHTTP(response, httptest.NewRequest(http.MethodPost, path, nil))
		if response.Code != http.StatusConflict {
			t.Fatalf("%s during queued update: status=%d", path, response.Code)
		}
	}
}

func TestHybridUpdateStartupFailureClearsRequest(t *testing.T) {
	options := testOptions(t)
	options.SystemctlBinary = "/bin/false"
	server, err := NewServer(options)
	if err != nil {
		t.Fatal(err)
	}
	response := httptest.NewRecorder()
	server.handleOTAUpdate(response, httptest.NewRequest(http.MethodPost, "/api/ota/updates", nil))
	if response.Code != http.StatusServiceUnavailable || server.otaUpdateRunning() {
		t.Fatalf("status=%d running=%v body=%s", response.Code, server.otaUpdateRunning(), response.Body.String())
	}
	log, err := os.ReadFile(options.OTAUpdateLogPath)
	if err != nil || !strings.Contains(string(log), "update_exited exit_code=1") {
		t.Fatalf("log=%q err=%v", log, err)
	}
}

func TestHybridUpdateUsesLockBeforePublishingRequest(t *testing.T) {
	options := testOptions(t)
	server, err := NewServer(options)
	if err != nil {
		t.Fatal(err)
	}
	lock, err := server.acquireOTALock()
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	response := httptest.NewRecorder()
	server.handleOTAUpdate(response, httptest.NewRequest(http.MethodPost, "/api/ota/updates", nil))
	if response.Code != http.StatusConflict {
		t.Fatalf("status=%d body=%s", response.Code, response.Body.String())
	}
	if _, err := os.Stat(options.HybridUpdateMarkerPath); !os.IsNotExist(err) {
		t.Fatalf("request created while another updater holds lock: %v", err)
	}
}

func TestHybridUpdateRechecksPendingResetUnderQueueLock(t *testing.T) {
	server, err := NewServer(testOptions(t))
	if err != nil {
		t.Fatal(err)
	}
	marker := server.factoryResetMarkerPath()
	if err := os.MkdirAll(filepath.Dir(marker), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(marker, []byte("1\n"), 0600); err != nil {
		t.Fatal(err)
	}

	// Model an update that already passed API dispatch when reset was queued.
	response := httptest.NewRecorder()
	server.handleOTAUpdate(response, httptest.NewRequest(http.MethodPost, "/api/ota/updates", nil))
	if response.Code != http.StatusLocked || server.otaUpdateRunning() {
		t.Fatalf("status=%d body=%s", response.Code, response.Body.String())
	}
}

func TestHybridStatusDistinguishesNewBootFromRebootRequest(t *testing.T) {
	options := testOptions(t)
	options.BootIDPath = filepath.Join(t.TempDir(), "boot-id")
	if err := os.WriteFile(options.HybridUpdateMarkerPath, []byte(`{"phase":"post-ota","boot_id":"old-boot"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	server := &Server{options: options}
	for _, tc := range []struct{ boot, phase string }{{"old-boot", "post-ota"}, {"new-boot", "waiting-health"}} {
		if err := os.WriteFile(options.BootIDPath, []byte(tc.boot+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if got := server.hybridUpdatePhase(); got != tc.phase {
			t.Fatalf("phase=%s, want %s", got, tc.phase)
		}
	}
}
