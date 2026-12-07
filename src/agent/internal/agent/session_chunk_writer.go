package agent

import (
	"aico-agent/internal/agent/contextmanager"
	"aico-agent/internal/agent/messages"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/google/uuid"
	"gopkg.in/yaml.v3"
)

// SessionChunkWriter writes conversation chunks to session directories.
//
// Chunks make conversation spans removed by compaction or task boundaries
// searchable, so the writer also derives the tags and entities that
// recall_session_chunks searches on.
type SessionChunkWriter struct {
	sessionFolder string
	extraction    MemoryExtractionConfig
}

// A single GUI run owns the device. The pending record survives a crash or a
// failed archive, while each private conversation has its own revision pointer.
type guiArchive struct {
	Folder string    `json:"folder"`
	Since  time.Time `json:"since,omitempty"`
}

// A GUI conversation outlives its run while an owner holds it: a schedule that
// continues it, or a task paused for a user action. Each owner is a marker
// file in the conversation folder, so ownership survives a restart.
const (
	guiOwnerScheduled = ".scheduled"
	guiOwnerPaused    = ".paused"
)

func markGUIConversation(dir, owner string) error {
	return writeFileAtomic(filepath.Join(dir, owner), nil, 0o600)
}

func releaseGUIConversation(dir, owner string) error {
	if err := os.Remove(filepath.Join(dir, owner)); err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil
}

func guiConversationOwned(dir string) (bool, error) {
	for _, owner := range []string{guiOwnerScheduled, guiOwnerPaused} {
		_, err := os.Stat(filepath.Join(dir, owner))
		if err == nil {
			return true, nil
		}
		if !os.IsNotExist(err) {
			return false, err
		}
	}
	return false, nil
}

func (w *SessionChunkWriter) startGUIConversation(ctx context.Context, prompt string) (*contextmanager.ContextManager, error) {
	return w.openGUIConversation(ctx, prompt, "")
}

func (w *SessionChunkWriter) openGUIConversation(ctx context.Context, prompt, resumeFolder string) (*contextmanager.ContextManager, error) {
	if w == nil {
		return nil, fmt.Errorf("GUI session storage is unavailable")
	}
	base := filepath.Join(w.sessionFolder, "gui-worker")
	if err := os.MkdirAll(base, 0o700); err != nil {
		return nil, err
	}
	// Read the pre-migration layout if an archive was interrupted on upgrade.
	legacyID, err := contextmanager.ReadCurrentSessionID(base)
	if err != nil {
		return nil, err
	}
	if legacyID != "" {
		if err := w.recoverGUIArchive(ctx, base, guiArchive{}); err != nil {
			return nil, err
		}
	}
	pendingPath := filepath.Join(base, ".pending-archive.json")
	data, err := os.ReadFile(pendingPath)
	if err == nil {
		var pending guiArchive
		if err := json.Unmarshal(data, &pending); err != nil {
			return nil, err
		}
		if !safeRunSessionID(pending.Folder) {
			return nil, fmt.Errorf("invalid pending GUI conversation")
		}
		if err := w.recoverGUIArchive(ctx, filepath.Join(base, pending.Folder), pending); err != nil {
			return nil, err
		}
	} else if !os.IsNotExist(err) {
		return nil, err
	}

	pending := guiArchive{Folder: resumeFolder}
	var cm *contextmanager.ContextManager
	if resumeFolder == "" {
		pending.Folder = "s_" + uuid.NewString()
		dir := filepath.Join(base, pending.Folder)
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return nil, err
		}
		cm, err = contextmanager.NewContextManager(dir, prompt)
	} else {
		if !safeRunSessionID(resumeFolder) {
			return nil, fmt.Errorf("invalid GUI schedule origin")
		}
		dir := filepath.Join(base, resumeFolder)
		cm, err = contextmanager.LoadContextManagerFromCurrentSession(dir)
		pending.Since = time.Now().UTC()
	}
	if err != nil {
		return nil, err
	}
	data, err = json.Marshal(pending)
	if err != nil {
		return nil, err
	}
	if err := writeFileAtomic(pendingPath, data, 0o600); err != nil {
		return nil, err
	}
	return cm, nil
}

