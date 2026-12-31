package agent

import (
	"context"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

func saveTestChatImage(t *testing.T, dir, name, data string, modified time.Time) string {
	t.Helper()
	item, err := saveChatImage(name, "image/png", []byte(data))
	if err != nil {
		t.Fatal(err)
	}
	if filepath.Dir(item.Path) != filepath.Join(dir, chatImagesDir) || item.SharedBy != sharedByUser {
		t.Fatalf("saved %+v", item)
	}
	if err := os.Chtimes(item.Path, modified, modified); err != nil {
		t.Fatal(err)
	}
	return item.Path
}

func chatImageExists(path string) bool {
	_, err := os.Lstat(path)
	return err == nil
}

func TestChatImageIsStoredOnce(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("AICO_SHARE_DIR", dir)
	old := time.Now().Add(-20 * 24 * time.Hour)
	first := saveTestChatImage(t, dir, "photo.JPG", "same", old)
	again, err := saveChatImage("other.jpeg", "image/jpeg", []byte("same"))
	if err != nil || again.Path != first {
		t.Fatalf("again = %+v (%v), want %s", again, err, first)
	}
	if info, _ := os.Stat(first); time.Since(info.ModTime()) > time.Hour {
		t.Fatal("sending an image again did not restart its retention")
	}
	different := saveTestChatImage(t, dir, "photo.JPG", "different", old)
	if different == first {
		t.Fatal("different images share one file")
	}
	// A file changed in place no longer holds the image.
	if err := os.WriteFile(first, []byte("edit"), 0600); err != nil {
		t.Fatal(err)
	}
	fresh, err := saveChatImage("photo.JPG", "image/jpeg", []byte("same"))
	if err != nil || fresh.Path == first {
		t.Fatalf("reused a changed file: %+v (%v)", fresh, err)
	}
	if repeat, err := saveChatImage("photo.JPG", "image/jpeg", []byte("same")); err != nil || repeat.Path != fresh.Path {
		t.Fatalf("collision copy not reused: %+v (%v)", repeat, err)
	}
}

func TestChatImageConcurrentSave(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("AICO_SHARE_DIR", dir)
	var saved [4]sharedFile
	// Force all requests past their initial lookup before any can publish.
	ready := make(chan struct{}, len(saved))
	publish := make(chan struct{})
	sharedPublishHook = func() {
		ready <- struct{}{}
		<-publish
	}
	var wg sync.WaitGroup
	defer func() { sharedPublishHook = nil }()
	for i := range saved {
		wg.Go(func() {
			item, err := saveChatImage("photo.png", "image/png", []byte("same"))
			if err != nil {
				t.Error(err)
				return
			}
			saved[i] = item
		})
	}
	for range saved {
		select {
		case <-ready:
		case <-time.After(5 * time.Second):
			close(publish)
			wg.Wait()
			t.Fatal("senders did not reach publication")
		}
	}
	close(publish)
	wg.Wait()
	entries, err := os.ReadDir(filepath.Join(dir, chatImagesDir))
	if err != nil || len(entries) != 1 {
		t.Fatalf("stored images = %v, %v", entries, err)
	}
	for _, item := range saved {
		if item.Path != filepath.Join(dir, chatImagesDir, entries[0].Name()) || item.DownloadURL == "" {
			t.Fatalf("inconsistent shared file: %+v", item)
		}
	}
}

func TestChatImageRequiresUploadRecord(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("AICO_SHARE_DIR", dir)
	if err := os.Mkdir(filepath.Join(dir, sharedUploadsManifest+".tmp"), 0700); err != nil {
		t.Fatal(err)
	}
	if _, err := saveChatImage("photo.png", "image/png", []byte("same")); err == nil {
		t.Fatal("published without a manifest")
	}
	if files, err := os.ReadDir(filepath.Join(dir, chatImagesDir)); err != nil || len(files) != 0 {
		t.Fatalf("untracked files: %v (%v)", files, err)
	}
}

func TestChatImageCleanerRequiresReadableManifest(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("AICO_SHARE_DIR", dir)
	photo := saveTestChatImage(t, dir, "photo.png", "image", time.Now().Add(-31*24*time.Hour))
	manifest := filepath.Join(dir, sharedUploadsManifest)
	if err := os.WriteFile(manifest, []byte("["), 0600); err != nil {
		t.Fatal(err)
	}
	cleaner := NewChatImageCleaner(1)
	if _, err := cleaner.needsCleanup(t.Context()); err == nil {
		t.Fatal("corrupt manifest reported as no pending work")
	}
	if freed, err := cleaner.Clean(t.Context()); err == nil || freed != 0 || !chatImageExists(photo) {
		t.Fatalf("clean with corrupt manifest = %d, %v", freed, err)
	}
	if err := os.Remove(manifest); err != nil {
		t.Fatal(err)
	}
	if freed, err := cleaner.Clean(t.Context()); err != nil || freed != 0 || !chatImageExists(photo) {
		t.Fatalf("clean with missing manifest = %d, %v", freed, err)
	}
}

func TestChatImageFolderIsNotFollowedAsLink(t *testing.T) {
	dir, outside := t.TempDir(), t.TempDir()
	t.Setenv("AICO_SHARE_DIR", dir)
	if err := os.Symlink(outside, filepath.Join(dir, chatImagesDir)); err != nil {
		t.Fatal(err)
	}
	if _, err := saveChatImage("photo.png", "image/png", []byte("x")); err == nil {
		t.Fatal("saved through a link")
	}
	if freed, err := NewChatImageCleaner(1).Clean(context.Background()); err != nil || freed != 0 {
		t.Fatalf("clean = %d, %v", freed, err)
	}
}

func TestChatImageCleanerDeletesOnlyOldChatImages(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("AICO_SHARE_DIR", dir)
	now := time.Now()
	old := now.Add(-31 * 24 * time.Hour)
	expired := saveTestChatImage(t, dir, "a.png", "expired", old)
	recent := saveTestChatImage(t, dir, "b.png", "recent", now.Add(-29*24*time.Hour))
	unsynced := saveTestChatImage(t, dir, "c.png", "x", time.Unix(1000, 0))
	// Files the Agent or the user put anywhere in /share stay.
	kept := []string{filepath.Join(dir, "photo.png"), filepath.Join(dir, chatImagesDir, "agent.png"), recent, unsynced}
	for _, path := range kept[:2] {
		if err := os.WriteFile(path, []byte("mine"), 0600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(path, old, old); err != nil {
			t.Fatal(err)
		}
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	sharedUploadsMu.Lock()
	recordSharedUploadLocked(root, "photo.png")
	sharedUploadsMu.Unlock()

	cleaner := NewChatImageCleaner(1)
	// Expired bytes must not crowd out the one-byte pre-sync image.
	cleaner.maxBytes = int64(len("recent") + 1)
	if size, err := cleaner.EstimateReclaimable(context.Background()); err != nil || size != uint64(len("expired")) || !chatImageExists(expired) {
		t.Fatalf("estimate = %d, %v", size, err)
	}
	if info, err := os.Stat(unsynced); err != nil || info.ModTime().Unix() != 1000 {
		t.Fatal("estimate changed the image timestamp")
	}
	if freed, err := cleaner.Clean(context.Background()); err != nil || freed != uint64(len("expired")) {
		t.Fatalf("clean = %d, %v", freed, err)
	}
	if chatImageExists(expired) {
		t.Fatal("expired image kept")
	}
	rel, _ := filepath.Rel(dir, expired)
	if readSharedUploads(root)[rel] {
		t.Fatal("upload record of a deleted image kept")
	}
	for _, path := range kept {
		if !chatImageExists(path) {
			t.Fatalf("%s deleted", path)
		}
	}
	if info, _ := os.Stat(unsynced); info.ModTime().Before(chatImageClockFloor) {
		t.Fatal("an image saved before the clock was set never starts its retention")
	}
}

func TestChatImageCleanerDeletesOldestBeyondLimit(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("AICO_SHARE_DIR", dir)
	// Before clock sync, only the size limit can evict images.
	now := time.Unix(1000, 0).Add(31 * 24 * time.Hour)
	oldest := saveTestChatImage(t, dir, "a.png", "11", time.Unix(1000, 0))
	middle := saveTestChatImage(t, dir, "b.png", "2222", now.Add(-2*time.Hour))
	newest := saveTestChatImage(t, dir, "c.png", "333333", now.Add(-time.Hour))
	cleaner := NewChatImageCleaner(1)
	cleaner.now = func() time.Time { return now }
	cleaner.maxBytes = 8
	if estimate, err := cleaner.EstimateReclaimable(t.Context()); err != nil || estimate != 6 {
		t.Fatalf("estimate = %d, %v", estimate, err)
	}
	if freed, err := cleaner.Clean(context.Background()); err != nil || freed != 6 {
		t.Fatalf("clean = %d, %v", freed, err)
	}
	if chatImageExists(oldest) || chatImageExists(middle) || !chatImageExists(newest) {
		t.Fatal("wrong image deleted")
	}
}

func TestChatImageRetentionAfterClockSync(t *testing.T) {
	for _, tc := range []struct {
		level       StorageLevel
		availableMB uint64
	}{
		{StorageLevelNormal, 60}, {StorageLevelWarning, 25},
		{StorageLevelCritical, 8}, {StorageLevelEmergency, 3},
	} {
		t.Run(string(tc.level), func(t *testing.T) {
			dir := t.TempDir()
			t.Setenv("AICO_SHARE_DIR", dir)
			beforeSync := time.Unix(1000, 0)
			photo := saveTestChatImage(t, dir, "photo.png", "same", beforeSync)
			synced := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
			now := beforeSync.Add(31 * 24 * time.Hour)
			_, cleaners := runtimeStorageMonitorParts(Config{})
			for _, cleaner := range cleaners {
				if cleaner.Name() == "chat_images" {
					imageCleaner := cleaner.(leveledStorageCleaner).StorageCleaner.(*ChatImageCleaner)
					imageCleaner.now = func() time.Time { return now }
					if freed, err := cleaner.Clean(t.Context()); err != nil || freed != 0 {
						t.Fatalf("cleanup before clock sync = %d, %v", freed, err)
					}
					now = synced
					if size, err := cleaner.EstimateReclaimable(t.Context()); err != nil || size != 0 {
						t.Fatalf("estimate = %d, %v", size, err)
					}
				}
			}
			if info, err := os.Stat(photo); err != nil || !info.ModTime().Equal(beforeSync) {
				t.Fatal("estimate changed the image timestamp")
			}
			sampler := &sequenceStorageSampler{samples: []StorageSample{storageSampleWithAvailableMB(tc.availableMB)}}
			cfg := DefaultStorageConfig()
			cfg.Cleanup.CleanupRetryIntervalSeconds = 0
			monitor := NewStorageMonitor(cfg, sampler, nil, cleaners, nil)
			check := func(elapsed time.Duration) StorageMonitorStatus {
				t.Helper()
				now = synced.Add(elapsed)
				status, err := monitor.CheckAndRemediate(t.Context(), StorageCheckRequest{Reason: CheckReasonPeriodic, Targets: []string{"chat_images"}})
				if err != nil || status.Level != tc.level {
					t.Fatalf("after %v: level = %s, %v", elapsed, status.Level, err)
				}
				return status
			}
			if status := check(0); len(status.LastCleanupResults) != 1 || status.CurrentCleanupFreedBytes != 0 {
				t.Fatalf("clock sync maintenance = %+v", status.LastCleanupResults)
			}
			ordinary := saveTestChatImage(t, dir, "ordinary.png", "new", synced.Add(24*time.Hour))
			if status := check(chatImageRetention - time.Second); len(status.LastCleanupResults) != 0 {
				t.Fatalf("unexpected repeated cleanup: %+v", status.LastCleanupResults)
			}
			if info, err := os.Stat(photo); err != nil || !info.ModTime().Equal(synced) {
				t.Fatal("retention did not start at first sync")
			}
			if status := check(chatImageRetention); chatImageExists(photo) || !chatImageExists(ordinary) || status.CurrentCleanupFreedBytes != uint64(len("same")) {
				t.Fatalf("expired photo not reclaimed: %+v", status.LastCleanupResults)
			}
			if status := check(31 * 24 * time.Hour); chatImageExists(ordinary) || status.CurrentCleanupFreedBytes != uint64(len("new")) {
				t.Fatalf("ordinary image retention changed: %+v", status.LastCleanupResults)
			}
		})
	}
}
