package contextmanager

import (
	"aico-agent/internal/agent/messages"
	"aico-agent/internal/logging"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"
)

// ReadCurrentSessionMessages returns the stored messages of the folder's
// current session without loading a manager, so background readers such as
// memory workers cannot change session state. It returns nil when the folder
// has no current session.
func ReadCurrentSessionMessages(sessionFolder string) ([]messages.Message, error) {
	sessionID := fetchCurrentSession(sessionFolder)
	if sessionID == "" {
		return nil, nil
	}
	return loadSession(sessionFolder, sessionID)
}

// VisitConversationText reads only conversation text in activated revisions, newest
// revision first. Starting at the current pointer excludes abandoned candidates
// and revisions detached by a history clear.
func VisitConversationText(ctx context.Context, folder string, visit func(string, messages.Message)) error {
	id, err := ReadCurrentSessionID(folder)
	if err != nil {
		return err
	}
	seen := map[string]bool{}
	var readErr error
	for id != "" {
		if _, err := validateArtifactSessionID(id); err != nil || seen[id] {
			return fmt.Errorf("invalid session lineage")
		}
		seen[id] = true
		if err := VisitStoredMessages(ctx, filepath.Join(folder, id+".jsonl"), func(m messages.Message) { visit(id, m) }); err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			logging.Warnf("agent", "chunk_store", "failed to read conversation revision %s: %v", id, err)
			readErr = err
		}
		meta, _, err := loadSessionMetadata(folder, id)
		if err != nil {
			return err
		}
		id = meta.ParentSessionID
	}
	return readErr
}

// VisitRevisions reads the conversation text of the current revision and then
// of the revisions it was derived from, newest first, until visit returns
// false. Compaction and a task switch start a revision that retains only part
// of the earlier messages, with their timestamps and text unchanged, so a
// reader that needs all of them must look at its ancestors too. createdAt is
// when the revision was made; its ancestors hold nothing later. An ancestor
// that cannot be read ends the walk without an error.
func VisitRevisions(ctx context.Context, folder string, visit func(createdAt time.Time, text []messages.Message) bool) error {
	id, err := ReadCurrentSessionID(folder)
	if err != nil {
		return err
	}
	seen := map[string]bool{}
	for id != "" && !seen[id] {
		if _, err := validateArtifactSessionID(id); err != nil {
			return err
		}
		seen[id] = true
		var text []messages.Message
		err := VisitStoredMessages(ctx, filepath.Join(folder, id+".jsonl"), func(m messages.Message) { text = append(text, m) })
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			if ctx.Err() != nil || len(seen) == 1 {
				return err
			}
			logging.Warnf("agent", "session_read", "failed to read conversation revision %s: %v", id, err)
			return nil
		}
		meta, _, err := loadSessionMetadata(folder, id)
		if err != nil {
			logging.Warnf("agent", "session_read", "earlier conversation revisions are unreachable: %v", err)
		}
		if !visit(meta.CreatedAt, text) {
			return nil
		}
		id = meta.ParentSessionID
	}
	return nil
}

// VisitStoredMessages streams the user and assistant text of a transcript or archive.
func VisitStoredMessages(ctx context.Context, path string, visit func(messages.Message)) error {
	file, err := os.Open(path)
	if err != nil {
		return err
	}
	defer file.Close()
	decoder := json.NewDecoder(file)
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		// Project only the fields recall needs; tool traces and attachments may be large.
		var text struct {
			Role              messages.MessageRole
			Content           string
			Timestamp         time.Time
			CompactionSummary bool `json:"compaction_summary"`
		}
		if err := decoder.Decode(&text); err != nil {
			if err == io.EOF {
				return nil
			}
			return fmt.Errorf("read %s: %w", path, err)
		}
		if text.Role == messages.MessageRoleUser || text.Role == messages.MessageRoleAssistant {
			visit(messages.Message{Role: text.Role, Content: text.Content, Timestamp: text.Timestamp, CompactionSummary: text.CompactionSummary})
		}
	}
}
