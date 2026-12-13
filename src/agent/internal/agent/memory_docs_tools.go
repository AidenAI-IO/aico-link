package agent

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
	"unicode/utf8"
)

// With memory documents on, the foreground memory tools work on the
// documents: save_memory adds an entry, forget_memory deletes an entry, a
// topic or a record outright, and recall_memory searches the documents and
// topics alongside the remaining records. Each document entry has an id made of
// its file and a hash of its text, such as "user.md#3fa2c1d09b7e".

func memoryDocEntryID(file, line string) string {
	return file + "#" + stableMemoryID(file, line)
}

// AddEntry adds one entry to user.md or now.md for the foreground agent.
func (s *MemoryDocStore) AddEntry(file, content, writer, source string) (string, error) {
	if strings.ContainsAny(strings.TrimSpace(content), "\r\n") {
		return "", fmt.Errorf("content must be a single line")
	}
	line := normalizeMemoryDocList("- " + strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(content), "- ")))
	if line == "" {
		return "", fmt.Errorf("content is required")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	current, err := s.readLocked()
	if err != nil {
		return "", err
	}
	next := current
	target := &next.User
	limit := memoryDocsUserMaxRunes
	if file == "now.md" {
		target, limit = &next.Now, memoryDocsNowMaxRunes
	}
	for _, existing := range memoryDocLines(*target) {
		if existing == line {
			return memoryDocEntryID(file, line), nil
		}
	}
	*target = strings.TrimSpace(strings.Join(append(memoryDocLines(*target), line), "\n"))
	if n := utf8.RuneCountInString(*target); n > limit {
		return "", fmt.Errorf("%s would have %d characters, limit %d; consolidation will make room", file, n, limit)
	}
	if err := s.writeLocked(current, next, time.Now(), writer, []string{source}); err != nil {
		return "", err
	}
	return memoryDocEntryID(file, line), nil
}

// DeleteEntry deletes a document entry or a whole topic by id and removes its
// text from the ledger. It reports whether the id named a document entry.
func (s *MemoryDocStore) DeleteEntry(id string) (bool, error) {
	file, hash, _ := strings.Cut(strings.TrimSpace(id), "#")
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now()
	switch {
	case file == "user.md" || file == "now.md":
		current, err := s.readLocked()
		if err != nil {
			return true, err
		}
		next := current
		target := &next.User
		if file == "now.md" {
			target = &next.Now
		}
		var kept, removed []string
		for _, line := range memoryDocLines(*target) {
			if memoryDocEntryID(file, line) == file+"#"+hash {
				removed = append(removed, line)
				continue
			}
			kept = append(kept, line)
		}
		if len(removed) == 0 {
			return true, fmt.Errorf("no entry %s", id)
		}
		*target = strings.Join(kept, "\n")
		if err := s.writeLocked(current, next, now, "foreground_forget", nil); err != nil {
			return true, err
		}
		return true, s.redactLedgerLocked(removed)
	case topicSlugFromFile(file) != "":
		topics, err := s.readTopicsLocked()
		if err != nil {
			return true, err
		}
		topic, ok := topics[topicSlugFromFile(file)]
		if !ok {
			return true, fmt.Errorf("no topic %s", file)
		}
		lines := memoryDocLines(topic.Body)
		next := topic
		if hash == "" {
			next.Body = ""
		} else {
			var kept []string
			for _, line := range lines {
				if memoryDocEntryID(file, line) != file+"#"+hash {
					kept = append(kept, line)
				}
			}
			if len(kept) == len(lines) {
				return true, fmt.Errorf("no entry %s", id)
			}
			next.Body = strings.Join(kept, "\n")
		}
		removed := lineDifference(lines, memoryDocLines(next.Body))
		if next.Body == "" {
			if err := s.appendLedgerLocked(map[string][2]string{file: {topic.format(), ""}}, "foreground_forget", nil, now); err != nil {
				return true, err
			}
			if err := os.Remove(filepath.Join(s.dir, file)); err != nil && !os.IsNotExist(err) {
				return true, err
			}
			removed = append(removed, topic.Summary)
		} else if err := s.writeTopicLocked(topic, next, now, "foreground_forget", nil); err != nil {
			return true, err
		}
		if err := s.redactLedgerLocked(removed); err != nil {
			return true, err
		}
		return true, s.regenerateIndexLocked(now)
	}
	return false, nil
}