func (w *SessionChunkWriter) recoverGUIArchive(ctx context.Context, dir string, pending guiArchive) error {
	cm, err := contextmanager.LoadContextManagerFromCurrentSession(dir)
	if err != nil {
		return err
	}
	cm, err = recoverPendingBackendRunManager(dir, cm)
	if err != nil {
		return err
	}
	if cm == nil {
		return fmt.Errorf("missing pending GUI conversation in %s", dir)
	}
	return w.finishGUIArchive(ctx, cm, pending)
}

func (w *SessionChunkWriter) archiveGUIConversation(ctx context.Context, cm *contextmanager.ContextManager) error {
	data, err := os.ReadFile(filepath.Join(w.sessionFolder, "gui-worker", ".pending-archive.json"))
	if err != nil {
		return err
	}
	var pending guiArchive
	if err := json.Unmarshal(data, &pending); err != nil {
		return err
	}
	if pending.Folder != filepath.Base(cm.GetSessionFolder()) {
		return fmt.Errorf("GUI archive does not own active conversation")
	}
	return w.finishGUIArchive(ctx, cm, pending)
}

// finishGUIArchive archives the run's messages and removes the transcript
// unless an owner still holds it.
func (w *SessionChunkWriter) finishGUIArchive(ctx context.Context, cm *contextmanager.ContextManager, pending guiArchive) error {
	list, _ := cm.MessageSnapshot()
	start := 1
	for start < len(list) && list[start].Timestamp.Before(pending.Since) {
		start++
	}
	id := cm.GetSessionID()
	if start < len(list) {
		key := "gui-final/" + id
		if !pending.Since.IsZero() {
			key += "/" + pending.Since.Format(time.RFC3339Nano)
		}
		chunkID := "chunk_" + uuid.NewSHA1(uuid.NameSpaceOID, []byte(key)).String()
		if err := w.writeChunk(ctx, id, list[start:], taskConversationSummary(list[start:]), chunkID); err != nil {
			return fmt.Errorf("archive GUI session %s: %w", id, err)
		}
	}
	dir := cm.GetSessionFolder()
	if pending.Folder == "" {
		// The old flat layout has no schedules bound to it.
		return os.Remove(filepath.Join(dir, ".current_session"))
	}
	if err := os.Remove(filepath.Join(w.sessionFolder, "gui-worker", ".pending-archive.json")); err != nil {
		return err
	}
	// Read the owners after the pending record is gone: an owner released
	// before this point no longer finds the record, so it left removal here.
	if owned, err := guiConversationOwned(dir); err != nil || owned {
		return err
	}
	return removeGUITranscript(dir)
}

// cleanupGUIConversation releases owner's hold on a GUI worker transcript and
// removes the transcript once no run, schedule or paused task holds it.
func (w *SessionChunkWriter) cleanupGUIConversation(folder, owner string) error {
	if w == nil || !safeRunSessionID(folder) {
		return nil
	}
	base := filepath.Join(w.sessionFolder, "gui-worker")
	dir := filepath.Join(base, folder)
	if _, err := os.Stat(dir); os.IsNotExist(err) {
		return nil
	}
	// Release the hold first. A transcript whose archive is still pending is
	// removed by that archive once it succeeds and no owner remains.
	if err := releaseGUIConversation(dir, owner); err != nil {
		return err
	}
	if data, err := os.ReadFile(filepath.Join(base, ".pending-archive.json")); err == nil {
		var pending guiArchive
		if json.Unmarshal(data, &pending) == nil && pending.Folder == folder {
			return nil
		}
	}
	if owned, err := guiConversationOwned(dir); err != nil || owned {
		return err
	}
	return removeGUITranscript(dir)
}

