package agent

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"aico-agent/internal/agent/messages"
	"aico-agent/internal/stream"
)

// ConversationMessage belongs to the presentation history, independently of
// model context, compaction, retries and context-session rotation. A draft and
// its final message always update the same ID in the same list position.
type ConversationMessage struct {
	*Card
	Message
	ID       string `json:"id"`
	BeforeID string `json:"before_id,omitempty"`
	Revision uint64 `json:"revision"`
}

type conversationUpdate struct {
	SessionID     string               `json:"session_id"`
	Revision      uint64               `json:"revision"`
	Message       *ConversationMessage `json:"message,omitempty"`
	Reset         bool                 `json:"reset,omitempty"`
	FirstRevision uint64               `json:"first_revision,omitempty"`
}

type conversationStore struct {
	mu                sync.Mutex
	path              string
	appendDisabled    bool
	persistence       *conversationPersistence
	diskSessionID     string
	journalHasSession bool
	recoveryWrites    []conversationWrite
	sessionID         string
	revision          uint64
	messages          []ConversationMessage
	indices           map[string]int
	firstRevisions    map[string]uint64
	active            map[string]string
	completed         map[string]string
	firstReplies      map[string]string
	ignored           map[string]struct{}
	checkpoints       map[string]time.Time
	webDeliveries     map[string]struct{}
	webUnstarted      map[string]string
	directorySyncs    map[string]struct{}
	syncDirectory     func(string) error
	subscribers       map[chan conversationUpdate]struct{}
	onError           func(error)
	// A provider may start its reply before it finalizes the user's audio
	// transcript, and the two carry different IDs. pendingInput is the last
	// committed audio item without a reply yet; inputReplies maps an item to
	// the response that answered it until its transcript arrives.
	pendingInput string
	inputReplies map[string]string
}

func newConversationStore(path string, onError func(error)) *conversationStore {
	store := &conversationStore{
		path: path, sessionID: uuid.NewString(), active: make(map[string]string),
		indices: make(map[string]int), completed: make(map[string]string), ignored: make(map[string]struct{}),
		checkpoints: make(map[string]time.Time), subscribers: make(map[chan conversationUpdate]struct{}), onError: onError,
		firstRevisions: make(map[string]uint64),
		firstReplies:   make(map[string]string),
		inputReplies:   make(map[string]string),
		directorySyncs: make(map[string]struct{}),
		syncDirectory:  syncConversationDirectory,
	}
	store.diskSessionID = store.sessionID
	if path != "" {
		// A previous process may have created the journal directory but
		// stopped before syncing its entry in the configuration directory.
		for dir := filepath.Dir(filepath.Clean(path)); ; dir = filepath.Dir(dir) {
			store.directorySyncs[dir] = struct{}{}
			if filepath.Dir(dir) == dir {
				break
			}
		}
		if err := store.load(); err != nil && !os.IsNotExist(err) {
			store.report(err)
			// Do not append onto a journal with an unreadable middle record.
			store.appendDisabled = true
		}
		if err := store.loadCheckpoints(); err != nil {
			store.report(err)
		}
		// A received revision may be newer than its last disk checkpoint.
		// Change the cursor generation on every restart so reconnecting
		// clients replace stale drafts even if recovery reuses a revision.
		store.persist(conversationUpdate{SessionID: store.sessionID, Revision: store.revision})
		store.persistence = newConversationPersistence(store)
		for _, job := range store.recoveryWrites {
			store.persistence.enqueue(job.record, job.final)
		}
		store.recoveryWrites = nil
	}
	return store
}

func (s *conversationStore) report(err error) {
	if s.onError != nil {
		s.onError(err)
	}
}

