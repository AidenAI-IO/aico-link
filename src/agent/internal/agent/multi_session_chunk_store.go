package agent

import (
	"context"
	"fmt"
	"math"
	"path/filepath"
	"sort"
	"sync/atomic"
	"time"

	"aico-agent/internal/agent/contextmanager"
	"aico-agent/internal/agent/messages"
	"aico-agent/internal/logging"
)

// MultiSessionChunkStore searches conversation archives in the supplied session roots.
type MultiSessionChunkStore struct {
	sessionFolders   []string
	transcriptFolder string
	journal          atomic.Pointer[conversationStore]
}

// NewMultiSessionChunkStore creates a store that can search chunks from all sessions.
func NewMultiSessionChunkStore(sessionFolders ...string) *MultiSessionChunkStore {
	return &MultiSessionChunkStore{sessionFolders: sessionFolders}
}

type chunkRecallPage struct {
	Results    []ChunkRecallResult `json:"results"`
	HasMore    bool                `json:"has_more"`
	NextOffset int                 `json:"next_offset,omitempty"`
	Partial    bool                `json:"partial,omitempty"`
}

func (s *MultiSessionChunkStore) RecallChunks(ctx context.Context, query ChunkRecallQuery) ([]ChunkRecallResult, error) {
	page, err := s.recallPage(ctx, query)
	return page.Results, err
}

func (s *MultiSessionChunkStore) recallPage(ctx context.Context, query ChunkRecallQuery) (chunkRecallPage, error) {
	page := chunkRecallPage{Results: []ChunkRecallResult{}}
	if len(query.ChunkIDs) > 0 {
		query.StartTime, query.EndTime = nil, nil
	}
	if query.StartTime != nil && query.EndTime != nil && !query.StartTime.Before(*query.EndTime) {
		return page, fmt.Errorf("end_time must follow start_time")
	}
	if query.Limit <= 0 {
		query.Limit = max(8, len(query.ChunkIDs))
	}
	query.Limit = min(query.Limit, historyPageMaxLimit)
	if query.Offset < 0 || query.Offset > math.MaxInt-query.Limit-1 {
		return page, fmt.Errorf("invalid recall offset")
	}
	boundary, _ := ctx.Value(recallBoundaryKey{}).(recallBoundary)
	turns := recalledTurns{query: query, seen: make(map[string]bool), limit: query.Offset + query.Limit + 1}
	if !boundary.before.IsZero() && (query.EndTime == nil || boundary.before.Before(*query.EndTime)) {
		turns.query.EndTime = &boundary.before
	}
	dated := query.StartTime != nil || query.EndTime != nil
	if dated || turns.needsTurnLookup() {
		page.readHistory(ctx, &turns, s)
	}
	needArchives := dated || turns.needsTurnLookup()
	// Archive summaries stay searchable through their index. Only a date
	// range or an exact turn ID needs the original archived messages.
	seenFolders := make(map[string]bool)
	seenChunks := make(map[string]bool)
	for _, folder := range s.sessionFolders {
		if folder == "" || seenFolders[folder] {
			continue
		}
		seenFolders[folder] = true
		dir := filepath.Join(folder, "chunks")
		index, err := loadChunkIndexFromPath(filepath.Join(dir, "index.yaml"))
		if err != nil {
			page.Partial = true
			logging.Warnf("agent", "chunk_store", "failed to load global chunk index: %v", err)
			continue
		}
		for i := len(index.Chunks) - 1; i >= 0; i-- {
			if err := ctx.Err(); err != nil {
				return page, err
			}
			chunk := index.Chunks[i]
			if seenChunks[chunk.ID] {
				continue
			}
			seenChunks[chunk.ID] = true
			if !dated && matchesChunkQuery(chunk, query) {
				page.Results = append(page.Results, chunk.recallResult())
				if len(query.ChunkIDs) == 0 && s.transcriptFolder != "" {
					for _, id := range chunk.TurnIDs {
						turns.seen[id] = true
					}
				}
			}
			if !needArchives || !chunk.mayContainTurn(turns.query) {
				continue
			}
			if err := turns.readArchive(ctx, dir, chunk); err != nil {
				if ctx.Err() != nil {
					return page, ctx.Err()
				}
				page.Partial = true
				logging.Warnf("agent", "chunk_store", "failed to read archived conversation %s: %v", chunk.ID, err)
			}
		}
	}
	if !dated && len(query.ChunkIDs) == 0 {
		page.readHistory(ctx, &turns, s)
	}
	page.Results = append(page.Results, turns.results...)
	sort.SliceStable(page.Results, func(i, j int) bool { return page.Results[i].Timestamp.After(*page.Results[j].Timestamp) })
	page.Results = page.Results[min(query.Offset, len(page.Results)):]
	if len(page.Results) > query.Limit {
		page.HasMore = true
		page.NextOffset = query.Offset + query.Limit
		page.Results = page.Results[:query.Limit]
	}
	return page, ctx.Err()
}

