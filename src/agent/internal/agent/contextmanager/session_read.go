package contextmanager

import (
	"aico-agent/internal/agent/messages"
	"aico-agent/internal/logging"
	"context"
	"encoding/json"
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
