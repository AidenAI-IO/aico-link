package agent

import (
	"context"
	"crypto/sha256"
	"fmt"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"aico-agent/internal/agent/contextmanager"
	"aico-agent/internal/agent/messages"
	"aico-agent/internal/stream"
)

// Both the web UI and model context may persist a question before the model
// calls recall. The provider's audio transcript may have no request ID.
type recallBoundary struct {
	requestID string
	before    time.Time
	scope     stream.EventScope
}

type recallBoundaryKey struct{}

// WithRecallBoundary excludes the in-progress request from earlier conversation.
func WithRecallBoundary(ctx context.Context, requestID string, before time.Time, scope stream.EventScope) context.Context {
	return context.WithValue(ctx, recallBoundaryKey{}, recallBoundary{requestID: requestID, before: before, scope: scope})
}

// The provider may publish a transcript before the run starts, using an
// audio item ID instead of the request ID. The journal keeps that item ID
// even when a response or turn ID takes precedence as its request ID.
func (b recallBoundary) excludes(row *ConversationMessage) bool {
	if !b.before.IsZero() && !row.Timestamp.Before(b.before) {
		return true
	}
	if id := row.RequestID; id != "" && (id == b.requestID || id == b.scope.TurnID || id == b.scope.RunID) {
		return true
	}
	return b.scope.ItemID != "" && row.ID == "transcript:"+b.scope.ItemID
}

// Revisions retain the original user timestamp and text.
func turnRecallID(m messages.Message) string {
	hash := sha256.Sum256([]byte(m.Content))
	return fmt.Sprintf("turn_%d_%x", m.Timestamp.UnixNano(), hash[:8])
}

type recalledTurns struct {
	query        ChunkRecallQuery
	seen         map[string]bool
	results      []ChunkRecallResult
	turn         ChunkRecallResult
	text         []string
	attachments  []string // Kept apart from text so a long turn cannot cut them off.
	limit        int
	legacyBefore time.Time
}

func (r *recalledTurns) add(sessionID, source string, m messages.Message) {
	if r.turn.SessionID != sessionID || m.Role == messages.MessageRoleUser {
		r.finish()
	}
	if m.Role == messages.MessageRoleUser {
		if source == "user_transcript" && !r.legacyBefore.IsZero() && !m.Timestamp.Before(r.legacyBefore) {
			return
		}
		if m.CompactionSummary || !r.query.includes(m.Timestamp) {
			return
		}
		id := turnRecallID(m)
		if r.seen[id] {
			return
		}
		r.turn = ChunkRecallResult{ChunkID: id, Source: source, SessionID: sessionID, Timestamp: &m.Timestamp}
	}
	if r.turn.ChunkID != "" && strings.TrimSpace(m.Content) != "" {
		r.text = append(r.text, string(m.Role)+": "+strings.TrimSpace(m.Content))
	}
}

func (q ChunkRecallQuery) includes(t time.Time) bool {
	return !t.IsZero() && (q.StartTime == nil || !t.Before(*q.StartTime)) && (q.EndTime == nil || t.Before(*q.EndTime))
}

func (r *recalledTurns) finish() {
	if r.turn.ChunkID == "" {
		return
	}
	hit := r.turn
	text, attachments := strings.Join(r.text, "\n"), r.attachments
	r.turn = ChunkRecallResult{}
	r.text, r.attachments = nil, nil
	if !matchesChunkQuery(chunkIndexEntry{ID: hit.ChunkID, Summary: strings.Join(append([]string{text}, attachments...), "\n")}, r.query) {
		return
	}
	r.seen[hit.ChunkID] = true
	// Keep one extra result for pagination, regardless of revision order.
	i := sort.Search(len(r.results), func(i int) bool { return r.results[i].Timestamp.Before(*hit.Timestamp) })
	if i >= r.limit {
		return
	}
	hit.Summary = strings.Join(append([]string{turnExcerpt(text, r.query)}, attachments...), "\n")
	r.results = append(r.results, ChunkRecallResult{})
	copy(r.results[i+1:], r.results[i:])
	r.results[i] = hit
	if len(r.results) > r.limit {
		r.results = r.results[:r.limit]
	}
}