func (page *chunkRecallPage) readHistory(ctx context.Context, turns *recalledTurns, store *MultiSessionChunkStore) {
	if err := turns.readHistory(ctx, store); err != nil && ctx.Err() == nil {
		page.Partial = true
		logging.Warnf("agent", "chunk_store", "incomplete transcript history: %v", err)
	}
}

func (chunk chunkIndexEntry) recallResult() ChunkRecallResult {
	stamp := chunk.LastTurn
	if stamp.IsZero() {
		stamp, _ = time.Parse(time.RFC3339Nano, chunk.CreatedAt)
	}
	return ChunkRecallResult{ChunkID: chunk.ID, Source: "session_" + chunk.SessionID,
		SessionID: chunk.SessionID, Summary: chunk.Summary, Structured: chunk.Structured, Timestamp: &stamp}
}

func (chunk chunkIndexEntry) mayContainTurn(q ChunkRecallQuery) bool {
	if len(q.ChunkIDs) > 0 && len(chunk.TurnIDs) > 0 {
		for _, id := range chunk.TurnIDs {
			for _, want := range q.ChunkIDs {
				if id == want {
					return true
				}
			}
		}
		return false
	}
	return (q.StartTime == nil || chunk.LastTurn.IsZero() || !chunk.LastTurn.Before(*q.StartTime)) &&
		(q.EndTime == nil || chunk.FirstTurn.IsZero() || chunk.FirstTurn.Before(*q.EndTime))
}

func (r *recalledTurns) readArchive(ctx context.Context, dir string, chunk chunkIndexEntry) error {
	if !filepath.IsLocal(chunk.File) || filepath.Base(chunk.File) != chunk.File {
		return fmt.Errorf("invalid chunk filename")
	}
	err := contextmanager.VisitStoredMessages(ctx, filepath.Join(dir, chunk.File), func(m messages.Message) {
		r.add(chunk.SessionID, "session_"+chunk.SessionID, m)
	})
	r.finish()
	return err
}

func matchesChunkQuery(chunk chunkIndexEntry, query ChunkRecallQuery) bool {
	// Match by chunk IDs
	if len(query.ChunkIDs) > 0 {
		for _, id := range query.ChunkIDs {
			if chunk.ID == id {
				return true
			}
		}
		return false
	}

	// If no specific filters, match all
	if len(query.ChunkIDs) == 0 && len(query.Tags) == 0 && len(query.Entities) == 0 {
		return true
	}

	// The summary remains searchable even when extraction did not produce a
	// matching tag or the caller classified a topic in a different field.
	haystacks := []string{chunk.Summary}
	return scoreMemoryQueryValues(query.Tags, chunk.Tags, chunk.Entities, haystacks) > 0 ||
		scoreMemoryQueryValues(query.Entities, chunk.Entities, chunk.Tags, haystacks) > 0
}
