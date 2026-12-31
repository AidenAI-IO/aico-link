package agent

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
)

// Images sent in a chat are kept here, apart from the files the user shared on
// purpose, so that old ones can be deleted without touching anything else.
const chatImagesDir = "chat-images"

const (
	chatImageRetention = 30 * 24 * time.Hour
	chatImagesMaxBytes = 200 * 1024 * 1024
)

// The board can start with its clock years behind until it syncs. A file time
// before this says nothing about the image's age.
var chatImageClockFloor = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

// saveChatImage stores an image the user sent in a chat in the chat image
// folder of /share. Sending the same image again returns the stored copy and
// restarts its retention.
func saveChatImage(name, mimeType string, data []byte) (sharedFile, error) {
	name = sharedImageName(name, mimeType)
	if !validSharedName(name) {
		return sharedFile{}, fmt.Errorf("invalid shared file name")
	}
	if int64(len(data)) > maxSharedFileBytes {
		return sharedFile{}, fmt.Errorf("file exceeds the shared file limit")
	}
	if err := os.MkdirAll(sharedFilesDir(), 0755); err != nil {
		return sharedFile{}, err
	}
	root, err := os.OpenRoot(sharedFilesDir())
	if err != nil {
		return sharedFile{}, err
	}
	defer root.Close()
	if err := root.Mkdir(chatImagesDir, 0755); err != nil && !errors.Is(err, os.ErrExist) {
		return sharedFile{}, err
	}
	// Shared paths never follow links, so a link here could not be read back.
	if info, err := root.Lstat(chatImagesDir); err != nil {
		return sharedFile{}, err
	} else if !info.IsDir() {
		return sharedFile{}, fmt.Errorf("%s is not a folder", chatImagesDir)
	}

	sum := sha256.Sum256(data)
	digest := "-" + hex.EncodeToString(sum[:6])
	// Avoid rewriting a known image. A concurrent sender can still publish
	// while we write the temporary file, so check again before linking it.
	sharedUploadsMu.Lock()
	item, err := reuseChatImageLocked(root, readSharedUploads(root), digest, sum, int64(len(data)))
	sharedUploadsMu.Unlock()
	if err != nil || item.Path != "" {
		return item, err
	}
	suffix := digest + filepath.Ext(name)
	stem := strings.TrimSuffix(name, filepath.Ext(name))
	if limit := 240 - len(suffix); len(stem) > limit {
		stem = stem[:limit]
		for !utf8.ValidString(stem) {
			stem = stem[:len(stem)-1]
		}
	}

	temp := ".upload-" + uuid.NewString()
	file, err := root.OpenFile(temp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return sharedFile{}, err
	}
	defer root.Remove(temp)
	_, err = file.Write(data)
	if err == nil {
		err = file.Sync()
	}
	if closeErr := file.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return sharedFile{}, err
	}
	if sharedPublishHook != nil {
		sharedPublishHook()
	}
	sharedUploadsMu.Lock()
	defer sharedUploadsMu.Unlock()
	uploads, err := loadSharedUploads(root)
	if err != nil {
		return sharedFile{}, err
	}
	if item, err := reuseChatImageLocked(root, uploads, digest, sum, int64(len(data))); err != nil || item.Path != "" {
		return item, err
	}
	published, err := publishChatImageLocked(root, uploads, temp, stem, suffix)
	if err != nil {
		return sharedFile{}, err
	}
	return userSharedFile(root, published)
}

// Record the destination before linking: even if interrupted, no visible
// image can escape retention. Never reserve a path occupied by another file.
func publishChatImageLocked(root *os.Root, uploads map[string]bool, temp, stem, suffix string) (string, error) {
	for attempt := 0; attempt < 9; attempt++ {
		rel := path.Join(chatImagesDir, stem+suffix)
		if _, err := root.Lstat(rel); err == nil {
			// Keep the digest at the end so reuse can still find this copy.
			stem = uuid.NewString()
			continue
		} else if !errors.Is(err, os.ErrNotExist) {
			return "", err
		}
		uploads[rel] = true
		if err := writeSharedUploads(root, uploads); err != nil {
			return "", err
		}
		if err := root.Link(temp, rel); err != nil {
			delete(uploads, rel)
			return "", errors.Join(err, writeSharedUploads(root, uploads))
		}
		return rel, nil
	}
	return "", os.ErrExist
}

func userSharedFile(root *os.Root, rel string) (sharedFile, error) {
	info, err := root.Stat(rel)
	if err != nil {
		return sharedFile{}, err
	}
	item := sharedFileInfo(rel, info)
	item.SharedBy = sharedByUser
	return item, nil
}

