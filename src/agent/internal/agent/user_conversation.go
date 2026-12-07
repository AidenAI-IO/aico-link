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

// The import marker survives installation until the captured memory cursor is
// transferred. Background readers start only after this recovery completes.
type userConversationImport struct {
	Candidate string `json:"candidate"`
	SessionID string `json:"session_id"`
	Cursor    string `json:"cursor,omitempty"`
	HasCursor bool   `json:"has_cursor"`
}

func initializeUserConversation(cfg Config) error {
	root := filepath.Join(cfg.ConfigDir, "sessions")
	if err := os.MkdirAll(root, 0700); err != nil {
		return err
	}
	marker := filepath.Join(root, ".user-import.json")
	if info, err := os.Lstat(marker); err == nil && !info.Mode().IsRegular() {
		return errors.New("invalid User Agent import marker file")
	} else if err != nil && !os.IsNotExist(err) {
		return err
	}
	data, err := os.ReadFile(marker)
	if err == nil {
		var stage userConversationImport
		if err := json.Unmarshal(data, &stage); err != nil {
			return err
		}
		if err := finishUserConversationImport(cfg, stage); err != nil {
			return err
		}
	} else if !os.IsNotExist(err) {
		return err
	}
	if err := clearUserImportFiles(cfg.ConfigDir); err != nil {
		return err
	}
	user := filepath.Join(root, "user")
	if err := os.MkdirAll(user, 0700); err != nil {
		return err
	}
	if cfg.InputModeOrDefault() == "realtime" || contextmanager.CurrentSessionID(user) != "" {
		return nil
	}
	backend := filepath.Join(root, "backend")
	sessionID := contextmanager.CurrentSessionID(backend)
	if sessionID == "" {
		return nil
	}
	metadata, err := userConversationMetadata(user)
	if err != nil {
		return err
	}
	candidate, err := os.MkdirTemp(root, ".user-import-")
	if err != nil {
		return err
	}
	// Once the marker is durable, recovery owns the candidate.
	staged := false
	defer func() {
		if !staged {
			_ = os.RemoveAll(candidate)
		}
	}()
	if err := copyConversationTree(backend, candidate, user); err != nil {
		return err
	}
	for name, value := range metadata {
		if err := os.WriteFile(filepath.Join(candidate, name), value, 0600); err != nil {
			return err
		}
	}
	if err := syncConversationTree(candidate); err != nil {
		return err
	}
	stage := userConversationImport{Candidate: filepath.Base(candidate), SessionID: sessionID}
	store := newMemoryDocStore(filepath.Join(cfg.ConfigDir, "memory"))
	store.mu.Lock()
	stateData, err := os.ReadFile(filepath.Join(store.dir, "state.json"))
	store.mu.Unlock()
	if err == nil {
		var state memoryDocsState
		if err := json.Unmarshal(stateData, &state); err != nil {
			return err
		}
		stage.Cursor, stage.HasCursor = state.Cursors[backend]
	} else if !os.IsNotExist(err) {
		return err
	}
	staged = true
	if err := writeUserJSON(marker, stage); err != nil {
		return err
	}
	return finishUserConversationImport(cfg, stage)
}

// A realtime startup can create identity metadata before its first transcript.
// Preserve that identity when Classic subsequently imports the old history.
func userConversationMetadata(folder string) (map[string][]byte, error) {
	values := make(map[string][]byte)
	if info, err := os.Lstat(folder); err == nil && (!info.IsDir() || info.Mode()&os.ModeSymlink != 0) {
		return nil, errors.New("invalid User Agent conversation folder")
	} else if err != nil && !os.IsNotExist(err) {
		return nil, err
	}
	entries, err := os.ReadDir(folder)
	if os.IsNotExist(err) {
		return values, nil
	}
	if err != nil {
		return nil, err
	}
	for _, entry := range entries {
		if !entry.Type().IsRegular() || (entry.Name() != "conversation.json" && entry.Name() != ".conversation_identity") {
			return nil, fmt.Errorf("user folder contains conversation data: %s", entry.Name())
		}
		value, err := os.ReadFile(filepath.Join(folder, entry.Name()))
		if err != nil {
			return nil, err
		}
		values[entry.Name()] = value
	}
	return values, nil
}

