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

type userConversationMigration struct {
	Version    int    `json:"version"`
	SourceMode string `json:"source_mode"`
	Candidate  string `json:"candidate,omitempty"`
	Archive    string `json:"archive,omitempty"`
	Stage      string `json:"stage"`
	Active     bool   `json:"active"`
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

// Migration is restartable and never combines conversations by timestamp.
// Originals remain in backend/ and the explicit archive named by the manifest.
func migrateUserConversation(cfg Config) error {
	root := filepath.Join(cfg.ConfigDir, "sessions")
	if err := os.MkdirAll(root, 0700); err != nil {
		return err
	}
	path := filepath.Join(root, ".user-agent-migration.json")
	var state userConversationMigration
	data, err := os.ReadFile(path)
	if err == nil {
		if err := json.Unmarshal(data, &state); err != nil {
			return err
		}
		if state.Version != 1 {
			return errors.New("unsupported User Agent migration version")
		}
	} else if !os.IsNotExist(err) {
		return err
	}
	userFolder := filepath.Join(root, "user")
	if state.Active && state.Stage == "complete" {
		return recordConversationIdentity(userFolder, unifiedUserConversationIdentity)
	}
	if state.Stage != "" && state.Stage != "complete" && state.Stage != "copying" && state.Stage != "prepared" {
		return errors.New("finish the recorded User Agent rollback before enabling the new engine")
	}
	if state.Stage == "" || state.Stage == "complete" {
		state = userConversationMigration{Version: 1, SourceMode: cfg.InputModeOrDefault(), Stage: "copying"}
		if state.SourceMode != "realtime" {
			state.Candidate = ".user-agent-candidate-" + uuid.NewString()
			state.Archive = "user-legacy-" + uuid.NewString()
		}
		if err := writeUserJSON(path, state); err != nil {
			return err
		}
	}
	if state.Candidate != "" {
		// Only generated sibling names may be read from the manifest.
		if filepath.Base(state.Candidate) != state.Candidate || filepath.Base(state.Archive) != state.Archive || !strings.HasPrefix(state.Candidate, ".user-agent-candidate-") || !strings.HasPrefix(state.Archive, "user-legacy-") {
			return errors.New("invalid User Agent migration paths")
		}
		candidate := filepath.Join(root, state.Candidate)
		if state.Stage == "copying" {
			source := filepath.Join(root, "backend")
			if info, err := os.Lstat(source); err == nil && info.Mode()&os.ModeSymlink != 0 {
				return errors.New("refusing to copy a symlinked conversation root")
			} else if err != nil && !os.IsNotExist(err) {
				return err
			}
			if _, err := os.Stat(filepath.Join(source, ".current_session")); err == nil {
				if _, err := recoverPendingBackendRunManager(source, nil); err != nil {
					return err
				}
			} else if !os.IsNotExist(err) {
				return err
			}
			if err := os.RemoveAll(candidate); err != nil {
				return err
			}
			if err := copyConversationTree(source, candidate, userFolder); err != nil {
				return err
			}
			if contextmanager.CurrentSessionID(candidate) != "" {
				if _, err := contextmanager.LoadContextManagerFromCurrentSession(candidate); err != nil {
					return err
				}
			}
			if err := syncConversationTree(candidate); err != nil {
				return err
			}
			state.Stage = "prepared"
			if err := writeUserJSON(path, state); err != nil {
				return err
			}
		}
		if state.Stage == "prepared" {
			if _, err := os.Stat(candidate); err == nil {
				archive := filepath.Join(root, state.Archive)
				if _, err := os.Stat(archive); os.IsNotExist(err) {
					if err := os.Rename(userFolder, archive); err != nil && !os.IsNotExist(err) {
						return err
					}
				} else if err != nil {
					return err
				}
				if err := os.Rename(candidate, userFolder); err != nil {
					return err
				}
			} else if !os.IsNotExist(err) {
				return err
			}
		}
	}
	if state.Candidate != "" {
		if err := syncDir(root); err != nil {
			return err
		}
		if err := relocateUserMemoryCursor(cfg, filepath.Join(root, "backend"), userFolder); err != nil {
			return err
		}
	}
	if err := os.MkdirAll(userFolder, 0700); err != nil {
		return err
	}
	if err := recordConversationIdentity(userFolder, unifiedUserConversationIdentity); err != nil {
		return err
	}
	state.Stage, state.Active = "complete", true
	return writeUserJSON(path, state)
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

// A rollout rollback exports new user turns before selecting the old engine.
// The new store and the replaced legacy store are both kept for recovery.
func rollbackUserConversation(cfg Config) error {
	root := filepath.Join(cfg.ConfigDir, "sessions")
	path := filepath.Join(root, ".user-agent-migration.json")
	data, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	var state userConversationMigration
	if err := json.Unmarshal(data, &state); err != nil {
		return err
	}
	if state.Version != 1 {
		return errors.New("unsupported User Agent migration version")
	}
	if !state.Active && (state.Stage == "copying" || state.Stage == "prepared" || state.Stage == "abandoning") {
		if state.Candidate != "" && (!strings.HasPrefix(state.Candidate, ".user-agent-candidate-") || !strings.HasPrefix(state.Archive, "user-legacy-") || filepath.Base(state.Candidate) != state.Candidate || filepath.Base(state.Archive) != state.Archive) {
			return errors.New("invalid interrupted User Agent migration paths")
		}
		installed := false
		if state.Stage == "prepared" && state.Candidate != "" {
			_, err := os.Stat(filepath.Join(root, state.Candidate))
			if err != nil && !os.IsNotExist(err) {
				return err
			}
			installed = os.IsNotExist(err)
		}
		if installed {
			if _, err := os.Stat(filepath.Join(root, "user")); err != nil {
				return err
			}
			// Installation may have completed before its cursor/manifest commit.
			if err := relocateUserMemoryCursor(cfg, filepath.Join(root, "backend"), filepath.Join(root, "user")); err != nil {
				return err
			}
			state.Active, state.Stage = true, "complete"
		} else {
			if state.Candidate != "" {
				if _, err := os.Stat(filepath.Join(root, "user")); os.IsNotExist(err) {
					if err := os.Rename(filepath.Join(root, state.Archive), filepath.Join(root, "user")); err != nil && !os.IsNotExist(err) {
						return err
					}
				} else if err != nil {
					return err
				}
			}
			state.Stage = "abandoning"
			if err := writeUserJSON(path, state); err != nil {
				return err
			}
			if state.Candidate != "" {
				if err := os.RemoveAll(filepath.Join(root, state.Candidate)); err != nil {
					return err
				}
			}
			if err := syncDir(root); err != nil {
				return err
			}
			return writeUserJSON(path, userConversationMigration{Version: 1, Stage: "complete"})
		}
	}
	if !state.Active {
		return nil
	}
	if cfg.InputModeOrDefault() == "realtime" {
		if err := recordConversationIdentity(filepath.Join(root, "user"), userConversationIdentity(cfg)); err != nil {
			return err
		}
	} else {
		if state.Stage == "complete" {
			state.Stage = "exporting"
			state.Candidate = ".user-agent-export-" + uuid.NewString()
			state.Archive = "backend-legacy-" + uuid.NewString()
			if err := writeUserJSON(path, state); err != nil {
				return err
			}
		}
		if filepath.Base(state.Candidate) != state.Candidate || filepath.Base(state.Archive) != state.Archive || !strings.HasPrefix(state.Candidate, ".user-agent-export-") || !strings.HasPrefix(state.Archive, "backend-legacy-") {
			return errors.New("invalid User Agent rollback paths")
		}
		candidate := filepath.Join(root, state.Candidate)
		if state.Stage == "exporting" {
			if err := os.RemoveAll(candidate); err != nil {
				return err
			}
			if err := copyConversationTree(filepath.Join(root, "user"), candidate, filepath.Join(root, "backend")); err != nil {
				return err
			}
			if contextmanager.CurrentSessionID(candidate) != "" {
				if _, err := contextmanager.LoadContextManagerFromCurrentSession(candidate); err != nil {
					return err
				}
			}
			if err := recordConversationIdentity(candidate, modelConversationIdentity(cfg.Model)); err != nil {
				return err
			}
			if err := syncConversationTree(candidate); err != nil {
				return err
			}
			state.Stage = "export-prepared"
			if err := writeUserJSON(path, state); err != nil {
				return err
			}
		}
		if state.Stage != "export-prepared" {
			return errors.New("User Agent migration must finish before rollback")
		}
		if _, err := os.Stat(candidate); err == nil {
			archive := filepath.Join(root, state.Archive)
			if _, err := os.Stat(archive); os.IsNotExist(err) {
				if err := os.Rename(filepath.Join(root, "backend"), archive); err != nil && !os.IsNotExist(err) {
					return err
				}
			} else if err != nil {
				return err
			}
			if err := os.Rename(candidate, filepath.Join(root, "backend")); err != nil {
				return err
			}
		} else if !os.IsNotExist(err) {
			return err
		}
	}
	if err := syncDir(root); err != nil {
		return err
	}
	if cfg.InputModeOrDefault() != "realtime" {
		if err := relocateUserMemoryCursor(cfg, filepath.Join(root, "user"), filepath.Join(root, "backend")); err != nil {
			return err
		}
	}
	state.Active = false
	state.Stage = "complete"
	return writeUserJSON(path, state)
}

func clearUserConversationArchives(configDir string) error {
	if strings.TrimSpace(configDir) == "" {
		return nil
	}
	folders, err := userConversationArchives(configDir)
	if err != nil {
		return err
	}
	for _, folder := range folders {
		info, err := os.Lstat(folder)
		if err != nil {
			return err
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return errors.New("refusing to clear a symlinked conversation archive")
		}
		if err := contextmanager.ClearAllSessions(folder); err != nil {
			return err
		}
	}
	return nil
}

func userConversationArchives(configDir string) ([]string, error) {
	root := filepath.Join(configDir, "sessions")
	entries, err := os.ReadDir(root)
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var folders []string
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), "user-legacy-") || strings.HasPrefix(entry.Name(), "backend-legacy-") {
			folders = append(folders, filepath.Join(root, entry.Name()))
		}
	}
	return folders, nil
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

// A copied transcript carries its source consolidation watermark. Keeping an
// unrelated destination cursor would skip unconsolidated adopted messages.
func relocateUserMemoryCursor(cfg Config, source, destination string) error {
	store := newMemoryDocStore(filepath.Join(cfg.ConfigDir, "memory"))
	store.consolidateMu.Lock()
	defer store.consolidateMu.Unlock()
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
	if state.Cursors == nil {
		return nil
	}
	if cursor, ok := state.Cursors[source]; ok {
		state.Cursors[destination] = cursor
	} else {
		delete(state.Cursors, destination)
	}
	return writeUserJSON(filepath.Join(store.dir, "state.json"), state)
}
