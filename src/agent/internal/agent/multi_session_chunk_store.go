package agent

import (
	"aico-agent/internal/logging"
	"context"
	"os"
	"path/filepath"
	"sort"
)

// MultiSessionChunkStore searches conversation archives in the supplied session roots.
type MultiSessionChunkStore struct {
	sessionFolders []string
}

// NewMultiSessionChunkStore creates a store that can search chunks from all sessions.
func NewMultiSessionChunkStore(sessionFolders ...string) *MultiSessionChunkStore {
	return &MultiSessionChunkStore{sessionFolders: sessionFolders}
}

// RecallChunks merges the flat indexes before applying the global recall limit.
func (s *MultiSessionChunkStore) RecallChunks(ctx context.Context, query ChunkRecallQuery) ([]ChunkRecallResult, error) {
	var allResults []ChunkRecallResult
	chunkCreatedAt := make(map[string]string)
	seenFolders := make(map[string]bool)
	seenChunks := make(map[string]bool)
	for _, folder := range s.sessionFolders {
		if folder == "" || seenFolders[folder] {
			continue
		}
		seenFolders[folder] = true
		indexPath := filepath.Join(folder, "chunks", "index.yaml")
		if _, err := os.Stat(indexPath); os.IsNotExist(err) {
			continue
		}
		index, err := loadChunkIndexFromPath(indexPath)
		if err != nil {
			logging.Warnf("agent", "chunk_store", "failed to load global chunk index: %v", err)
			continue
		}
		// Visit newest entries first to preserve write order for equal timestamps.
		for i := len(index.Chunks) - 1; i >= 0; i-- {
			chunk := index.Chunks[i]
			if seenChunks[chunk.ID] || !matchesChunkQuery(chunk, query) {
				continue
			}
			seenChunks[chunk.ID] = true
			chunkCreatedAt[chunk.ID] = chunk.CreatedAt
			allResults = append(allResults, ChunkRecallResult{
				ChunkID: chunk.ID, Source: "session_" + chunk.SessionID,
				SessionID: chunk.SessionID, Summary: chunk.Summary, Structured: chunk.Structured,
			})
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