func finishUserConversationImport(cfg Config, stage userConversationImport) error {
	root := filepath.Join(cfg.ConfigDir, "sessions")
	user := filepath.Join(root, "user")
	if filepath.Base(stage.Candidate) != stage.Candidate || !strings.HasPrefix(stage.Candidate, ".user-import-") || stage.SessionID == "" {
		return errors.New("invalid User Agent import marker")
	}
	current := contextmanager.CurrentSessionID(user)
	if current != stage.SessionID {
		if current != "" {
			return errors.New("User Agent conversation changed during import")
		}
		candidate := filepath.Join(root, stage.Candidate)
		info, err := os.Lstat(candidate)
		if err != nil {
			return err
		}
		if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
			return errors.New("invalid import candidate")
		}
		if contextmanager.CurrentSessionID(candidate) != stage.SessionID {
			return errors.New("import candidate session does not match marker")
		}
		metadata, err := userConversationMetadata(user)
		if err != nil {
			return err
		}
		for name := range metadata {
			if err := os.Remove(filepath.Join(user, name)); err != nil {
				return err
			}
		}
		if err := os.Remove(user); err != nil && !os.IsNotExist(err) {
			return err
		}
		if err := os.Rename(candidate, user); err != nil {
			return err
		}
		if err := syncDir(root); err != nil {
			return err
		}
	}
	store := newMemoryDocStore(filepath.Join(cfg.ConfigDir, "memory"))
	store.mu.Lock()
	defer store.mu.Unlock()
	statePath := filepath.Join(store.dir, "state.json")
	data, err := os.ReadFile(statePath)
	if err == nil {
		var state memoryDocsState
		if err := json.Unmarshal(data, &state); err != nil {
			return err
		}
		if stage.HasCursor {
			if state.Cursors == nil {
				state.Cursors = make(map[string]string)
			}
			state.Cursors[user] = stage.Cursor
		} else {
			delete(state.Cursors, user)
		}
		if err := writeUserJSON(statePath, state); err != nil {
			return err
		}
	} else if !os.IsNotExist(err) {
		return err
	}
	if err := os.Remove(filepath.Join(root, ".user-import.json")); err != nil {
		return err
	}
	return syncDir(root)
}

// Remove only private import staging paths, without following symlinks. This
// also runs before history deletion so a restart cannot restore cleared data.
func clearUserImportFiles(configDir string) error {
	if strings.TrimSpace(configDir) == "" {
		return nil
	}
	root := filepath.Join(configDir, "sessions")
	entries, err := os.ReadDir(root)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if entry.Name() != ".user-import.json" && !strings.HasPrefix(entry.Name(), ".user-import-") {
			continue
		}
		if entry.Type()&os.ModeSymlink != 0 {
			return errors.New("refusing symlinked User Agent import staging path")
		}
		if err := os.RemoveAll(filepath.Join(root, entry.Name())); err != nil {
			return err
		}
	}
	return syncDir(root)
}

// Install a fully copied scheduled context; a failed copy never exposes a
// .current_session in the permanent Worker directory.
func installConversationCopy(source, destination string) error {
	candidate, err := os.MkdirTemp(filepath.Dir(destination), ".worker-import-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(candidate)
	if err := copyConversationTree(source, candidate, destination); err != nil {
		return err
	}
	if err := os.Remove(destination); err != nil && !os.IsNotExist(err) {
		return err
	}
	if err := os.Rename(candidate, destination); err != nil {
		return err
	}
	return syncDir(filepath.Dir(destination))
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