// Chunks (including earlier compaction chunks) refer to attachments and tool
// artifacts by their original paths. Keep those files and trim the transcript
// and empty session directories after publication.
func removeGUITranscript(dir string) error {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	hasAssets := false
	for _, entry := range entries {
		path := filepath.Join(dir, entry.Name())
		if entry.IsDir() {
			found := false
			err := filepath.WalkDir(path, func(_ string, e fs.DirEntry, err error) error {
				if err != nil {
					return err
				}
				if !e.IsDir() {
					found = true
					return fs.SkipAll
				}
				return nil
			})
			if err != nil {
				return err
			}
			if found {
				hasAssets = true
				continue
			}
		}
		if err := os.RemoveAll(path); err != nil {
			return err
		}
	}
	if hasAssets {
		return nil
	}
	return os.Remove(dir)
}

// pendingSessionChunk stages a speculative summary's history in memory until
// the caller has validated and activated the corresponding context revision.
type pendingSessionChunk struct {
	sessionID string
	messages  []messages.Message
	summary   string
}

func (p *pendingSessionChunk) WriteChunk(ctx context.Context, sessionID string, msgs []messages.Message, summary string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	p.sessionID = sessionID
	p.messages = messages.CloneList(msgs)
	p.summary = summary
	return nil
}

func (p *pendingSessionChunk) persist(ctx context.Context, writer *SessionChunkWriter) error {
	if p.sessionID == "" {
		return nil
	}
	return writer.WriteChunk(ctx, p.sessionID, p.messages, p.summary)
}

// NewSessionChunkWriter creates a chunk writer for the given session folder.
func NewSessionChunkWriter(sessionFolder string, extraction ...MemoryExtractionConfig) *SessionChunkWriter {
	cfg := DefaultMemoryExtractionConfig()
	if len(extraction) > 0 {
		cfg = normalizeMemoryExtractionConfig(extraction[0])
	}
	return &SessionChunkWriter{sessionFolder: sessionFolder, extraction: cfg}
}

// chunkSearchTerms derives the tags and entities recall matches on from the
// compacted messages. It reuses the same deterministic extraction the Episode
// path uses, so a chunk is searchable by the vocabulary configured in
// memory/extraction.yaml.
func (w *SessionChunkWriter) chunkSearchTerms(msgs []messages.Message, summary string) (tags, entities []string) {
	var text strings.Builder
	text.WriteString(summary)
	for _, msg := range msgs {
		text.WriteByte('\n')
		text.WriteString(msg.Content)
	}
	content := text.String()
	return dedupeStrings(w.extraction.extractTagsFromText(content)),
		dedupeStrings(w.extraction.extractEntitiesFromText(content))
}

