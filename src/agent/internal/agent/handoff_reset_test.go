package agent

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"aico-agent/internal/agent/agentpath"
)

func TestClearHandoffSidecarsRemovesUserDataAndKeepsIdentity(t *testing.T) {
	configDir := t.TempDir()
	memoryDir := filepath.Join(configDir, "memory")
	if err := os.MkdirAll(filepath.Join(memoryDir, "skill-utg"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(memoryDir, "skill-utg", "ios.json"), []byte("{}"), 0o644); err != nil {
		t.Fatal(err)
	}
	extractionPath := filepath.Join(memoryDir, "extraction.yaml")
	if err := os.WriteFile(extractionPath, []byte("keep"), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"mcp-servers.json", QuickActionsFileName, androidSearchEntriesFileName, phoneScreenCacheFileName} {
		if err := os.WriteFile(filepath.Join(configDir, name), []byte("{}"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.MkdirAll(filepath.Join(configDir, "skills", "custom"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(configDir, "skill-state"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(configDir, "skill-state", "usage.json"), []byte("{}"), 0o644); err != nil {
		t.Fatal(err)
	}
	tlsDir := filepath.Join(configDir, "tls")
	if err := os.MkdirAll(tlsDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(tlsDir, "keep"), []byte("cert"), 0o600); err != nil {
		t.Fatal(err)
	}

	runtime := &Runtime{config: Config{ConfigDir: configDir}}
	if err := runtime.clearHandoffSidecars(); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"mcp-servers.json", QuickActionsFileName, androidSearchEntriesFileName, phoneScreenCacheFileName, "skills", "skill-state"} {
		if _, err := os.Stat(filepath.Join(configDir, name)); !os.IsNotExist(err) {
			t.Fatalf("%s still present: %v", name, err)
		}
	}
	if _, err := os.Stat(filepath.Join(memoryDir, "skill-utg")); !os.IsNotExist(err) {
		t.Fatalf("skill-utg still present: %v", err)
	}
	if data, err := os.ReadFile(extractionPath); err != nil || string(data) != "keep" {
		t.Fatalf("extraction.yaml changed: %q %v", data, err)
	}
	if _, err := os.Stat(filepath.Join(tlsDir, "keep")); err != nil {
		t.Fatalf("tls identity removed: %v", err)
	}
}

func TestClearRoutinesWithoutManagerIsNoop(t *testing.T) {
	runtime := &Runtime{}
	if err := runtime.ClearRoutines(t.Context()); err != nil {
		t.Fatal(err)
	}
}

func TestClearRoutinesWithoutManagerClearsPersistedState(t *testing.T) {
	configDir := t.TempDir()
	path := filepath.Join(configDir, "routines", "state.json")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(`{
  "version": 1,
  "cursor": "evt-9",
  "generation": "g1",
  "owns_timer": true,
  "timer_due": "2030-01-02T03:04:05Z",
  "routines": [{"id":"r1","task":"old user","session_id":"s1","status":"scheduled"}]
}`), 0o600); err != nil {
		t.Fatal(err)
	}
	runtime := &Runtime{config: Config{ConfigDir: configDir}}
	if err := runtime.ClearRoutines(t.Context()); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(data), "old user") {
		t.Fatalf("previous routines remained: %s", data)
	}
	if !strings.Contains(string(data), `"cursor": "evt-9"`) {
		t.Fatalf("cursor was dropped: %s", data)
	}
	if !strings.Contains(string(data), `"owns_timer": true`) {
		t.Fatalf("timer ownership was dropped: %s", data)
	}
	if !strings.Contains(string(data), `"timer_due": "2030-01-02T03:04:05Z"`) {
		t.Fatalf("timer due was dropped: %s", data)
	}
}

func TestClearRoutinesWithoutManagerRewritesUnreadableStateWithoutOwnership(t *testing.T) {
	configDir := t.TempDir()
	path := filepath.Join(configDir, "routines", "state.json")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("{not-json"), 0o600); err != nil {
		t.Fatal(err)
	}
	runtime := &Runtime{config: Config{ConfigDir: configDir}}
	if err := runtime.ClearRoutines(t.Context()); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(data), "not-json") {
		t.Fatalf("unreadable payload remained: %s", data)
	}
	if strings.Contains(string(data), `"owns_timer": true`) {
		t.Fatalf("unreadable clear invented timer ownership: %s", data)
	}
}

func TestHandoffResetDrainsInputsBeforeRemovingEventQueue(t *testing.T) {
	cfg := DefaultConfig()
	cfg.ConfigDir = t.TempDir()
	cfg.Model.Provider, cfg.Model.Model = "fake", "fake"
	runtime, err := NewRuntime(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer runtime.Close()
	server := NewServer(runtime, ":0")
	defer server.Close()
	path := agentpath.RealtimeEventQueueFile(cfg.ConfigDir)
	if err := os.WriteFile(path, []byte(`{"pending":[]}`), 0600); err != nil {
		t.Fatal(err)
	}
	stopped := false
	server.SetHandoffReset(func(ctx context.Context, reset func(context.Context) error) error {
		stopped = true
		if _, err := os.Stat(path); err != nil {
			t.Errorf("event queue removed before input shutdown: %v", err)
		}
		return reset(ctx)
	})
	response := httptest.NewRecorder()
	server.handleHandoffReset(response, httptest.NewRequest(http.MethodPost, "/api/handoff-reset", nil))
	if response.Code != http.StatusOK || !stopped {
		t.Fatalf("reset status = %d, stopped = %t: %s", response.Code, stopped, response.Body)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("event queue remains after reset: stat error = %v", err)
	}
}