// Match the digest before the extension, including names saved by older builds.
// The short name alone cannot identify edited files or distinguish collisions.
func reuseChatImageLocked(root *os.Root, uploads map[string]bool, digest string, sum [sha256.Size]byte, size int64) (sharedFile, error) {
	for rel := range uploads {
		if path.Dir(rel) != chatImagesDir || !strings.HasSuffix(strings.TrimSuffix(rel, path.Ext(rel)), digest) {
			continue
		}
		file, err := openSharedFile(root, rel)
		if err != nil {
			continue
		}
		h := sha256.New()
		n, err := io.Copy(h, io.LimitReader(file, size+1))
		file.Close()
		if err != nil || n != size || !bytes.Equal(h.Sum(nil), sum[:]) {
			continue
		}
		now := time.Now()
		if err := root.Chtimes(rel, now, now); err != nil {
			return sharedFile{}, err
		}
		return userSharedFile(root, rel)
	}
	return sharedFile{}, nil
}

type chatImage struct {
	rel      string
	size     int64
	modified time.Time
}

// listChatImagesLocked lists the images saved by saveChatImage. Anything else
// in the folder, such as a file the Agent wrote there, has no upload record
// and is left out. The caller holds sharedUploadsMu.
func listChatImagesLocked(root *os.Root) ([]chatImage, error) {
	info, err := root.Lstat(chatImagesDir)
	if errors.Is(err, os.ErrNotExist) || (err == nil && !info.IsDir()) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	dir, err := root.Open(chatImagesDir)
	if err != nil {
		return nil, err
	}
	defer dir.Close()
	entries, err := dir.ReadDir(-1)
	if err != nil {
		return nil, err
	}
	uploads, err := loadSharedUploads(root)
	if err != nil {
		return nil, err
	}
	var images []chatImage
	for _, entry := range entries {
		rel := path.Join(chatImagesDir, entry.Name())
		if !uploads[rel] || !entry.Type().IsRegular() {
			continue
		}
		info, err := entry.Info()
		if err != nil {
			continue
		}
		images = append(images, chatImage{rel: rel, size: info.Size(), modified: info.ModTime()})
	}
	return images, nil
}

// ChatImageCleaner deletes chat images past their retention, then the oldest
// ones beyond the size limit. The conversation keeps its own copy of an image,
// so it still shows there; only its shared file is gone.
type ChatImageCleaner struct {
	priority int
	now      func() time.Time
	maxBytes int64
}

func NewChatImageCleaner(priority int) *ChatImageCleaner {
	return &ChatImageCleaner{priority: priority, now: time.Now, maxBytes: chatImagesMaxBytes}
}

func (c *ChatImageCleaner) Name() string  { return "chat_images" }
func (c *ChatImageCleaner) Priority() int { return c.priority }

func (c *ChatImageCleaner) EstimateReclaimable(ctx context.Context) (uint64, error) {
	size, _, err := c.run(ctx, false)
	return size, err
}

func (c *ChatImageCleaner) needsCleanup(ctx context.Context) (bool, error) {
	_, needed, err := c.run(ctx, false)
	return needed, err
}

func (c *ChatImageCleaner) Clean(ctx context.Context) (uint64, error) {
	freed, _, err := c.run(ctx, true)
	return freed, err
}

func (c *ChatImageCleaner) run(ctx context.Context, clean bool) (uint64, bool, error) {
	root, err := os.OpenRoot(sharedFilesDir())
	if errors.Is(err, os.ErrNotExist) {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, err
	}
	defer root.Close()
	sharedUploadsMu.Lock()
	defer sharedUploadsMu.Unlock()
	images, err := listChatImagesLocked(root)
	if err != nil {
		return 0, false, err
	}
	slices.SortFunc(images, func(a, b chatImage) int {
		return cmp.Or(b.modified.Compare(a.modified), cmp.Compare(a.rel, b.rel))
	})
	now := c.now()
	clockReady := !now.Before(chatImageClockFloor)
	cutoff := now.Add(-chatImageRetention)
	var kept int64
	var freed uint64
	var needed bool
	var failures []error
	for _, image := range images {
		if err := ctx.Err(); err != nil {
			return freed, needed, err
		}
		reset := clockReady && image.modified.Before(chatImageClockFloor)
		if !clockReady || reset || image.modified.After(cutoff) {
			// Count the whole eligible prefix, even when one image no longer fits.
			kept += image.size
			if kept <= c.maxBytes {
				needed = needed || reset
				if clean && reset {
					if err := root.Chtimes(image.rel, now, now); err != nil {
						failures = append(failures, err)
					}
				}
				continue
			}
		}
		needed = true
		if clean {
			if err := removeSharedEntry(root, image.rel); err != nil && !errors.Is(err, os.ErrNotExist) {
				failures = append(failures, err)
				continue
			}
			forgetSharedUploadLocked(root, image.rel)
		}
		freed += uint64(image.size)
	}
	return freed, needed, errors.Join(failures...)
}