func (s *conversationStore) load() error {
	file, err := os.Open(s.path)
	if err != nil {
		return err
	}
	defer file.Close()
	reader := bufio.NewReader(file)
	var offset int64
	for {
		line, readErr := reader.ReadBytes('\n')
		if len(line) == 0 && readErr == io.EOF {
			break
		}
		var record conversationUpdate
		if err := json.Unmarshal(line, &record); err != nil {
			// A crash may leave the last write incomplete. Remove only that
			// uncommitted suffix before any new append, preserving valid rows.
			if readErr == io.EOF {
				return os.Truncate(s.path, offset)
			}
			return fmt.Errorf("read conversation journal: %w", err)
		}
		s.diskSessionID = record.SessionID
		s.journalHasSession = record.SessionID != ""
		s.revision = record.Revision
		if record.Reset {
			s.messages = nil
			s.indices = make(map[string]int)
			s.firstRevisions = make(map[string]uint64)
		}
		if record.Message != nil {
			if _, exists := s.indices[record.Message.ID]; !exists {
				s.firstRevisions[record.Message.ID] = record.FirstRevision
				if record.FirstRevision == 0 {
					s.firstRevisions[record.Message.ID] = record.Revision
				}
			}
			s.put(*record.Message)
		}
		offset += int64(len(line))
		if readErr == io.EOF {
			// The record is valid but has no newline; preserve it and finish
			// its separator so the next write cannot join two JSON objects.
			f, err := os.OpenFile(s.path, os.O_APPEND|os.O_WRONLY, 0600)
			if err != nil {
				return err
			}
			_, err = f.WriteString("\n")
			closeErr := f.Close()
			if err != nil {
				return err
			}
			return closeErr
		}
		if readErr != nil {
			return readErr
		}
	}
	return nil
}

func (s *conversationStore) put(message ConversationMessage) {
	if message.Type == "assistant" && message.RequestID != "" && s.firstReplies[message.RequestID] == "" {
		s.firstReplies[message.RequestID] = message.ID
	}
	if index, ok := s.indices[message.ID]; ok {
		s.messages[index] = message
		return
	}
	index := len(s.messages)
	if message.BeforeID != "" {
		if before, ok := s.indices[message.BeforeID]; ok {
			index = before
		}
	}
	s.messages = append(s.messages, ConversationMessage{})
	copy(s.messages[index+1:], s.messages[index:])
	s.messages[index] = message
	for i := index; i < len(s.messages); i++ {
		s.indices[s.messages[i].ID] = i
	}
}

// durable reports whether a row must reach the disk before persist returns:
// the user's words, and result cards, whose queue event is dropped after that.
func (m *ConversationMessage) durable() bool {
	return m != nil && (m.Type == "user" || m.Card != nil && m.Kind == "result")
}

func (s *conversationStore) persist(record conversationUpdate) bool {
	if s.path == "" {
		return true
	}
	if s.appendDisabled {
		return false
	}
	record.SessionID = s.diskSessionID
	if err := s.makeConversationDirectory(filepath.Dir(s.path)); err != nil {
		s.report(err)
		return false
	}
	data, err := json.Marshal(record)
	if err != nil {
		s.report(err)
		return false
	}
	file, err := os.OpenFile(s.path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		s.report(err)
		return false
	}
	err, healthy := appendConversationRecord(file, append(data, '\n'))
	if err == nil && record.Message.durable() {
		err = file.Sync()
	}
	if !healthy {
		s.appendDisabled = true
	}
	closeErr := file.Close()
	if err != nil {
		s.report(err)
		return false
	} else if closeErr != nil {
		s.report(closeErr)
		s.appendDisabled = true
		return false
	}
	if record.Message.durable() {
		if err := s.syncDirectory(filepath.Dir(s.path)); err != nil {
			s.report(err)
			return false
		}
	}
	return true
}

func syncConversationDirectory(path string) error {
	dir, err := os.Open(path)
	if err != nil {
		return err
	}
	err = dir.Sync()
	return errors.Join(err, dir.Close())
}

// Sync the entries for newly created ancestors as well as the journal's own
// directory. This also covers creation by the initial session-header append.
func (s *conversationStore) makeConversationDirectory(path string) error {
	for dir := filepath.Clean(path); ; dir = filepath.Dir(dir) {
		if _, err := os.Stat(dir); err == nil {
			break
		} else if !os.IsNotExist(err) {
			return err
		}
		s.directorySyncs[filepath.Dir(dir)] = struct{}{}
	}
	if err := os.MkdirAll(path, 0700); err != nil {
		return err
	}
	for dir := range s.directorySyncs {
		if err := s.syncDirectory(dir); err != nil {
			return err
		}
	}
	// Keep the entire set on failure, even though MkdirAll succeeded and
	// later retries now find existing directories.
	clear(s.directorySyncs)
	return nil
}

type conversationJournalWriter interface {
	io.Writer
	Stat() (os.FileInfo, error)
	Truncate(int64) error
}

