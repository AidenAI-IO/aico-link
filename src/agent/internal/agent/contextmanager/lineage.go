package contextmanager

import (
	"fmt"
	"path/filepath"
)

func conversationIDForSession(folder, id string) (string, error) {
	if _, err := validateArtifactSessionID(id); err != nil {
		return "", err
	}
	metadata, _, err := loadSessionMetadata(folder, id)
	if err != nil {
		return "", err
	}
	if metadata.ConversationID != "" {
		return metadata.ConversationID, nil
	}
	// Old sessions did not distinguish tasks. Treat the legacy revision chain
	// as one conversation, stopping at a known identity or its root.
	seen := map[string]bool{id: true}
	for metadata.ParentSessionID != "" {
		id = metadata.ParentSessionID
		if _, err := validateArtifactSessionID(id); err != nil || seen[id] {
			return "", fmt.Errorf("invalid session lineage")
		}
		seen[id] = true
		metadata, _, err = loadSessionMetadata(folder, id)
		if err != nil {
			return "", err
		}
		if metadata.ConversationID != "" {
			return metadata.ConversationID, nil
		}
	}
	return id, nil
}

// LatestTaskSession finds the latest activated revision of id's conversation.
// Walking only the current ancestry excludes speculative candidates and roots
// replaced by a history clear. The persisted chain also works after restart.
func (c *ContextManager) LatestTaskSession(id string) (string, error) {
	if c == nil || id == "" {
		return "", fmt.Errorf("task session was cleared or replaced")
	}
	c.operationMu.Lock()
	defer c.operationMu.Unlock()
	if ok, err := c.hasSessionAncestorLocked(id); err != nil {
		return "", err
	} else if !ok {
		return "", fmt.Errorf("task session was cleared or replaced")
	}
	conversationID, err := conversationIDForSession(c.sessionFolder, id)
	if err != nil {
		return "", err
	}
	current := c.currentSession.SessionID()
	seen := map[string]bool{}
	for current != "" {
		if _, err := validateArtifactSessionID(current); err != nil || seen[current] {
			return "", fmt.Errorf("invalid session lineage")
		}
		seen[current] = true
		identity, err := conversationIDForSession(c.sessionFolder, current)
		if err != nil {
			return "", err
		}
		if identity == conversationID {
			return current, nil
		}
		metadata, _, err := loadSessionMetadata(c.sessionFolder, current)
		if err != nil {
			return "", err
		}
		current = metadata.ParentSessionID
	}
	return "", fmt.Errorf("task session was cleared or replaced")
}

// HasSessionAncestor follows activation history using metadata only, including
// task switches. A new root created by clearing history breaks this lineage.
func (c *ContextManager) HasSessionAncestor(id string) (bool, error) {
	if c == nil || id == "" {
		return false, nil
	}
	c.operationMu.Lock()
	defer c.operationMu.Unlock()
	return c.hasSessionAncestorLocked(id)
}

func (c *ContextManager) hasSessionAncestorLocked(id string) (bool, error) {
	if c.currentSession == nil {
		return false, nil
	}
	return hasSessionAncestor(c.sessionFolder, c.currentSession.SessionID(), id)
}

// CurrentSessionHasAncestor checks a persisted conversation without opening
// its transcript or rewriting token snapshots while another Worker runs.
func CurrentSessionHasAncestor(folder, id string) (bool, error) {
	current, err := ReadCurrentSessionID(folder)
	if err != nil {
		return false, err
	}
	return hasSessionAncestor(folder, current, id)
}

func hasSessionAncestor(folder, current, id string) (bool, error) {
	seen := map[string]bool{}
	for current != "" {
		if current == id {
			return true, nil
		}
		if seen[current] || filepath.Base(current) != current || current == "." || current == ".." {
			return false, fmt.Errorf("invalid session lineage")
		}
		seen[current] = true
		metadata, found, err := loadSessionMetadata(folder, current)
		if err != nil {
			return false, err
		}
		if !found {
			return false, nil
		}
		current = metadata.ParentSessionID
	}
	return false, nil
}
