package configweb

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"aico-agent/internal/backup"
	"aico-agent/internal/lanaccess"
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

func TestFactoryResetPendingBlocksBackupStarts(t *testing.T) {
	server := newRestoreTestServer(t, t.TempDir())
	token, csrf := createRestoreTestSession(t, server)
	if err := os.WriteFile(server.options.HardwareIDPath, []byte("board-test"), 0o600); err != nil {
		t.Fatal(err)
	}
	const jobs = "/api/backup/jobs"
	body := []byte(`{}`)
	created := serveRestoreTestRequest(server, http.MethodPost, jobs, body, token, csrf, true)
	if created.Code != http.StatusAccepted {
		t.Fatalf("create before reset: %d %s", created.Code, created.Body.String())
	}
	job := decodeJSON(t, created)
	jobPath := jobs + "/" + job["job_id"].(string)
	marker := filepath.Join(server.options.BackupUserdataRoot, "system", "factory-reset.pending")
	if err := os.MkdirAll(filepath.Dir(marker), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(marker, []byte("1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	blocked := serveRestoreTestRequest(server, http.MethodPost, jobs, body, token, csrf, true)
	if blocked.Code != http.StatusLocked || decodeJSON(t, blocked)["reset_pending"] != true {
		t.Errorf("create during reset: %d %s", blocked.Code, blocked.Body.String())
	}
	archive := serveRestoreTestRequest(server, http.MethodGet, jobPath+"/archive", nil, job["transfer_token"].(string), "", false)
	if archive.Code != http.StatusLocked || decodeJSON(t, archive)["reset_pending"] != true {
		t.Errorf("archive during reset: %d %s", archive.Code, archive.Body.String())
	}
	status := serveRestoreTestRequest(server, http.MethodGet, jobPath, nil, token, csrf, true)
	if status.Code != http.StatusOK || decodeJSON(t, status)["state"] != backupJobReady {
		t.Errorf("status during reset: %d %s", status.Code, status.Body.String())
	}
	cancelled := serveRestoreTestRequest(server, http.MethodDelete, jobPath, nil, token, csrf, true)
	if cancelled.Code != http.StatusAccepted || decodeJSON(t, cancelled)["state"] != backupJobCancelled {
		t.Errorf("cancel during reset: %d %s", cancelled.Code, cancelled.Body.String())
	}
}

func TestFactoryResetPendingBlocksRestoreWork(t *testing.T) {
	server := newRestoreTestServer(t, t.TempDir())
	client := newRestoreClient(t, server)
	material := backup.NewPlainMaterial(time.Now())
	defer material.Destroy()
	archive := []byte("pending archive data")
	if resp := client.create(archive, material.Header, ""); resp.Code != http.StatusAccepted {
		t.Fatalf("create before reset: %d %s", resp.Code, resp.Body.String())
	}
	marker := server.factoryResetMarkerPath()
	if err := os.MkdirAll(filepath.Dir(marker), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(marker, []byte("1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	creation := *client
	for _, request := range []struct {
		name string
		send func() *httptest.ResponseRecorder
	}{
		{"create", func() *httptest.ResponseRecorder { return creation.create(archive, material.Header, "") }},
		{"chunk", func() *httptest.ResponseRecorder { return client.chunk(0, archive) }},
		{"plan", func() *httptest.ResponseRecorder { return client.post("plan", nil) }},
		{"validate", func() *httptest.ResponseRecorder { return client.post("validate", nil) }},
		{"apply", func() *httptest.ResponseRecorder { return client.post("apply", nil) }},
	} {
		t.Run(request.name, func(t *testing.T) {
			resp := request.send()
			if resp.Code != http.StatusLocked || decodeJSON(t, resp)["reset_pending"] != true {
				t.Fatalf("status=%d %s", resp.Code, resp.Body.String())
			}
		})
	}
	if state := client.status()["state"]; state != restoreJobCreated || server.maintenance.active() {
		t.Errorf("restore progressed during reset: state=%v", state)
	}
	path := "/api/restore/jobs/" + client.jobID
	cancelled := serveRestoreTestRequest(server, http.MethodDelete, path, nil, client.token, client.csrf, true)
	if cancelled.Code != http.StatusAccepted || decodeJSON(t, cancelled)["state"] != restoreJobCancelled {
		t.Fatalf("cancel during reset: %d %s", cancelled.Code, cancelled.Body.String())
	}
}

func TestFactoryResetRecoveryReboot(t *testing.T) {
	for _, tc := range []struct {
		name      string
		marker    string
		operation string
		phase     string
		allowed   bool
	}{
		{"portal-restarted", "present", "", "", true},
		{"reboot-scheduling-failed", "present", "factory-reset", "reboot-pending", true},
		{"reset-still-starting", "present", "factory-reset", "starting", false},
		{"reset-not-persisted", "absent", "factory-reset", "reboot-pending", false},
		{"ota", "present", "ota", "writing", false},
		{"restore", "present", "restore", "applying", false},
		{"backup", "absent", "backup", "archiving", false},
		{"unavailable-after-restart", "unavailable", "", "", true},
		{"unavailable-with-reset-lease", "unavailable", "factory-reset", "reboot-pending", true},
		{"unavailable-with-restore-lease", "unavailable", "restore", "applying", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			options := testOptions(t)
			marker := filepath.Join(options.BackupUserdataRoot, "system", "factory-reset.pending")
			switch tc.marker {
			case "present":
				if err := os.MkdirAll(filepath.Dir(marker), 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(marker, []byte("1\n"), 0o600); err != nil {
					t.Fatal(err)
				}
			case "unavailable":
				// A regular file in the parent path makes Lstat fail even as root.
				if err := os.MkdirAll(options.BackupUserdataRoot, 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Dir(marker), nil, 0o600); err != nil {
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
			if tc.marker == "unavailable" {
				if response.Code != http.StatusServiceUnavailable || !strings.Contains(response.Body.String(), "reset state is unavailable") {
					t.Fatalf("configuration mutation during inspection error: %d %s", response.Code, response.Body.String())
				}
			} else if response.Code != http.StatusLocked {
				t.Fatalf("configuration mutation was not blocked: %d %s", response.Code, response.Body.String())
			}
		})
	}
}

func TestFactoryResetStatusReportsOnlyCompletedResetOverUSB(t *testing.T) {
	options := testOptions(t)
	system := filepath.Join(options.BackupUserdataRoot, "system")
	if err := os.MkdirAll(system, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(system, "machine-id"), []byte("test-board"), 0600); err != nil {
		t.Fatal(err)
	}
	server, err := NewServer(options)
	if err != nil {
		t.Fatal(err)
	}
	get := func(usb bool, want int) *httptest.ResponseRecorder {
		t.Helper()
		request := httptest.NewRequest(http.MethodGet, "/api/device/factory-reset", nil)
		request = request.WithContext(lanaccess.WithUSB(request.Context(), usb))
		response := httptest.NewRecorder()
		server.APIHandler().ServeHTTP(response, request)
		if response.Code != want {
			t.Fatalf("status %d, want %d: %s", response.Code, want, response.Body.String())
		}
		return response
	}
	var initial factoryResetStatus
	if err := json.Unmarshal(get(true, 200).Body.Bytes(), &initial); err != nil {
		t.Fatal(err)
	}
	if initial.BoardID == "" || initial.Generation != "" || initial.SetupRequired {
		t.Fatalf("unexpected status before any reset: %+v", initial)
	}
	generation := strings.Repeat("a", 32)
	if err := os.WriteFile(filepath.Join(system, "factory-reset-completed"), []byte(`{"generation":"`+generation+`","warnings":["custom_data"]}`), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(options.AgentConfigPath, []byte("[basic_settings.device]\n"), 0600); err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(system, "factory-reset.pending")
	if err := os.WriteFile(marker, []byte("1\n"), 0600); err != nil {
		t.Fatal(err)
	}
	get(true, http.StatusLocked)
	if err := os.Remove(marker); err != nil {
		t.Fatal(err)
	}
	get(false, http.StatusForbidden)
	var reset factoryResetStatus
	if err := json.Unmarshal(get(true, 200).Body.Bytes(), &reset); err != nil {
		t.Fatal(err)
	}
	if reset.BoardID != initial.BoardID || reset.Generation != generation || !reset.SetupRequired || len(reset.Warnings) != 1 {
		t.Fatalf("unexpected completed reset status: %+v", reset)
	}
}
