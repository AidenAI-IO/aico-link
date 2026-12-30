package agent

import (
	"context"
	"os"
	"path/filepath"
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
	first := saveTestChatImage(t, dir, "photo.png", "same", old)
	again, err := saveChatImage("other.png", "image/png", []byte("same"))
	if err != nil || again.Path != first {
		t.Fatalf("again = %+v (%v), want %s", again, err, first)
	}
	if info, _ := os.Stat(first); time.Since(info.ModTime()) > time.Hour {
		t.Fatal("sending an image again did not restart its retention")
	}
	different := saveTestChatImage(t, dir, "photo.png", "different", old)
	if different == first {
		t.Fatal("different images share one file")
	}
	// A file changed in place no longer holds the image.
	if err := os.WriteFile(first, []byte("edit"), 0600); err != nil {
		t.Fatal(err)
	}
	fresh, err := saveChatImage("photo.png", "image/png", []byte("same"))
	if err != nil || fresh.Path == first {
		t.Fatalf("reused a changed file: %+v (%v)", fresh, err)
	}
	if repeat, err := saveChatImage("photo.png", "image/png", []byte("same")); err != nil || repeat.Path != fresh.Path {
		t.Fatalf("collision copy not reused: %+v (%v)", repeat, err)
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
	now := time.Now()
	oldest := saveTestChatImage(t, dir, "a.png", "11", time.Unix(1000, 0))
	middle := saveTestChatImage(t, dir, "b.png", "2222", now.Add(-2*time.Hour))
	newest := saveTestChatImage(t, dir, "c.png", "333333", now.Add(-time.Hour))
	cleaner := NewChatImageCleaner(1)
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
