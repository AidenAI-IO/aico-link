package contextmanager

import "aico-agent/internal/agent/messages"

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