// Roll back a partial append before a later record can join its JSON suffix.
// A failed rollback disables further appends until an explicit clear repairs it.
func appendConversationRecord(file conversationJournalWriter, data []byte) (error, bool) {
	info, err := file.Stat()
	if err != nil {
		return err, false
	}
	n, err := file.Write(data)
	if err == nil && n != len(data) {
		err = io.ErrShortWrite
	}
	if err != nil {
		if rollbackErr := file.Truncate(info.Size()); rollbackErr != nil {
			return errors.Join(err, rollbackErr), false
		}
	}
	return err, true
}

func (s *conversationStore) checkpointPath(id string) string {
	return filepath.Join(s.path+".pending", fmt.Sprintf("%x.json", sha256.Sum256([]byte(id))))
}

func (s *conversationStore) removeCheckpoint(id string) {
	if s.path != "" {
		_ = os.Remove(s.checkpointPath(id))
	}
}

func (s *conversationStore) checkpoint(record conversationUpdate) bool {
	if s.path == "" || record.Message == nil {
		return true
	}
	record.SessionID = s.diskSessionID
	path := s.checkpointPath(record.Message.ID)
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		s.report(err)
		return false
	}
	file, err := os.CreateTemp(filepath.Dir(path), ".checkpoint-*")
	if err != nil {
		s.report(err)
		return false
	}
	defer os.Remove(file.Name())
	err = json.NewEncoder(file).Encode(record)
	closeErr := file.Close()
	if err != nil {
		s.report(err)
		return false
	}
	if closeErr != nil {
		s.report(closeErr)
		return false
	}
	if err := os.Rename(file.Name(), path); err != nil {
		s.report(err)
		return false
	}
	return true
}

func (s *conversationStore) loadCheckpoints() error {
	entries, err := os.ReadDir(s.path + ".pending")
	if os.IsNotExist(err) {
		err = nil
	}
	if err != nil {
		return err
	}
	var failures []error
	recovered := make(map[string]bool)
	var records []conversationUpdate
	sessions := make(map[string]struct{})
	for _, entry := range entries {
		if !strings.HasSuffix(entry.Name(), ".json") {
			continue
		}
		data, err := os.ReadFile(filepath.Join(s.path+".pending", entry.Name()))
		if err != nil {
			failures = append(failures, err)
			continue
		}
		var record conversationUpdate
		if err := json.Unmarshal(data, &record); err != nil {
			failures = append(failures, err)
			continue
		}
		if record.Message == nil || record.SessionID == "" || (s.journalHasSession && record.SessionID != s.diskSessionID) {
			continue
		}
		if record.FirstRevision == 0 {
			record.FirstRevision = record.Revision
		}
		records = append(records, record)
		sessions[record.SessionID] = struct{}{}
	}
	if !s.journalHasSession {
		// A failed first header leaves an empty journal, but its checkpoints
		// still carry the generation. Clear always commits a reset header, so
		// only an unambiguous checkpoint generation may seed an empty journal.
		if len(sessions) > 1 {
			return errors.Join(append(failures, errors.New("ambiguous checkpoint sessions without a journal header"))...)
		}
		for session := range sessions {
			s.diskSessionID = session
		}
	}
	// Orphan checkpoints can be the only durable copy after a first append
	// failed. Recover their original insertion order, not filename order.
	sort.Slice(records, func(i, j int) bool { return records[i].FirstRevision < records[j].FirstRevision })
	for _, record := range records {
		if index, ok := s.indices[record.Message.ID]; !ok || s.messages[index].Revision < record.Message.Revision {
			if !ok {
				s.firstRevisions[record.Message.ID] = record.FirstRevision
			}
			s.put(*record.Message)
			s.revision = max(s.revision, record.Revision)
			recovered[record.Message.ID] = true
		}
	}
	// A daemon restart ends its streams. Keep their received text under the
	// same IDs and mark them interrupted rather than reviving stale drafts.
	for _, message := range append([]ConversationMessage(nil), s.messages...) {
		if message.Card != nil && message.Kind == "task" && (message.Status == "queued" || message.Status == "running" || message.Status == "cancelling") {
			// Worker executions do not survive a restart. A pending finish can still replace this snapshot.
			message.Status = "interrupted"
			s.publish(message, true)
		} else if message.Status == "streaming" || recovered[message.ID] {
			if message.Status == "streaming" {
				message.Status = "interrupted"
			}
			s.publish(message, true)
		}
	}
	return errors.Join(failures...)
}

