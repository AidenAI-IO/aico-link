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
// topics before the remaining records. Each document entry has an id made of
// its file and a hash of its text, such as "user.md#3fa2c1d09b7e".

func memoryDocEntryID(file, line string) string {
	return file + "#" + stableMemoryID(file, line)
}

// AddEntry adds one entry to user.md or now.md for the foreground agent.
func (s *MemoryDocStore) AddEntry(file, content, writer, source string) (string, error) {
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

// recallResults returns document entries and topics that match query, or all
// of them for a browse, and the topics whose content they return.
func (s *MemoryDocStore) recallResults(query MemoryQuery) ([]MemoryResult, []string) {
	s.mu.Lock()
	docs, err := s.readLocked()
	topics, topicsErr := s.readTopicsLocked()
	s.mu.Unlock()
	if err != nil || topicsErr != nil {
		return nil, nil
	}
	var terms []string
	for _, value := range append(append([]string{}, query.Tags...), query.Entities...) {
		terms = append(terms, splitSearchTerms(value)...)
	}
	topical := len(terms) > 0
	score := func(text string) int {
		if !topical {
			return 1
		}
		lower := strings.ToLower(text)
		n := 0
		for _, term := range terms {
			if term != "" && strings.Contains(lower, strings.ToLower(term)) {
				n++
			}
		}
		return n
	}
	type scored struct {
		result MemoryResult
		score  int
	}
	var hits []scored
	for _, doc := range []struct{ file, typ, text string }{{"user.md", "profile", docs.User}, {"now.md", "fact", docs.Now}} {
		for _, line := range memoryDocLines(doc.text) {
			if n := score(line); n > 0 {
				content := strings.TrimPrefix(line, "- ")
				hits = append(hits, scored{MemoryResult{
					ID: memoryDocEntryID(doc.file, line), Type: doc.typ, Status: "active", Title: doc.file,
					Summary: content, Content: content, Priority: 100, Confidence: 1, MemoryScope: "document",
				}, n + 1})
			}
		}
	}
	var used []string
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
		if n := score(topic.Summary + "\n" + topic.Body); n > 0 {
			hits = append(hits, scored{MemoryResult{
				ID: topic.file(), Type: "topic", Status: topic.State, Title: topic.file(),
				Summary: topic.Summary, Content: topic.Body, Priority: 90, Confidence: 1, MemoryScope: "topic",
			}, n})
			used = append(used, slug)
		}
	}
	sort.SliceStable(hits, func(i, j int) bool { return hits[i].score > hits[j].score })
	results := make([]MemoryResult, len(hits))
	for i, hit := range hits {
		results[i] = hit.result
	}
	return results, used
}

// memoryDocsSave adds a save_memory request to the documents when the
// layer is on and has been built. It reports false when the records path
// should handle it: before the first consolidation, or for a secret.
func memoryDocsSave(ctx context.Context, store *LongTermMemoryStore, content string, durable *bool, sensitive bool) (map[string]string, bool) {
	// A declared secret, or content shaped like one, takes the records path,
	// where the secret checks run.
	if !memoryDocsEnabled() || sensitive || mayHoldSecret(content) {
		return nil, false
	}
	docs := memoryDocStoreFor(store)
	if docs == nil || !docs.consolidated() {
		return nil, false
	}
	file := "user.md"
	if durable != nil && !*durable {
		file = "now.md"
	}
	id, err := docs.AddEntry(file, content, "foreground_save", "save_memory")
	if err != nil {
		return map[string]string{"status": "refused", "reason": err.Error()}, true
	}
	return map[string]string{"status": "saved", "id": id, "file": file}, true
}
