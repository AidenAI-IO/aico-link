package agent

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"aico-agent/internal/agent/contextmanager"
	"aico-agent/internal/agent/messages"
	"github.com/google/uuid"
)

const unifiedUserConversationIdentity = "aico-user-conversation-v1"

// Existing realtime history already lives in the canonical folder. Import a
// Classic history only when that folder has no conversation; never overwrite
// another displayed conversation or maintain a second executable path.
func initializeUserConversation(cfg Config) error {
	user := filepath.Join(cfg.ConfigDir, "sessions", "user")
	if err := os.MkdirAll(user, 0700); err != nil {
		return err
	}
	if cfg.InputModeOrDefault() == "realtime" || contextmanager.CurrentSessionID(user) != "" {
		return nil
	}
	backend := filepath.Join(cfg.ConfigDir, "sessions", "backend")
	if contextmanager.CurrentSessionID(backend) == "" {
		return nil
	}
	// The source remains intact; only a fully copied candidate is installed.
	candidate, err := os.MkdirTemp(filepath.Dir(user), ".user-import-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(candidate)
	if err := copyConversationTree(backend, candidate, user); err != nil {
		return err
	}
	if err := os.Remove(user); err != nil {
		return fmt.Errorf("user folder is not empty: %w", err)
	}
	if err := os.Rename(candidate, user); err != nil {
		return err
	}
	if err := syncDir(filepath.Dir(user)); err != nil {
		return err
	}
	// Consolidation follows the history copied into the canonical folder.
	store := newMemoryDocStore(filepath.Join(cfg.ConfigDir, "memory"))
	store.mu.Lock()
	defer store.mu.Unlock()
	data, err := os.ReadFile(filepath.Join(store.dir, "state.json"))
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	var state memoryDocsState
	if err := json.Unmarshal(data, &state); err != nil {
		return err
	}
	if state.Cursors != nil {
		if cursor, ok := state.Cursors[backend]; ok {
			state.Cursors[user] = cursor
		} else {
			delete(state.Cursors, user)
		}
		return writeUserJSON(filepath.Join(store.dir, "state.json"), state)
	}
	return nil
}

func writeUserJSON(path string, value any) error {
	data, err := json.Marshal(value)
	if err != nil {
		return err
	}
	file, err := os.CreateTemp(filepath.Dir(path), ".user-agent-*")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	if err = file.Chmod(0600); err == nil {
		_, err = file.Write(data)
	}
	if err == nil {
		err = file.Sync()
	}
	closeErr := file.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}
	if err := os.Rename(file.Name(), path); err != nil {
		return err
	}
	return syncDir(filepath.Dir(path))
}

func copyConversationTree(source, destination string, installed ...string) error {
	mappedDestination := destination
	if len(installed) > 0 {
		mappedDestination = installed[0]
	}
	if err := os.MkdirAll(destination, 0700); err != nil {
		return err
	}
	info, sourceErr := os.Lstat(source)
	if sourceErr == nil && info.Mode()&os.ModeSymlink != 0 {
		return errors.New("refusing to copy a symlinked conversation root")
	}
	if _, err := os.Stat(source); os.IsNotExist(err) {
		return nil
	} else if err != nil {
		return err
	}
	err := filepath.WalkDir(source, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(source, path)
		if err != nil {
			return err
		}
		if rel == "." {
			return nil
		}
		if entry.Type()&os.ModeSymlink != 0 {
			return fmt.Errorf("conversation contains a symlink: %s", rel)
		}
		target := filepath.Join(destination, rel)
		if entry.IsDir() {
			return os.MkdirAll(target, 0700)
		}
		if !entry.Type().IsRegular() {
			return fmt.Errorf("unsupported conversation file: %s", rel)
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		if strings.HasSuffix(path, ".jsonl") {
			var output bytes.Buffer
			for _, line := range bytes.Split(data, []byte("\n")) {
				if len(bytes.TrimSpace(line)) == 0 {
					continue
				}
				var message messages.Message
				if err := json.Unmarshal(line, &message); err != nil {
					return err
				}
				for i := range message.Attachments {
					message.Attachments[i].FilePath = relocateConversationPath(message.Attachments[i].FilePath, source, mappedDestination)
				}
				for i := range message.ToolResults {
					if meta := message.ToolResults[i].Meta; meta != nil {
						meta.ArtifactPath = relocateConversationPath(meta.ArtifactPath, source, mappedDestination)
					}
				}
				for i := range message.RecoverableToolResults {
					message.RecoverableToolResults[i].ArtifactPath = relocateConversationPath(message.RecoverableToolResults[i].ArtifactPath, source, mappedDestination)
				}
				encoded, err := json.Marshal(message)
				if err != nil {
					return err
				}
				output.Write(encoded)
				output.WriteByte('\n')
			}
			data = output.Bytes()
		}
		return os.WriteFile(target, data, 0600)
	})
	if err != nil {
		return err
	}
	return syncConversationTree(destination)
}

