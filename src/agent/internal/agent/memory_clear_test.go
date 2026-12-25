package agent

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"testing/synctest"
)

func TestMemoryManagerClearAllCancelsWhileWaitingForNotificationBatch(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "temporary")
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	synctest.Test(t, func(t *testing.T) {
		lock := notificationContextMutex(filepath.Join(root, "notifications"))
		if err := lock.lockBatch(context.Background()); err != nil {
			t.Fatal(err)
		}
		defer lock.unlockBatch()
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		done := make(chan error, 1)
		go func() { done <- NewMemoryManager(root).ClearAll(ctx, "default") }()
		synctest.Wait()
		select {
		case err := <-done:
			t.Fatalf("clear did not wait for the active batch: %v", err)
		default:
		}
		cancel()
		synctest.Wait()
		select {
		case err := <-done:
			if err != context.Canceled {
				t.Fatalf("clear returned %v, want context.Canceled", err)
			}
		default:
			t.Fatal("cancelled clear still waiting for the active batch")
		}
	})
	if _, err := os.Stat(dir); err != nil {
		t.Fatalf("cancelled clear removed temporary memory: %v", err)
	}
}

func TestMemoryManagerClearAllRemovesEveryPersistedMemoryPlane(t *testing.T) {
	memoryDir := t.TempDir()
	for _, name := range []string{
		"long_term", "temporary", "device", "episodes", "lifecycle",
		"notifications", "session", "session_archive",
	} {
		path := filepath.Join(memoryDir, name)
		if err := os.MkdirAll(path, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(path, "data"), []byte("memory"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	extractionPath := filepath.Join(memoryDir, "extraction.yaml")
	if err := os.WriteFile(extractionPath, []byte("config"), 0o644); err != nil {
		t.Fatal(err)
	}

	if err := NewMemoryManager(memoryDir).ClearAll(context.Background(), "default"); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{
		"long_term", "temporary", "device", "episodes", "lifecycle",
		"notifications", "session", "session_archive",
	} {
		if _, err := os.Stat(filepath.Join(memoryDir, name)); !os.IsNotExist(err) {
			t.Fatalf("memory plane %q still exists or stat failed: %v", name, err)
		}
	}
	if data, err := os.ReadFile(extractionPath); err != nil || string(data) != "config" {
		t.Fatalf("memory configuration changed: %q %v", data, err)
	}
}
