package agent

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// The ledger is the only change history of the user documents: one JSON line
// per changed file with the writer, the entries removed and added, and the
// material the change relied on. It explains where each entry came from and
// lets a bad change be reverted. Forgetting replaces the forgotten text in
// the ledger with a placeholder, so no other copy of it remains.
const (
	memoryDocsLedgerFile      = "ledger.jsonl"
	memoryDocsLedgerLimit     = 500
	memoryDocsForgottenMarker = "[forgotten]"
)

type memoryDocsLedgerEntry struct {
	TS       string   `json:"ts"`
	Revision int      `json:"revision"`
	Writer   string   `json:"writer"`
	File     string   `json:"file"`
	Removed  []string `json:"removed,omitempty"`
	Added    []string `json:"added,omitempty"`
	Sources  []string `json:"sources,omitempty"`
}

func (s *MemoryDocStore) readLedgerLocked() ([]memoryDocsLedgerEntry, error) {
	data, err := os.ReadFile(filepath.Join(s.dir, memoryDocsLedgerFile))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read memory ledger: %w", err)
	}
	var entries []memoryDocsLedgerEntry
	for _, line := range bytes.Split(data, []byte("\n")) {
		var entry memoryDocsLedgerEntry
		if json.Unmarshal(bytes.TrimSpace(line), &entry) == nil && entry.File != "" {
			entries = append(entries, entry)
		}
	}
	return entries, nil
}

func (s *MemoryDocStore) writeLedgerLocked(entries []memoryDocsLedgerEntry) error {
	if len(entries) > memoryDocsLedgerLimit {
		entries = entries[len(entries)-memoryDocsLedgerLimit:]
	}
	var buf bytes.Buffer
	for _, entry := range entries {
		line, _ := json.Marshal(entry)
		buf.Write(line)
		buf.WriteByte('\n')
	}
	if err := os.MkdirAll(s.dir, 0o755); err != nil {
		return fmt.Errorf("create memory document directory: %w", err)
	}
	return writeFileAtomic(filepath.Join(s.dir, memoryDocsLedgerFile), buf.Bytes(), 0o644)
}

// appendLedgerLocked records the entries each file lost and gained between
// previous and next.
func (s *MemoryDocStore) appendLedgerLocked(changes map[string][2]string, writer string, sources []string, now time.Time) error {
	entries, err := s.readLedgerLocked()
	if err != nil {
		return err
	}
	revision := 0
	if len(entries) > 0 {
		revision = entries[len(entries)-1].Revision
	}
	added := false
	files := make([]string, 0, len(changes))
	for file := range changes {
		files = append(files, file)
	}
	sort.Strings(files)
	for _, file := range files {
		pair := changes[file]
		before, after := memoryDocLines(pair[0]), memoryDocLines(pair[1])
		removedLines, addedLines := lineDifference(before, after), lineDifference(after, before)
		if len(removedLines) == 0 && len(addedLines) == 0 {
			continue
		}
		revision++
		entries = append(entries, memoryDocsLedgerEntry{
			TS: now.Format(time.RFC3339), Revision: revision, Writer: writer, File: file,
			Removed: removedLines, Added: addedLines, Sources: sources,
		})
		added = true
	}
	if !added {
		return nil
	}
	return s.writeLedgerLocked(entries)
}

// redactLedgerLocked replaces every ledger line that contains one of texts
// with the forgotten marker.
func (s *MemoryDocStore) redactLedgerLocked(texts []string) error {
	var needles []string
	for _, text := range texts {
		if text = strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(text), "- ")); text != "" {
			needles = append(needles, text)
		}
	}
	if len(needles) == 0 {
		return nil
	}
	entries, err := s.readLedgerLocked()
	if err != nil || len(entries) == 0 {
		return err
	}
	redact := func(lines []string) []string {
		for i, line := range lines {
			for _, needle := range needles {
				if strings.Contains(line, needle) {
					lines[i] = memoryDocsForgottenMarker
					break
				}
			}
		}
		return lines
	}
	for i := range entries {
		entries[i].Removed = redact(entries[i].Removed)
		entries[i].Added = redact(entries[i].Added)
	}
	return s.writeLedgerLocked(entries)
}

// lineDifference returns the lines of a that b lacks, counting duplicates.
func lineDifference(a, b []string) []string {
	remaining := make(map[string]int, len(b))
	for _, line := range b {
		remaining[line]++
	}
	var out []string
	for _, line := range a {
		if remaining[line] > 0 {
			remaining[line]--
			continue
		}
		out = append(out, line)
	}
	return out
}