func (s *conversationStore) publish(message ConversationMessage, final bool) {
	s.revision++
	message.Revision = s.revision
	index, exists := s.indices[message.ID]
	if !exists {
		s.firstRevisions[message.ID] = s.revision
	}
	if exists {
		message.Timestamp = s.messages[index].Timestamp
	}
	if message.Timestamp.IsZero() {
		message.Timestamp = time.Now().UTC()
	}
	s.put(message)
	record := conversationUpdate{SessionID: s.sessionID, Revision: s.revision, FirstRevision: s.firstRevisions[message.ID], Message: &message}
	// Queue complete messages immediately and checkpoint partial text at most
	// once a second. Normal event observation never performs disk I/O.
	if final || !exists || time.Since(s.checkpoints[message.ID]) >= time.Second {
		if s.persistence != nil {
			s.persistence.enqueue(record, final)
		} else if final || !exists {
			persisted := s.persist(record)
			if !persisted && s.path != "" {
				s.checkpoint(record)
				s.recoveryWrites = append(s.recoveryWrites, conversationWrite{record, final})
			}
			if persisted && final && s.path != "" {
				_ = os.Remove(s.checkpointPath(message.ID))
			}
		} else {
			s.checkpoint(record)
		}
		s.checkpoints[message.ID] = time.Now()
	}
	for channel := range s.subscribers {
		select {
		case channel <- record:
		default:
			delete(s.subscribers, channel)
			close(channel)
		}
	}
}

// flush waits until every row published so far is on disk.
func (s *conversationStore) flush(timeout time.Duration) error {
	if s.persistence == nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	return s.persistence.flush(ctx)
}

func (s *conversationStore) draft(requestID string, source string) ConversationMessage {
	if id := s.active[requestID]; id != "" {
		if index, ok := s.indices[id]; ok {
			return s.messages[index]
		}
	}
	delete(s.completed, requestID)
	message := ConversationMessage{ID: uuid.NewString(), Message: Message{Type: "assistant", RequestID: requestID, Source: source, Status: "streaming", Timestamp: time.Now().UTC()}}
	s.active[requestID] = message.ID
	return message
}

func (s *conversationStore) appendMessage(message Message) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.appendMessageLocked(message)
}