// Match the whole turn first. For long answers show the matching passage.
func turnExcerpt(text string, q ChunkRecallQuery) string {
	const maxRunes = 1600
	if utf8.RuneCountInString(text) <= maxRunes {
		return text
	}
	lower := strings.ToLower(text)
	for _, terms := range [][]string{q.Tags, q.Entities} {
		for _, term := range terms {
			term = normalizeMemorySearchTerm(term)
			if term == "" {
				continue
			}
			at := strings.Index(lower, term)
			if at < 0 {
				continue
			}
			start := utf8.RuneCountInString(lower[:at]) - maxRunes/4
			if start > 0 {
				return "…" + truncateRunes(string([]rune(text)[start:]), maxRunes-1)
			}
			return truncateRunes(text, maxRunes)
		}
	}
	return truncateRunes(text, maxRunes)
}

type journalText struct {
	role    messages.MessageRole
	content string
	at      time.Time
	paths   []string
}

// Copy only public text and shared paths while holding the journal lock. Sorting, matching,
// and any reads of legacy files run outside the publisher's critical section.
func (s *conversationStore) recallSnapshot(boundary recallBoundary, query ChunkRecallQuery) (string, []journalText, time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var list []journalText
	var first time.Time
	include := false
	for i := range s.messages {
		row := &s.messages[i]
		if row.Type != "user" && row.Type != "assistant" {
			continue
		}
		if row.Type == "user" {
			include = query.includes(row.Timestamp) && !row.IsError
			if first.IsZero() {
				first = row.Timestamp
			}
			if boundary.excludes(row) {
				break
			}
		}
		if !include || row.Status == "streaming" || row.IsError {
			continue
		}
		entry := journalText{role: messages.MessageRole(row.Type), content: row.Content, at: row.Timestamp}
		if row.Type == "user" {
			for _, attachment := range row.Attachments {
				if _, err := sharedRelativePath(attachment.Path); err == nil {
					entry.paths = append(entry.paths, attachment.Path)
				}
			}
		}
		list = append(list, entry)
	}
	return s.sessionID, list, first
}

func (r *recalledTurns) needsTurnLookup() bool {
	for _, id := range r.query.ChunkIDs {
		if strings.HasPrefix(id, "turn_") && !r.seen[id] {
			return true
		}
	}
	return false
}

func (r *recalledTurns) readHistory(ctx context.Context, s *MultiSessionChunkStore) error {
	if s.transcriptFolder == "" {
		return nil
	}
	boundary, _ := ctx.Value(recallBoundaryKey{}).(recallBoundary)
	if journal := s.journal.Load(); journal != nil {
		id, rows, first := journal.recallSnapshot(boundary, r.query)
		for _, row := range rows {
			if err := ctx.Err(); err != nil {
				return err
			}
			r.add(id, "conversation", messages.Message{Role: row.role, Content: row.content, Timestamp: row.at})
			// Keep the turn ID based on the original text, even for older bookmarks.
			if r.turn.ChunkID != "" {
				for _, path := range row.paths {
					r.attachments = append(r.attachments, "user attachment: "+path)
				}
			}
		}
		r.finish()
		// Only revisions predating the presentation journal can add older
		// turns. A full page of newer results cannot be displaced by them.
		if len(r.results) >= r.limit || (len(r.query.ChunkIDs) > 0 && !r.needsTurnLookup()) {
			return nil
		}
		if !first.IsZero() {
			if r.query.StartTime != nil && !r.query.StartTime.Before(first) {
				return nil
			}
			r.legacyBefore = first
		}
	}
	err := contextmanager.VisitConversationText(ctx, s.transcriptFolder, func(id string, m messages.Message) { r.add(id, "user_transcript", m) })
	r.finish()
	return err
}
