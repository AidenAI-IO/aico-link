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