// Chat completion follows semantic delivery. Never append the aggregate reply
// over segments already presented around a tool call.
func (s *conversationStore) appendMissingRealtimeReply(message Message) {
	if message.RequestID == "" || strings.TrimSpace(message.Content) == "" {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.firstReplies[message.RequestID] == "" {
		message.Source = "voice"
		s.appendMessageLocked(message)
	}
}

func (s *conversationStore) appendMessageLocked(message Message) {
	requestID := message.RequestID
	if requestID == "" {
		requestID = message.EpisodeID
	}
	if _, ignored := s.ignored[requestID]; ignored {
		return
	}
	if message.Type == "user" {
		if _, unstarted := s.webUnstarted[requestID]; unstarted {
			if _, exists := s.indices["user:"+requestID]; exists {
				// A retry resumes the previously published input after a failed
				// acceptance barrier instead of adding a second user row.
				return
			}
		}
	}
	if message.Type == "assistant" {
		var draft ConversationMessage
		if index, exists := s.indices[s.completed[requestID]]; requestID != "" && exists && s.active[requestID] == "" &&
			message.Status != "streaming" && strings.TrimSpace(s.messages[index].Content) == strings.TrimSpace(message.Content) {
			draft = s.messages[index]
		} else {
			draft = s.draft(requestID, message.Source)
		}
		if message.Content != "" && (draft.Content == "" || strings.TrimSpace(draft.Content) != strings.TrimSpace(message.Content)) {
			draft.Content = message.Content
		}
		if message.ReasoningContent != "" {
			draft.ReasoningContent = message.ReasoningContent
		}
		if message.Source != "" {
			draft.Source = message.Source
		}
		if message.EpisodeID != "" {
			draft.EpisodeID = message.EpisodeID
		}
		if message.Role != "" {
			draft.Role = message.Role
		}
		draft.SpeechEligible = draft.SpeechEligible || message.SpeechEligible
		if message.Usage != nil {
			draft.Usage = message.Usage
		}
		if message.AudioFile != "" {
			draft.AudioFile, draft.AudioDurationMs = message.AudioFile, message.AudioDurationMs
		}
		if message.Attachments != nil {
			draft.Attachments = message.Attachments
		}
		draft.Status = message.Status
		s.publish(draft, message.Status != "streaming")
		if message.Status != "streaming" {
			delete(s.active, requestID)
			s.completed[requestID] = draft.ID
		}
		return
	}
	if message.Type == "tool_call" {
		delete(s.completed, requestID)
		if message.Content != "" || message.ReasoningContent != "" || s.active[requestID] != "" {
			draft := s.draft(requestID, message.Source)
			if message.Content != "" {
				draft.Content = message.Content
			}
			if message.ReasoningContent != "" {
				draft.ReasoningContent = message.ReasoningContent
			}
			draft.Usage = message.Usage
			draft.Status = ""
			s.publish(draft, true)
			delete(s.active, requestID)
			// A provider may finalize the segment's text after the call:
			// Qwen sends a reply's audio transcript when the response ends.
			// That final completes this row instead of adding another.
			s.completed[requestID] = draft.ID
		}
	}
	if message.Type == "user" && s.active[requestID] != "" {
		// A delivered steer closes the current prose segment. Later text is a
		// new segment below that input, not a rewrite of the previous reply.
		draft := s.draft(requestID, message.Source)
		draft.Status = ""
		s.publish(draft, true)
		delete(s.active, requestID)
		delete(s.completed, requestID)
	}
	id := uuid.NewString()
	if message.Type == "user" && requestID != "" {
		if _, exists := s.indices["user:"+requestID]; !exists {
			id = "user:" + requestID
		}
	}
	s.publish(ConversationMessage{ID: id, Message: message}, true)
}

func eventString(payload map[string]json.RawMessage, names ...string) string {
	for _, name := range names {
		var value string
		if json.Unmarshal(payload[name], &value) == nil && value != "" {
			return value
		}
	}
	return ""
}

// transcriptEventHasText reports whether a final user transcript carries speech.
func transcriptEventHasText(event stream.Event) bool {
	data, err := json.Marshal(event.Payload)
	if err != nil {
		return false
	}
	var payload map[string]json.RawMessage
	if json.Unmarshal(data, &payload) != nil {
		return false
	}
	return strings.TrimSpace(eventString(payload, "text", "Text", "content", "Content")) != ""
}

func (s *conversationStore) observe(event stream.Event) {
	data, err := json.Marshal(event.Payload)
	if err != nil {
		return
	}
	var payload map[string]json.RawMessage
	if json.Unmarshal(data, &payload) != nil {
		return
	}
	requestID := event.TurnID
	if requestID == "" {
		requestID = event.RunID
	}
	if requestID == "" {
		requestID = event.ResponseID
	}
	if requestID == "" {
		requestID = event.ItemID
	}
	source := ""
	if event.Origin == "realtimevoice" || event.Origin == "classic" {
		source = "voice"
	}
	text := eventString(payload, "text", "Text", "content", "Content", "reasoning_content", "ReasoningContent", "output")
	if event.Origin == "realtimevoice" && string(payload["LateTranscript"]) == "true" &&
		(event.Kind == stream.EventTextDelta || event.Kind == stream.EventTextFinal) {
		// No further terminal will close a draft. Persist each revision as complete,
		// including replies whose first text arrived after the terminal.
		s.mu.Lock()
		defer s.mu.Unlock()
		if _, ignored := s.ignored[requestID]; ignored || requestID == "" || text == "" || s.active[requestID] != "" {
			return
		}
		if index, ok := s.indices[s.completed[requestID]]; ok {
			message := s.messages[index]
			// Late text is always a chunk, even when it repeats the reply's start.
			message.Content += text
			s.publish(message, true)
		} else {
			s.appendMessageLocked(Message{Type: "assistant", RequestID: requestID, Content: text, Source: source, Timestamp: event.ReceivedAt})
		}
		return
	}
	switch event.Kind {
	case stream.EventTextDelta, stream.EventReasoningDelta, stream.EventReasoningReset:
		if requestID == "" {
			return
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		if _, ignored := s.ignored[requestID]; ignored {
			return
		}
		if (event.Kind == stream.EventReasoningReset && s.active[requestID] == "") || (event.Kind != stream.EventReasoningReset && text == "") {
			return
		}
		draft := s.draft(requestID, source)
		switch event.Kind {
		case stream.EventTextDelta:
			draft.Content += text
		case stream.EventReasoningDelta:
			draft.ReasoningContent += text
		case stream.EventReasoningReset:
			draft.ReasoningContent = ""
		}
		s.publish(draft, false)
	case stream.EventStateUpdated:
		var message Message
		if json.Unmarshal(data, &message) == nil && (message.Type == "state" || message.Type == "notice") {
			s.appendMessage(message)
		}
	case stream.EventTurnCommitted:
		if event.ItemID == "" {
			return
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		s.pendingInput = event.ItemID
	case stream.EventResponseStarted:
		if event.ResponseID == "" {
			return
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.pendingInput != "" {
			s.inputReplies[s.pendingInput] = event.ResponseID
			s.pendingInput = ""
		}
	case stream.EventTranscriptFinal:
		s.mu.Lock()
		defer s.mu.Unlock()
		reply := s.inputReplies[event.ItemID]
		delete(s.inputReplies, event.ItemID)
		if s.pendingInput == event.ItemID {
			// The transcript arrived before any reply, so the next response
			// is appended after it in order and needs no anchor.
			s.pendingInput = ""
		}
		if strings.TrimSpace(text) == "" {
			return
		}
		if _, ignored := s.ignored[requestID]; ignored {
			return
		}
		id := event.ItemID
		if id == "" {
			id = event.EventID
		}
		before := s.firstReplies[requestID]
		// Providers may finalize the user's transcript after starting their
		// reply. Use the response ID when present to anchor the input above it.
		if before == "" && event.ResponseID != "" {
			before = s.firstReplies[event.ResponseID]
		}
		// Otherwise use the response that started after this audio item was
		// committed (Qwen sends the transcript with the item ID only).
		if before == "" && reply != "" {
			before = s.firstReplies[reply]
		}
		s.publish(ConversationMessage{ID: "transcript:" + id, BeforeID: before, Message: Message{Type: "user", RequestID: requestID, Content: text, Source: "voice", Timestamp: event.ReceivedAt}}, true)
	case stream.EventTextFinal:
		// Runtime finals also pass through publishMessage with usage/audio
		// metadata. Realtime foreground speech has only the semantic path.
		if event.Origin == "realtimevoice" {
			s.appendMessage(Message{Type: "assistant", RequestID: requestID, Content: text, Source: source, Timestamp: event.ReceivedAt})
		}
	case stream.EventToolCallReady, stream.EventToolCompleted, stream.EventToolFailed:
		if event.Origin != "realtimevoice" {
			return
		}
		kind := "tool_call"
		if event.Kind != stream.EventToolCallReady {
			kind = "tool_result"
		}
		s.appendMessage(Message{Type: kind, RequestID: requestID, ToolCallID: event.CallID, ToolName: eventString(payload, "Name", "name", "ToolName", "tool_name", "tool"), ToolInput: eventString(payload, "Arguments", "arguments"), Content: text, IsError: event.Kind == stream.EventToolFailed, Source: source, Timestamp: event.ReceivedAt})
	case stream.EventRunTerminal, stream.EventResponseTerminal, stream.EventSessionClosed, stream.EventStreamDiscontinuity:
		if event.Kind == stream.EventStreamDiscontinuity && requestID == "" {
			return
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		if event.Kind == stream.EventSessionClosed {
			s.pendingInput = ""
			s.inputReplies = make(map[string]string)
		}
		for request, id := range s.active {
			if requestID != "" && request != requestID {
				continue
			}
			if index, ok := s.indices[id]; ok {
				message := s.messages[index]
				message.Status = ""
				if state := eventString(payload, "state", "Status", "status"); state == "cancelled" || state == "failed" || event.Kind == stream.EventSessionClosed || event.Kind == stream.EventStreamDiscontinuity {
					message.Status = "interrupted"
				}
				s.publish(message, true)
				s.completed[request] = id
			}
			delete(s.active, request)
		}
	case stream.EventUsageUpdated:
		if event.Origin != "realtimevoice" {
			return
		}
		var value struct {
			Usage struct{ InputTokens, OutputTokens, TotalTokens int }
		}
		if json.Unmarshal(data, &value) != nil {
			return
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		id := s.active[requestID]
		if id == "" {
			id = s.completed[requestID]
		}
		if index, ok := s.indices[id]; ok {
			message := s.messages[index]
			message.Usage = &messages.Usage{InputTokens: value.Usage.InputTokens, OutputTokens: value.Usage.OutputTokens, TotalTokens: value.Usage.TotalTokens}
			s.publish(message, message.Status != "streaming")
		}
	}
}