func relocateConversationPath(path, source, destination string) string {
	if strings.HasPrefix(path, source+string(os.PathSeparator)) {
		return destination + strings.TrimPrefix(path, source)
	}
	return path
}

// Provider-private continuation data is valid only in its originating engine.
// Keep the portable messages, tools, evidence and artifacts in a new revision.
func portableUserContext(folder string) error {
	if contextmanager.CurrentSessionID(folder) == "" {
		return nil
	}
	manager, err := contextmanager.LoadContextManagerFromCurrentSession(folder)
	if err != nil {
		return err
	}
	list := manager.CloneMessageList()
	changed := false
	for i := range list {
		item := &list[i]
		if len(item.ResponsesReasoningItems) > 0 || item.ResponsesResponseID != "" || len(item.ResponsesOutputItems) > 0 || item.ResponsesAssistantPhase != "" || len(item.InteractionsSteps) > 0 || len(item.AnthropicThinkingBlocks) > 0 {
			changed = true
			item.ResponsesReasoningItems = nil
			item.ResponsesResponseID = ""
			item.ResponsesOutputItems = nil
			item.ResponsesAssistantPhase = ""
			item.InteractionsSteps = nil
			item.AnthropicThinkingBlocks = nil
		}
	}
	if !changed {
		return nil
	}
	candidate, err := contextmanager.NewContextManagerRevisionFromMessageList(manager, list)
	if err != nil {
		return err
	}
	return manager.Activate(candidate)
}

func (r *Runtime) loadUserConversationID(reset bool) error {
	path := filepath.Join(r.ConfigSnapshot().ConfigDir, "sessions", "user", "conversation.json")
	var value struct {
		ID string `json:"conversation_id"`
	}
	if !reset {
		data, err := os.ReadFile(path)
		if err == nil {
			if err := json.Unmarshal(data, &value); err != nil {
				return err
			}
		} else if !os.IsNotExist(err) {
			return err
		}
	}
	if value.ID == "" {
		value.ID = uuid.NewString()
		if err := writeUserJSON(path, value); err != nil {
			return err
		}
	}
	r.userConfigMu.Lock()
	r.userConversationID = value.ID
	r.userConfigMu.Unlock()
	return nil
}

// Sync copied data and child directory entries before publishing a prepared
// marker. The manifest's directory sync also commits the candidate's name.
func syncConversationTree(root string) error {
	var dirs []string
	err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() {
			dirs = append(dirs, path)
			return nil
		}
		file, err := os.Open(path)
		if err != nil {
			return err
		}
		err = file.Sync()
		closeErr := file.Close()
		if err != nil {
			return err
		}
		return closeErr
	})
	if err != nil {
		return err
	}
	for i := len(dirs) - 1; i >= 0; i-- {
		if err := syncDir(dirs[i]); err != nil {
			return err
		}
	}
	return nil
}