func dedupeStrings(values []string) []string {
	if len(values) == 0 {
		return nil
	}
	seen := make(map[string]bool, len(values))
	out := make([]string, 0, len(values))
	for _, value := range values {
		if value == "" || seen[value] {
			continue
		}
		seen[value] = true
		out = append(out, value)
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// WriteChunk writes a chunk of messages with their summary to the session's chunks directory.
func (w *SessionChunkWriter) WriteChunk(ctx context.Context, sessionID string, msgs []messages.Message, summary string) error {
	return w.writeChunk(ctx, sessionID, msgs, summary, "")
}

func (w *SessionChunkWriter) writeChunk(ctx context.Context, sessionID string, msgs []messages.Message, summary, chunkID string) error {
	// A nil writer is wrapped in a non-nil ChunkWriter interface by the caller,
	// so guard the receiver here rather than relying on an interface nil check.
	if w == nil || w.sessionFolder == "" || sessionID == "" {
		return nil
	}
	if len(msgs) == 0 {
		return nil
	}
	if err := ctx.Err(); err != nil {
		return err
	}

	// All chunks go into a shared flat directory
	chunksDir := filepath.Join(w.sessionFolder, "chunks")
	if err := os.MkdirAll(chunksDir, 0o755); err != nil {
		return fmt.Errorf("create chunks directory: %w", err)
	}

	// Appending to the index is a read-modify-write, so serialize it on the
	// index itself. The lock cannot live on SessionChunkWriter: compaction builds
	// a fresh writer per run, so a per-instance mutex would hand concurrent
	// compactions distinct locks and serialize nothing. flock is held per open
	// file description, so this also covers two goroutines in this process, not
	// just a second process sharing the config dir.
	fl := NewFileLock(chunksDir)
	if err := fl.Lock(defaultLockTimeout); err != nil {
		return fmt.Errorf("lock chunk index: %w", err)
	}
	defer fl.Unlock()

	indexPath := filepath.Join(chunksDir, "index.yaml")
	index, err := loadChunkIndexFromPath(indexPath)
	if err != nil {
		return fmt.Errorf("load chunk index: %w", err)
	}
	if chunkID == "" {
		chunkID = "chunk_" + uuid.New().String()
	} else {
		for _, entry := range index.Chunks {
			if entry.ID == chunkID {
				return nil
			}
		}
	}

	// Write chunk messages to JSONL
	chunkFile := filepath.Join(chunksDir, chunkID+".jsonl")
	file, err := os.Create(chunkFile)
	if err != nil {
		return fmt.Errorf("create chunk file: %w", err)
	}
	var chunkComplete bool
	defer func() {
		file.Close()
		// If context was canceled or another error prevented us from updating the
		// index, remove the orphaned chunk file: recall expects every .jsonl file
		// to have a matching index entry, and a partial file could be corrupt.
		if !chunkComplete {
			os.Remove(chunkFile)
		}
	}()

	for _, msg := range msgs {
		data, err := json.Marshal(msg)
		if err != nil {
			return fmt.Errorf("marshal message: %w", err)
		}
		if _, err := file.Write(data); err != nil {
			return fmt.Errorf("write message: %w", err)
		}
		if _, err := file.WriteString("\n"); err != nil {
			return fmt.Errorf("write newline: %w", err)
		}
	}

	if err := file.Sync(); err != nil {
		return fmt.Errorf("sync chunk file: %w", err)
	}

	// Check context before the index update: if canceled here, the deferred
	// cleanup removes the chunk file we just wrote, preserving the invariant
	// that every .jsonl has an index entry.
	if err := ctx.Err(); err != nil {
		return err
	}

	// Calculate checksum
	checksum := calculateChunkChecksum(msgs)

	// Derive the searchable terms now: recall filters on these fields, so a
	// chunk written without them would be reachable only by chunk_id.
	tags, entities := w.chunkSearchTerms(msgs, summary)

	// Create index entry with session_id and created_at
	now := time.Now().UTC().Format(time.RFC3339)
	entry := chunkIndexEntry{
		ID:         chunkID,
		SessionID:  sessionID,
		File:       chunkID + ".jsonl",
		Status:     "active",
		Summary:    summary,
		Tags:       tags,
		Entities:   entities,
		EventCount: len(msgs),
		Checksum:   checksum,
		CreatedAt:  now,
	}

	index.Version = 1
	index.UpdatedAt = now
	index.Chunks = append(index.Chunks, entry)

	// Write index as YAML
	indexData, err := yaml.Marshal(index)
	if err != nil {
		return fmt.Errorf("marshal chunk index: %w", err)
	}

	if err := writeFileAtomic(indexPath, indexData, 0o644); err != nil {
		return fmt.Errorf("write chunk index: %w", err)
	}

	// Mark complete so the deferred cleanup doesn't remove the file.
	chunkComplete = true
	return nil
}

func calculateChunkChecksum(msgs []messages.Message) string {
	h := sha256.New()
	for _, msg := range msgs {
		h.Write([]byte(msg.Role))
		h.Write([]byte(msg.Content))
	}
	return hex.EncodeToString(h.Sum(nil))[:16]
}

func loadChunkIndexFromPath(path string) (chunkIndex, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return chunkIndex{Version: 1, Chunks: []chunkIndexEntry{}}, nil
		}
		return chunkIndex{}, err
	}

	var index chunkIndex
	if err := yaml.Unmarshal(data, &index); err != nil {
		return chunkIndex{}, fmt.Errorf("unmarshal chunk index: %w", err)
	}

	return index, nil
}
