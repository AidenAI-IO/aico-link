package agent

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"time"
)

type conversationPage struct {
	SessionID string                `json:"session_id"`
	Revision  uint64                `json:"revision"`
	Total     int                   `json:"total"`
	Start     int                   `json:"start"`
	End       int                   `json:"end"`
	HasMore   bool                  `json:"has_more"`
	Reset     bool                  `json:"reset,omitempty"`
	Changes   bool                  `json:"changes,omitempty"`
	Messages  []ConversationMessage `json:"messages"`
}

func (s *Server) rawConversation() *conversationStore {
	s.conversationOnce.Do(func() {
		path := ""
		if s.runtime != nil && s.runtime.ConfigSnapshot().ConfigDir != "" {
			path = filepath.Join(s.runtime.ConfigSnapshot().ConfigDir, "conversation", "messages.jsonl")
		}
		s.conversation = newConversationStore(path, func(err error) {
			if s.logger != nil {
				s.logger.Error("Conversation journal: %v", err)
			}
		})
	})
	return s.conversation
}

func (s *Server) handleConversation(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	query, _, err := parseHistoryPageQuery(r.URL.Query())
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	var since uint64
	hasSince := r.URL.Query().Has("since")
	beforeID := r.URL.Query().Get("before_id")
	if beforeID != "" && (query.HasBefore || query.HasAfter || hasSince) {
		http.Error(w, "invalid conversation cursor", http.StatusBadRequest)
		return
	}
	if hasSince {
		since, err = strconv.ParseUint(r.URL.Query().Get("since"), 10, 64)
		if err != nil || query.HasBefore || query.HasAfter {
			http.Error(w, "invalid conversation cursor", http.StatusBadRequest)
			return
		}
	}
	store := s.rawConversation()
	store.mu.Lock()
	page := conversationPage{SessionID: store.sessionID, Revision: store.revision, Total: len(store.messages), Messages: []ConversationMessage{}}
	if beforeID != "" {
		if index, ok := store.indices[beforeID]; ok && query.SessionID == store.sessionID {
			query.Before, query.HasBefore = index, true
		} else {
			page.Reset = true
		}
	}
	if hasSince && query.SessionID == store.sessionID && since <= store.revision {
		page.Changes = true
		for _, message := range store.messages {
			if message.Revision > since {
				page.Messages = append(page.Messages, message)
				if len(page.Messages) > historyPageMaxLimit {
					break
				}
			}
		}
		if len(page.Messages) > historyPageMaxLimit {
			page.Changes, page.Reset, page.Messages = false, true, nil
		}
	} else if hasSince {
		page.Reset = true
	}
	if !page.Changes {
		start, end, reset := query.selectRange(store.sessionID, len(store.messages))
		page.Start, page.End, page.HasMore, page.Reset = start, end, start > 0, page.Reset || reset
		page.Messages = append([]ConversationMessage{}, store.messages[start:end]...)
	}
	store.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	json.NewEncoder(w).Encode(page)
}

// The subscription is registered before the connected watermark is read.
// A client fetches changes on connection to cover any initial/reconnect gap.
func (s *Server) handleConversationEvents(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	flusher, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "Streaming unavailable", http.StatusInternalServerError)
		return
	}
	store := s.rawConversation()
	channel := make(chan conversationUpdate, 32)
	store.mu.Lock()
	store.subscribers[channel] = struct{}{}
	connected := conversationUpdate{SessionID: store.sessionID, Revision: store.revision}
	store.mu.Unlock()
	defer func() {
		store.mu.Lock()
		if _, ok := store.subscribers[channel]; ok {
			delete(store.subscribers, channel)
			close(channel)
		}
		store.mu.Unlock()
	}()
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("X-Accel-Buffering", "no")
	write := func(update conversationUpdate) bool {
		data, err := json.Marshal(update)
		if err != nil {
			return false
		}
		_, err = fmt.Fprintf(w, "data: %s\n\n", data)
		if err != nil {
			return false
		}
		flusher.Flush()
		return true
	}
	if !write(connected) {
		return
	}
	heartbeat := time.NewTicker(15 * time.Second)
	defer heartbeat.Stop()
	for {
		select {
		case <-r.Context().Done():
			return
		case update, open := <-channel:
			if !open || !write(update) {
				return
			}
		case <-heartbeat.C:
			if _, err := fmt.Fprint(w, ": heartbeat\n\n"); err != nil {
				return
			}
			flusher.Flush()
		}
	}
}

func (s *conversationStore) reset() error {
	if s.persistence != nil {
		s.persistence.disk.Lock()
		defer s.persistence.disk.Unlock()
	}
	newSession := createRequestID()
	record := conversationUpdate{SessionID: newSession, Reset: true, ClearedAt: time.Now().UTC()}
	var cleanupErr error
	if s.path != "" {
		if err := s.makeConversationDirectory(filepath.Dir(s.path)); err != nil {
			return err
		}
		file, err := os.CreateTemp(filepath.Dir(s.path), ".conversation-clear-*")
		if err != nil {
			return err
		}
		name := file.Name()
		defer os.Remove(name)
		writeErr := json.NewEncoder(file).Encode(record)
		closeErr := file.Close()
		if writeErr != nil {
			return writeErr
		}
		if closeErr != nil {
			return closeErr
		}
		if err := os.Rename(name, s.path); err != nil {
			return err
		}
		s.appendDisabled = false
		// Complete the in-memory reset even if checkpoint cleanup fails: the
		// journal replacement already committed this session. Report the
		// cleanup error after notifying clients so the caller can retry it.
		cleanupErr = os.RemoveAll(s.path + ".pending")
	}
	// Disk replacement is serialized with the writer, but normal event
	// observation stays available until the new generation is committed here.
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, message := range s.messages {
		if message.RequestID != "" {
			s.ignored[message.RequestID] = struct{}{}
		}
	}
	for requestID := range s.active {
		if requestID != "" {
			s.ignored[requestID] = struct{}{}
		}
	}
	s.sessionID, s.revision, s.messages = newSession, 0, nil
	s.diskSessionID = newSession
	s.clearedAt = record.ClearedAt
	if s.persistence != nil {
		s.persistence.sessionID = newSession
		s.persistence.journaled = make(map[string]bool)
		s.persistence.checkpointed = make(map[string]uint64)
		s.persistence.mu.Lock()
		s.persistence.pending = nil
		s.persistence.enqueued++
		s.persistence.mu.Unlock()
	}
	s.indices = make(map[string]int)
	s.firstRevisions = make(map[string]uint64)
	s.active = make(map[string]string)
	s.completed = make(map[string]string)
	s.firstReplies = make(map[string]string)
	s.webUnstarted = nil
	s.checkpoints = make(map[string]time.Time)
	for channel := range s.subscribers {
		select {
		case channel <- record:
		default:
			delete(s.subscribers, channel)
			close(channel)
		}
	}
	return cleanupErr
}
