package configweb

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestFactoryResetRejectsNonBoardLayoutWithoutChangingData(t *testing.T) {
	options := testOptions(t)
	server, err := NewServer(options)
	if err != nil {
		t.Fatal(err)
	}
	before, _ := os.ReadFile(options.AgentConfigPath)
	request := httptest.NewRequest(http.MethodPost, "/api/config/reset", strings.NewReader(`{"confirm":"factory-reset"}`))
	response := httptest.NewRecorder()
	server.APIHandler().ServeHTTP(response, request)
	if response.Code != http.StatusServiceUnavailable {
		t.Fatalf("status=%d %s", response.Code, response.Body.String())
	}
	after, _ := os.ReadFile(options.AgentConfigPath)
	if string(before) != string(after) {
		t.Fatal("rejected factory reset modified configuration")
	}
	if server.maintenance.active() {
		t.Fatal("rejected request leaked maintenance lock")
	}
}

func TestFactoryResetPendingBlocksMutationsAfterPortalRestart(t *testing.T) {
	options := testOptions(t)
	marker := filepath.Join(options.BackupUserdataRoot, "system", "factory-reset.pending")
	if err := os.MkdirAll(filepath.Dir(marker), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(marker, []byte("1\n"), 0600); err != nil {
		t.Fatal(err)
	}
	server, err := NewServer(options)
	if err != nil {
		t.Fatal(err)
	}
	response := httptest.NewRecorder()
	server.APIHandler().ServeHTTP(response, httptest.NewRequest(http.MethodPost, "/api/config/reset", strings.NewReader(`{"confirm":"factory-reset"}`)))
	if response.Code != http.StatusLocked || !strings.Contains(response.Body.String(), `"reset_pending":true`) {
		t.Fatalf("status=%d %s", response.Code, response.Body.String())
	}
}

func TestFactoryResetRecoveryReboot(t *testing.T) {
	for _, tc := range []struct {
		name      string
		pending   bool
		operation string
		phase     string
		allowed   bool
	}{
		{"portal-restarted", true, "", "", true},
		{"reboot-scheduling-failed", true, "factory-reset", "reboot-pending", true},
		{"reset-still-starting", true, "factory-reset", "starting", false},
		{"reset-not-persisted", false, "factory-reset", "reboot-pending", false},
		{"ota", true, "ota", "writing", false},
		{"restore", true, "restore", "applying", false},
		{"backup", false, "backup", "archiving", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			options := testOptions(t)
			if tc.pending {
				marker := filepath.Join(options.BackupUserdataRoot, "system", "factory-reset.pending")
				if err := os.MkdirAll(filepath.Dir(marker), 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(marker, []byte("1\n"), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			server, err := NewServer(options)
			if err != nil {
				t.Fatal(err)
			}
			if tc.operation != "" {
				lease, err := server.maintenance.begin(tc.operation, "test", false)
				if err != nil {
					t.Fatal(err)
				}
				defer lease.Release()
				lease.Update(tc.phase)
			}
			// Reaching the handler must never reboot the host running this test.
			t.Setenv("PATH", t.TempDir())
			response := httptest.NewRecorder()
			server.APIHandler().ServeHTTP(response, httptest.NewRequest(http.MethodPost, "/api/device/reboot", nil))
			if tc.allowed {
				if response.Code != http.StatusServiceUnavailable || !strings.Contains(response.Body.String(), "reboot command not found") {
					t.Fatalf("recovery reboot did not reach handler: %d %s", response.Code, response.Body.String())
				}
				request := httptest.NewRequest(http.MethodPost, "/api/device/reboot", nil)
				request.Header.Set("Origin", "https://external.example")
				response = httptest.NewRecorder()
				server.APIHandler().ServeHTTP(response, request)
				if response.Code != http.StatusForbidden {
					t.Fatalf("cross-origin recovery reboot: %d", response.Code)
				}
			} else if response.Code != http.StatusLocked {
				t.Fatalf("maintenance reboot was not blocked: %d %s", response.Code, response.Body.String())
			}
			response = httptest.NewRecorder()
			server.APIHandler().ServeHTTP(response, httptest.NewRequest(http.MethodPatch, "/api/config", strings.NewReader(`{}`)))
			if response.Code != http.StatusLocked {
				t.Fatalf("configuration mutation was not blocked: %d %s", response.Code, response.Body.String())
			}
		})
	}
}