// recallResults collects document candidates without recording usage. The
// caller knows which topics actually survived the final limit and rerank.
func (s *MemoryDocStore) recallResults(query MemoryQuery) []MemoryResult {
	s.mu.Lock()
	docs, err := s.readLocked()
	topics, topicsErr := s.readTopicsLocked()
	s.mu.Unlock()
	if err != nil || topicsErr != nil {
		return nil
	}
	var terms []string
	for _, values := range [][]string{query.Tags, nonGenericMemoryEntities(query.Entities)} {
		for _, value := range values {
			terms = append(terms, splitSearchTerms(value)...)
		}
	}
	topical := memoryQueryHasTopicalTerms(query)
	matches := func(text string) bool {
		if !topical {
			return true
		}
		lower := strings.ToLower(text)
		for _, term := range terms {
			if term != "" && strings.Contains(lower, term) {
				return true
			}
		}
		return false
	}
	// Consolidation preserves text, not the original save_memory type.
	// A topic search can match either file even for a typed query.
	lines := func(file, typ, text string, types ...string) []MemoryResult {
		if !topical && !matchesAny(query.Types, types) {
			return nil
		}
		var entries []MemoryResult
		for _, line := range memoryDocLines(text) {
			content := strings.TrimPrefix(line, "- ")
			if matches(content) {
				entries = append(entries, MemoryResult{
					ID: memoryDocEntryID(file, line), Type: typ, Status: "active", Title: file,
					Summary: content, Content: content, Priority: 100, Confidence: 1, MemoryScope: "document",
				})
			}
		}
		return entries
	}
	user := lines("user.md", "profile", docs.User, "profile", "preference", "rule", "procedure")
	now := lines("now.md", "fact", docs.Now, "fact")
	results := interleaveMemoryResults(user, now)
	if !topical && !matchesAny(query.Types, []string{"topic"}) {
		return results
	}
	slugs := make([]string, 0, len(topics))
	for slug := range topics {
		slugs = append(slugs, slug)
	}
	sort.Strings(slugs)
	for _, slug := range slugs {
		topic := topics[slug]
		if !topical && topic.State == "archived" {
			continue
		}
		if matches(topic.Summary + "\n" + topic.Body) {
			results = append(results, MemoryResult{
				ID: topic.file(), Type: "topic", Status: topic.State, Title: topic.file(),
				Summary: topic.Summary, Content: topic.Body, Priority: 90, Confidence: 1, MemoryScope: "topic",
			})
		}
	}
	return results
}

// memoryDocsSave adds a save_memory request to the documents when the
// layer is on and has been built. It reports false when the records path
// should handle it: before the first consolidation, or for a secret.
func memoryDocsSave(ctx context.Context, store *LongTermMemoryStore, req SaveMemoryRequest, sensitive bool) (map[string]string, bool) {
	// A declared secret, or content shaped like one, takes the records path,
	// where the secret checks run.
	content := req.Content
	if !memoryDocsEnabled() || sensitive || mayHoldSecret(content) {
		return nil, false
	}
	docs := memoryDocStoreFor(store)
	if docs == nil || !docs.consolidated() {
		return nil, false
	}
	file := "user.md"
	if req.Durable != nil && !*req.Durable {
		file = "now.md"
	}
	// A correction names what it replaces in replaces_id: the line as shown
	// in the prompt, a document entry id, or a record id from recall. The old
	// value is gone at once instead of sitting beside the new one until the
	// worker next runs. expected_revision does not apply to document entries.
	target := strings.TrimSpace(req.ReplacesID)
	if target == "" {
		id, err := docs.AddEntry(file, content, "foreground_save", "save_memory")
		if err != nil {
			return map[string]string{"status": "refused", "reason": err.Error()}, true
		}
		return map[string]string{"status": "saved", "id": id, "file": file}, true
	}
	id, replaced, err := docs.ReplaceEntry(file, target, content, "foreground_save", "save_memory")
	if err != nil {
		return map[string]string{"status": "refused", "reason": err.Error()}, true
	}
	result := map[string]string{"status": "saved", "id": id, "file": file}
	if replaced != "" {
		result["replaced"] = replaced
		return result, true
	}
	// The old value may still be a saved record the documents have not taken
	// in yet; it is deleted so it cannot return with the next consolidation.
	if recordID := matchingRecordID(ctx, store, target); recordID != "" && store.Purge(ctx, recordID) == nil {
		result["replaced"] = recordID
		return result, true
	}
	result["note"] = "no memory line matched replaces_id; the new entry was added and any old line is still there"
	return result, true
}

