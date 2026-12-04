package agent

import (
	"aico-agent/internal/logging"
	"context"
	"os"
	"path/filepath"
	"sort"
)

// MultiSessionChunkStore searches for chunks across all sessions in a session folder.
type MultiSessionChunkStore struct {
	sessionFolder     string
	additionalFolders []string
}

// NewMultiSessionChunkStore creates a store that can search chunks from all sessions.
func NewMultiSessionChunkStore(sessionFolder string, additional ...string) *MultiSessionChunkStore {
	return &MultiSessionChunkStore{sessionFolder: sessionFolder, additionalFolders: append([]string(nil), additional...)}
}

// RecallChunks searches for chunks in the global flat index.
func (s *MultiSessionChunkStore) RecallChunks(ctx context.Context, query ChunkRecallQuery) ([]ChunkRecallResult, error) {
	if s.sessionFolder == "" {
		return nil, nil
	}

	var chunks []chunkIndexEntry
	seen := make(map[string]bool)
	for _, folder := range append([]string{s.sessionFolder}, s.additionalFolders...) {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		indexPath := filepath.Join(folder, "chunks", "index.yaml")
		if _, err := os.Stat(indexPath); os.IsNotExist(err) {
			continue
		}
		index, err := loadChunkIndexFromPath(indexPath)
		if err != nil {
			logging.Warnf("agent", "chunk_store", "failed to load global chunk index: %v", err)
			continue
		}
		// Preserve newest-first write order within each append-only index,
		// including chunks with equal timestamps. Prefer the canonical store
		// when a migrated archive contains the same chunk ID.
		for i := len(index.Chunks) - 1; i >= 0; i-- {
			chunk := index.Chunks[i]
			if !seen[chunk.ID] {
				seen[chunk.ID] = true
				chunks = append(chunks, chunk)
			}
		}
	}

	// Build a map of chunk ID to created_at for efficient sorting
	chunkCreatedAt := make(map[string]string, len(chunks))
	for _, chunk := range chunks {
		chunkCreatedAt[chunk.ID] = chunk.CreatedAt
	}

	var allResults []ChunkRecallResult
	for _, chunk := range chunks {
		if matchesChunkQuery(chunk, query) {
			result := ChunkRecallResult{
				ChunkID:   chunk.ID,
				Source:    "session_" + chunk.SessionID,
				SessionID: chunk.SessionID,
				Summary:   chunk.Summary,
			}
			if chunk.Structured != nil {
				result.Structured = chunk.Structured
			}
			allResults = append(allResults, result)
		}
	}

	// Sort by created_at descending (newest first)
	sort.SliceStable(allResults, func(i, j int) bool {
		iCreatedAt := chunkCreatedAt[allResults[i].ChunkID]
		jCreatedAt := chunkCreatedAt[allResults[j].ChunkID]
		// Descending order: newer timestamps come first
		return iCreatedAt > jCreatedAt
	})

	// Apply limit after sorting
	if query.Limit > 0 && len(allResults) > query.Limit {
		allResults = allResults[:query.Limit]
	}

	return allResults, nil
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