// ReplaceEntry adds content to file and removes the user.md or now.md line
// that target names, by entry id or by its text, in one write. It returns the
// new entry id and the removed line, or "" when nothing matched.
func (s *MemoryDocStore) ReplaceEntry(file, target, content, writer, source string) (string, string, error) {
	if strings.ContainsAny(strings.TrimSpace(content), "\r\n") {
		return "", "", fmt.Errorf("content must be a single line")
	}
	line := normalizeMemoryDocList("- " + strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(content), "- ")))
	if line == "" {
		return "", "", fmt.Errorf("content is required")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	current, err := s.readLocked()
	if err != nil {
		return "", "", err
	}
	next := current
	removed := ""
	docRefs := []struct {
		name string
		text *string
	}{{"user.md", &next.User}, {"now.md", &next.Now}}
	// Prefer an exact ID or exact normalized text match across both documents
	// before falling back to a substring match that is unique across both.
	for _, doc := range docRefs {
		lines := memoryDocLines(*doc.text)
		if i := matchMemoryDocLineMode(doc.name, lines, target, true); i >= 0 {
			removed = lines[i]
			*doc.text = strings.Join(append(lines[:i:i], lines[i+1:]...), "\n")
			break
		}
	}
	if removed == "" {
		key := memoryDocMatchKey(target)
		if key != "" {
			var matchDoc *string
			var matchLines []string
			matchIdx, matches := -1, 0
			for _, doc := range docRefs {
				lines := memoryDocLines(*doc.text)
				for i, line := range lines {
					lineKey := memoryDocMatchKey(line)
					if strings.Contains(lineKey, key) || strings.Contains(key, lineKey) {
						matchDoc, matchLines, matchIdx = doc.text, lines, i
						matches++
					}
				}
			}
			if matches == 1 && matchDoc != nil {
				removed = matchLines[matchIdx]
				*matchDoc = strings.Join(append(matchLines[:matchIdx:matchIdx], matchLines[matchIdx+1:]...), "\n")
			}
		}
	}
	targetText, limit := &next.User, memoryDocsUserMaxRunes
	if file == "now.md" {
		targetText, limit = &next.Now, memoryDocsNowMaxRunes
	}
	lines := memoryDocLines(*targetText)
	present := false
	for _, existing := range lines {
		present = present || existing == line
	}
	if !present {
		*targetText = strings.TrimSpace(strings.Join(append(lines, line), "\n"))
	}
	if n := utf8.RuneCountInString(*targetText); n > limit {
		return "", "", fmt.Errorf("%s would have %d characters, limit %d; consolidation will make room", file, n, limit)
	}
	if next != current {
		if err := s.writeLocked(current, next, time.Now(), writer, []string{source}); err != nil {
			return "", "", err
		}
	}
	return memoryDocEntryID(file, line), strings.TrimPrefix(removed, "- "), nil
}

// matchMemoryDocLine finds the line target names: its entry id, the same
// text, or the only line that contains the text or is contained in it.
func matchMemoryDocLine(file string, lines []string, target string) int {
	if i := matchMemoryDocLineMode(file, lines, target, true); i >= 0 {
		return i
	}
	return matchMemoryDocLineMode(file, lines, target, false)
}

func matchMemoryDocLineMode(file string, lines []string, target string, exactOnly bool) int {
	key := memoryDocMatchKey(target)
	if key == "" {
		return -1
	}
	candidate, candidates := -1, 0
	for i, line := range lines {
		if memoryDocEntryID(file, line) == strings.TrimSpace(target) {
			return i
		}
		lineKey := memoryDocMatchKey(line)
		if lineKey == key {
			return i
		}
		if !exactOnly && (strings.Contains(lineKey, key) || strings.Contains(key, lineKey)) {
			candidate = i
			candidates++
		}
	}
	if !exactOnly && candidates == 1 {
		return candidate
	}
	return -1
}

func memoryDocMatchKey(text string) string {
	text = strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(text), "- "))
	text = strings.TrimRight(text, "。.!！ ")
	return strings.ToLower(strings.Join(strings.Fields(text), " "))
}

// matchingRecordID returns the saved record that target names by id or by
// its text, among records not marked sensitive (including screen snapshots so
// explicit save_memory replacements can remove superseded snapshots).
func matchingRecordID(ctx context.Context, store *LongTermMemoryStore, target string) string {
	records, err := loadMemoryDocsRecords(ctx, store, memoryDocsRecordLimit, false)
	if err != nil {
		return ""
	}
	key := memoryDocMatchKey(target)
	match, matches := "", 0
	for _, record := range records {
		if record.ID == target {
			return record.ID
		}
		recordKey := memoryDocMatchKey(record.Content)
		if key != "" && (recordKey == key || strings.Contains(recordKey, key) || strings.Contains(key, recordKey)) {
			match = record.ID
			matches++
		}
	}
	if matches == 1 {
		return match
	}
	return ""
}
