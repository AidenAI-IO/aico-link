package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"sort"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"aico-agent/internal/agenttask"
	"github.com/google/uuid"
)

// Document tools stage single-entry edits for validation and atomic conflict checks.
const (
	memoryAgentMaxSteps   = memoryAgentMaxActions + 1
	memoryAgentMaxActions = 24
	// A model that reasons by default spends output tokens before it
	// answers, so a step has room for that and one retry with twice as much.
	memoryAgentStepMaxTokens = 4000
	memoryAgentTimeout       = memoryAgentMaxSteps * recapStepTimeout
	memoryAgentSearchResults = 8
)

const memoryAgentInstructions = `You maintain two short memory documents about the user of a personal assistant, using tools. You see the documents, the user's new messages and new saved records.

Documents:
- user.md: stable facts about the user: identity, how to address them, preferences, rules, addresses, people in their life, work, health constraints such as allergies.
- now.md: what the user is dealing with now: trips, plans, appointments, deadlines, things they wait for. Use absolute dates from current_time; a date the user gives without a year is its next occurrence on or after current_time.
- topics/<slug>.md: background that does not need to be in front of the assistant every turn, one subject per file, such as a relative, a project or a finished trip. Each topic has a one-line summary that appears in the topic index. Only user.md and now.md are always read; a topic is read only when the assistant searches for it.
Keep what the user may ask about next in user.md and now.md: an ongoing or upcoming matter stays in now.md with its date, place, times, bookings and people, even when a topic holds more about it. Move a matter into a topic once it is finished, or move background details when space is short.
Each entry is one line starting with "- ", written as a statement about the user in the user's language, such as "- 用户希望回复尽量简短".

Use view and search to inspect existing documents and records. Use edit to add, replace or delete a single entry. Use topic to maintain summaries and lifecycle metadata. Use forget for requested deletions and corrected records.

Rules:
- Only the user's own words in new_user_messages and new_records may add or change entries. Assistant replies are not evidence.
- Every new record must end up in user.md, now.md or a topic unless it is small talk, a secret or no longer true: the record itself is deleted after this run.
- Before adding, search for an existing entry on the same subject; replace it instead of adding a duplicate. When you merge entries into one line, the merged line must keep every detail of the lines it replaces: dates, times, places, bookings, names and numbers. Keep different facts separate even on one subject, such as the user's own address and a relative's address.
- When the user corrects something, replace the old entry and forget the records that state the old version. When the user asks to forget something, use forget.
- Remove now.md entries whose date has passed.
- Do not record small talk, passing remarks without lasting value, one-off requests, questions to the assistant, or secrets such as passwords and codes.
- Change nothing the input does not support. If nothing needs to change, finish immediately.
- user.md must stay under 2000 characters, now.md under 1500 and each topic under 3000. When space is short, move details into a topic rather than dropping them. Keep the topic index to about 30 topics by merging or archiving topics that no longer matter.`

type memoryAgentAction struct {
	File      string   `json:"file"`
	Op        string   `json:"op"`
	Line      string   `json:"line"`
	Old       string   `json:"old"`
	Query     string   `json:"query"`
	Lines     []string `json:"lines"`
	RecordIDs []string `json:"record_ids"`
	Summary   string   `json:"summary"`
	Until     string   `json:"until"`
	State     string   `json:"state"`
}

type memoryAgentRun struct {
	initialDocs memoryDocs
	docs        memoryDocs
	records     []memoryDocsRecord
	deletable   map[string]int
	seenIDs     map[string]bool
	forget      []string
	forgotten   []string
	edits       int
	// rejected reports an edit that failed, whose content may be missing
	// from the documents even if the run later finishes.
	rejected bool
	// forgetRejected reports a forget call that failed to decode or validate
	// before running, cleared if a later forget call applies in the same run.
	forgetRejected bool
	topics         map[string]memoryTopic
	original       map[string]memoryTopic
	used           map[string]bool
}

// recordRejectedCall marks the run when an edit, forget, or a call the loop
// dropped could not run at all.
func (r *memoryAgentRun) recordRejectedCall(tool string) {
	if tool == "edit" || tool == "" {
		r.rejected = true
	}
	if tool == "forget" {
		r.forgetRejected = true
	}
}

func memoryAgentOpening(current memoryDocs, input memoryDocsInput, records []memoryDocsRecord, topicIndex string) string {
	opening, _ := json.Marshal(map[string]any{
		"current_time":       input.CurrentTime,
		"user_md":            current.User,
		"now_md":             current.Now,
		"new_user_messages":  input.NewUserMessages,
		"new_records":        input.SavedRecords,
		"saved_record_count": len(records),
		"topic_index":        topicIndex,
	})
	return string(opening)
}

func (c *memoryDocsConsolidator) agentRewrite(ctx context.Context, current memoryDocs, input memoryDocsInput, records []memoryDocsRecord, now time.Time, deletable map[string]int) (memoryDocsRewriteResult, error) {
	started := time.Now()

	c.store.mu.Lock()
	topics, err := c.store.readTopicsLocked()
	topicIndex := c.store.readIndexLocked()
	c.store.mu.Unlock()
	if err != nil {
		return memoryDocsRewriteResult{docs: current}, err
	}
	original := make(map[string]memoryTopic, len(topics))
	for slug, topic := range topics {
		original[slug] = topic
	}
	run := &memoryAgentRun{initialDocs: current, docs: current, records: records, deletable: deletable, seenIDs: map[string]bool{}, topics: topics, original: original, used: map[string]bool{}}
	// The consolidator already limits new records to one batch that fits the
	// input and action budgets; later batches arrive in later runs.
	newRecords := input.SavedRecords
	for _, record := range newRecords {
		run.seenIDs[record.ID] = true
	}
	userMessage := memoryAgentOpening(current, input, records, topicIndex)
	err = submitMemoryTask(ctx, c.tasks, agenttask.Request{
		Prompt: "Consolidate pending user memory.", SystemPrompt: memoryAgentInstructions, Material: userMessage, Tools: documentTools.bind(run),
		MaxIterations: memoryAgentMaxSteps, MaxTokens: memoryAgentStepMaxTokens, Timeout: memoryAgentTimeout,
	})
	if err != nil {
		return memoryDocsRewriteResult{docs: current}, err
	}
	if run.forgetRejected {
		return memoryDocsRewriteResult{docs: current}, fmt.Errorf("%w: forget call could not run", errMemoryEditsRejected)
	}
	proposed := run.docs
	moved := map[string]bool{}
	for slug, topic := range run.topics {
		before := memoryDocLines(run.original[slug].Body)
		for _, line := range lineDifference(memoryDocLines(topic.Body), before) {
			moved[line] = true
		}
	}
	reason := validateMemoryDocsMoves(current, proposed, false, moved)
	if reason == "" {
		reason = run.validateTopics()
	}
	if reason != "" {
		c.logf("[memory-docs] rejected agent run: %s", reason)
		return memoryDocsRewriteResult{docs: current}, nil
	}

	result, err := c.commitMemoryAgentRun(ctx, run, input, now)
	if err != nil || result.conflict {
		return result, err
	}
	result.keepRecords = run.rejected
	// The documents no longer state what the user asked to forget, so the
	// records go too, even if the run's deadline expires meanwhile. Each
	// forget was recorded before the documents were published; a removal
	// that fails stays recorded and is retried by later runs.
	purgeCtx := context.WithoutCancel(ctx)
	deleted := 0
	if result.forget.ID != "" {
		// The run published and redacted its ledger, so only records that
		// failed to go are still owed.
		next := forgetIntent{ID: result.forget.ID, Records: make(map[string]pendingForget)}
		for id, record := range result.forget.Records {
			switch err := c.longTerm.purgeRecord(purgeCtx, id, record.Revision, record.CreatedAt); {
			case err == nil:
				deleted++
			case errors.Is(err, errMemoryRevisionChanged):
				// Edited since it was read: the new revision is not what
				// the user asked to forget.
			default:
				next.Records[id] = record
				c.logf("[memory-docs] forget record %s failed; retrying on the next run: %v", id, err)
			}
		}
		if err := c.settleForgetIntents(map[string]forgetIntent{next.ID: next}); err != nil {
			// The intent stays as recorded; a later run completes it.
			c.logf("[memory-docs] settle forget failed: %v", err)
		}
	}
	c.logf("[memory-docs] agent run edits=%d deleted_records=%d user=%d now=%d runes material=%d records=%d in %s",
		run.edits, deleted, utf8.RuneCountInString(proposed.User), utf8.RuneCountInString(proposed.Now),
		len(input.NewUserMessages), len(input.SavedRecords), time.Since(started).Round(time.Millisecond))
	return result, nil
}

func (c *memoryDocsConsolidator) commitMemoryAgentRun(ctx context.Context, run *memoryAgentRun, input memoryDocsInput, now time.Time) (memoryDocsRewriteResult, error) {
	current, proposed := run.initialDocs, run.docs
	c.store.mu.Lock()
	defer c.store.mu.Unlock()
	liveDocs, err := c.store.readLocked()
	if err != nil {
		return memoryDocsRewriteResult{docs: current}, err
	}
	liveTopics, err := c.store.readTopicsLocked()
	if err != nil {
		return memoryDocsRewriteResult{docs: current}, err
	}
	if liveDocs != current {
		return memoryDocsRewriteResult{docs: liveDocs, conflict: true}, nil
	}
	for slug, topic := range run.topics {
		before, existed := run.original[slug]
		if !existed || before != topic {
			if liveTopic, liveOK := liveTopics[slug]; liveOK != existed || liveTopic != before {
				return memoryDocsRewriteResult{docs: liveDocs, conflict: true}, nil
			}
		}
	}
	// Validate every record the model saw (including search hits) and keep
	// record mutations serialized with publication of the staged documents.
	forgotten := make(map[string]bool, len(run.forget))
	for _, id := range run.forget {
		forgotten[id] = true
	}
	observed := make(map[string]string, len(run.records))
	for _, record := range run.records {
		observed[record.ID] = record.createdAt
	}
	forgets := make(map[string]pendingForget, len(forgotten))
	if len(run.seenIDs) > 0 {
		c.longTerm.writeMu.Lock()
		defer c.longTerm.writeMu.Unlock()
		for id := range run.seenIDs {
			record, err := readMemoryMarkdown(c.longTerm.memoryPath(id))
			if errors.Is(err, os.ErrNotExist) {
				return memoryDocsRewriteResult{docs: liveDocs, conflict: true}, nil
			}
			if err != nil {
				return memoryDocsRewriteResult{docs: current}, err
			}
			// A record replaced under the same id starts again at revision
			// 1, so its creation time tells it apart.
			if record.Item.ID != id || record.Item.Status != "active" || effectiveMemoryRevision(record.Item) != run.deletable[id] ||
				(observed[id] != "" && record.Item.CreatedAt != observed[id]) {
				return memoryDocsRewriteResult{docs: liveDocs, conflict: true}, nil
			}
			if forgotten[id] {
				forgets[id] = pendingForget{Revision: run.deletable[id], CreatedAt: record.Item.CreatedAt}
			}
		}
	}
	if err := ctx.Err(); err != nil {
		return memoryDocsRewriteResult{docs: current}, err
	}
	// Record the forget before the documents stop stating its records, so an
	// interrupted run resumes the removal instead of asking the model to find
	// the records again in documents that no longer mention them. Lines covers
	// every document line removed or replaced by this run: if all of them are
	// still on disk on retry, the run never published and the intent is dropped;
	// see forgetIntent.
	forget := forgetIntent{Records: forgets, Lines: removedDocLines(current, proposed, run.original, run.topics), Redact: run.forgotten}
	if forget.pending() {
		forget.ID = uuid.NewString()
		state := c.store.readStateLocked()
		state.PendingForgets = append(state.PendingForgets, forget)
		if err := c.store.writeStateLocked(state); err != nil {
			return memoryDocsRewriteResult{docs: current}, fmt.Errorf("record forgotten records: %w", err)
		}
	}
	if proposed != current {
		if err := c.store.writeLocked(current, proposed, now, "memory_agent", memoryDocsSources(input)); err != nil {
			return memoryDocsRewriteResult{docs: current}, err
		}
	}
	var used []string
	for slug, topic := range run.topics {
		if before, ok := run.original[slug]; !ok || before != topic {
			if err := c.store.writeTopicLocked(before, topic, now, "memory_agent", memoryDocsSources(input)); err != nil {
				return memoryDocsRewriteResult{docs: proposed, accepted: true, forget: forget}, err
			}
		}
	}
	for slug := range run.used {
		used = append(used, slug)
	}
	if err := c.store.touchTopicsLocked(used, now); err != nil {
		c.logf("[memory-docs] record topic use failed: %v", err)
	}
	if err := c.store.redactLedgerLocked(run.forgotten); err != nil {
		return memoryDocsRewriteResult{docs: proposed, accepted: true, forget: forget}, err
	}
	return memoryDocsRewriteResult{docs: proposed, accepted: true, forget: forget}, nil
}

// removedDocLines returns every normalized document line removed or replaced
// between the start of the run and its proposed state.
func removedDocLines(beforeDocs, afterDocs memoryDocs, beforeTopics, afterTopics map[string]memoryTopic) []forgottenLine {
	var removed []forgottenLine
	for _, line := range lineDifference(memoryDocLines(beforeDocs.User), memoryDocLines(afterDocs.User)) {
		removed = append(removed, forgottenLine{File: "user.md", Line: line})
	}
	for _, line := range lineDifference(memoryDocLines(beforeDocs.Now), memoryDocLines(afterDocs.Now)) {
		removed = append(removed, forgottenLine{File: "now.md", Line: line})
	}
	slugs := make([]string, 0, len(beforeTopics))
	for slug := range beforeTopics {
		slugs = append(slugs, slug)
	}
	sort.Strings(slugs)
	for _, slug := range slugs {
		after := afterTopics[slug]
		if beforeTopics[slug] == after {
			continue
		}
		file := memoryTopicsDir + "/" + slug + ".md"
		for _, line := range lineDifference(memoryDocLines(beforeTopics[slug].Body), memoryDocLines(after.Body)) {
			removed = append(removed, forgottenLine{File: file, Line: line})
		}
	}
	return removed
}

var documentTools = workerTools[memoryAgentRun, memoryAgentAction]{
	"view": {"Show a document: user.md, now.md or topics/<slug>.md.",
		objectArgsSchema(map[string]any{"file": stringArgSchema(`"user.md", "now.md" or "topics/<slug>.md"`)}, "file"), (*memoryAgentRun).view},
	"search": {"Search the documents, topics and saved records for related entries; returns record ids.",
		objectArgsSchema(map[string]any{"query": stringArgSchema("Words to search for")}, "query"), func(r *memoryAgentRun, a memoryAgentAction) string { return r.search(a.Query) }},
	"edit": {`Add, change or remove one entry. op "add" adds line; adding to a topic that does not exist creates it. op "replace" changes the exact existing line old to line. op "delete" removes the exact existing line old.`,
		objectArgsSchema(map[string]any{
			"file": stringArgSchema(`"user.md", "now.md" or "topics/<slug>.md"`),
			"op":   stringEnumArgSchema("add, replace or delete", "add", "replace", "delete"),
			"line": stringArgSchema(`New entry, starting with "- "`),
			"old":  stringArgSchema("Exact existing line, for replace and delete"),
		}, "file", "op"), func(r *memoryAgentRun, action memoryAgentAction) string {
			result := r.edit(action)
			if !strings.HasSuffix(result, ": ok") && !strings.HasSuffix(result, ": entry already exists") {
				r.rejected = true
			}
			if (action.Op == "delete" || action.Op == "replace") && strings.HasSuffix(result, ": ok") {
				if lost := r.droppedLines(r.initialDocs); len(lost) > 0 {
					return result + "\nRestore these missing details unless finished, forgotten or corrected:\n" + strings.Join(lost, "\n")
				}
			}
			return result
		}},
	"forget": {"Only when the user asks to forget something, delete it everywhere: the entries and the saved records that state it. Use only record ids returned by search or listed in the input. Also use record_ids alone for records that state something the user corrected. Never forget a new record you were asked to integrate.",
		objectArgsSchema(map[string]any{
			"file":       stringArgSchema(`"user.md" or "now.md"`),
			"lines":      stringArrayArgSchema("Exact existing lines to delete"),
			"record_ids": stringArrayArgSchema("Ids of saved records that state the forgotten or corrected fact"),
		}), (*memoryAgentRun).forgetContent},
	"topic": {"Set a topic's summary, end date or state. Every new topic needs a summary. Slugs use lowercase letters, digits and hyphens.",
		objectArgsSchema(map[string]any{
			"file":    stringArgSchema("topics/<slug>.md"),
			"summary": stringArgSchema("One-line summary shown in the topic index"),
			"until":   stringArgSchema("Optional end date of a time-bound matter, YYYY-MM-DD"),
			"state":   stringEnumArgSchema("Optional topic state", "active", "archived"),
		}, "file"), (*memoryAgentRun).setTopic},
}

func (r *memoryAgentRun) view(action memoryAgentAction) string {
	text, ok := r.file(action.File)
	if !ok {
		return "view: unknown file " + action.File
	}
	if slug := topicSlugFromFile(action.File); slug != "" {
		r.used[slug] = true
	}
	if text == "" {
		return action.File + " is empty"
	}
	return action.File + ":\n" + text
}

func (r *memoryAgentRun) file(name string) (string, bool) {
	switch strings.TrimSpace(name) {
	case "user.md":
		return r.docs.User, true
	case "now.md":
		return r.docs.Now, true
	}
	if slug := topicSlugFromFile(name); slug != "" {
		return r.topics[slug].Body, true
	}
	return "", false
}

func (r *memoryAgentRun) setFile(name, text string) {
	switch strings.TrimSpace(name) {
	case "user.md":
		r.docs.User = text
	case "now.md":
		r.docs.Now = text
	default:
		slug := topicSlugFromFile(name)
		topic, ok := r.topics[slug]
		if !ok {
			topic = memoryTopic{Slug: slug, State: "active"}
		}
		topic.Body = text
		r.topics[slug] = topic
		r.used[slug] = true
	}
}

func memoryAgentFileLimit(name string) int {
	switch strings.TrimSpace(name) {
	case "user.md":
		return memoryDocsUserMaxRunes
	case "now.md":
		return memoryDocsNowMaxRunes
	}
	return memoryTopicMaxRunes
}

// setTopic changes a topic's summary, end date or state.
func (r *memoryAgentRun) setTopic(action memoryAgentAction) string {
	slug := topicSlugFromFile(action.File)
	if slug == "" {
		return "topic: file must be topics/<slug>.md with a lowercase slug"
	}
	topic, ok := r.topics[slug]
	if !ok {
		topic = memoryTopic{Slug: slug, State: "active"}
	}
	if summary := strings.TrimSpace(action.Summary); summary != "" {
		topic.Summary = strings.Join(strings.Fields(summary), " ")
	}
	if until := strings.TrimSpace(action.Until); until != "" {
		if _, err := time.Parse("2006-01-02", until); err != nil {
			return "topic: until must be YYYY-MM-DD"
		}
		topic.Until = until
	}
	switch strings.TrimSpace(action.State) {
	case "":
	case "active", "archived":
		topic.State = strings.TrimSpace(action.State)
	default:
		return "topic: state must be active or archived"
	}
	r.topics[slug] = topic
	r.used[slug] = true
	return "topic " + slug + ": ok"
}

// validateTopics rejects a run that leaves a changed topic without a
// summary.
// droppedLines returns entries of the documents and topics at the start of
// the run that are gone at the end, were not forgotten, and whose wording is
// mostly absent from everything that remains. A corrected value keeps most
// of its line and is not reported; a detail lost in a merge is.
func (r *memoryAgentRun) droppedLines(original memoryDocs) []string {
	var before, after []string
	before = append(append(before, memoryDocLines(original.User)...), memoryDocLines(original.Now)...)
	after = append(append(after, memoryDocLines(r.docs.User)...), memoryDocLines(r.docs.Now)...)
	for _, topic := range r.original {
		before = append(before, memoryDocLines(topic.Body)...)
	}
	for _, topic := range r.topics {
		after = append(after, memoryDocLines(topic.Body)...)
		after = append(after, topic.Summary)
	}
	forgotten := make(map[string]bool, len(r.forgotten))
	for _, line := range r.forgotten {
		forgotten[memoryDocMatchKey(line)] = true
	}
	remaining := memoryTextUnits(strings.Join(after, "\n"))
	var dropped []string
	for _, line := range lineDifference(before, after) {
		if forgotten[memoryDocMatchKey(line)] {
			continue
		}
		units := memoryTextUnits(line)
		if len(units) == 0 {
			continue
		}
		kept := 0
		for unit := range units {
			if remaining[unit] {
				kept++
			}
		}
		if kept*10 < len(units)*6 {
			dropped = append(dropped, line)
		}
	}
	return dropped
}

// memoryTextUnits splits text into lowercased Latin words and numbers and
// pairs of adjacent Han characters, which compare Chinese and English
// wording without a tokenizer.
func memoryTextUnits(text string) map[string]bool {
	units := map[string]bool{}
	var word []rune
	var prevHan rune
	flush := func() {
		if len(word) > 0 {
			units[strings.ToLower(string(word))] = true
			word = word[:0]
		}
	}
	for _, r := range text {
		switch {
		case unicode.Is(unicode.Han, r):
			flush()
			if prevHan != 0 {
				units[string([]rune{prevHan, r})] = true
			}
			prevHan = r
			continue
		case unicode.IsLetter(r) || unicode.IsDigit(r):
			word = append(word, r)
		default:
			flush()
		}
		prevHan = 0
	}
	flush()
	return units
}

func (r *memoryAgentRun) validateTopics() string {
	for slug, topic := range r.topics {
		if before, ok := r.original[slug]; ok && before == topic {
			continue
		}
		if topic.Summary == "" {
			return "topics/" + slug + ".md has no summary"
		}
	}
	return ""
}

func (r *memoryAgentRun) edit(action memoryAgentAction) string {
	text, ok := r.file(action.File)
	if !ok {
		return "edit: unknown file " + action.File
	}
	lines := memoryDocLines(text)
	if strings.ContainsAny(strings.TrimSpace(action.Line), "\r\n") {
		return "edit rejected: single-entry edit must not contain multiple lines"
	}
	line := normalizeMemoryDocList(action.Line)
	old := normalizeMemoryDocList(action.Old)
	index := -1
	if old != "" {
		for i, existing := range lines {
			if existing == old {
				index = i
				break
			}
		}
	}
	switch action.Op {
	case "add":
		if line == "" {
			return "edit add: line must start with \"- \""
		}
		for _, existing := range lines {
			if existing == line {
				return "edit add: entry already exists"
			}
		}
		lines = append(lines, line)
	case "replace":
		if index < 0 {
			return "edit replace: old line not found in " + action.File
		}
		if line == "" {
			return "edit replace: line must start with \"- \""
		}
		lines[index] = line
	case "delete":
		if index < 0 {
			return "edit delete: old line not found in " + action.File
		}
		lines = append(lines[:index], lines[index+1:]...)
	default:
		return "edit: op must be add, replace or delete"
	}
	next := strings.Join(lines, "\n")
	limit := memoryAgentFileLimit(action.File)
	if n := utf8.RuneCountInString(next); n > limit {
		return fmt.Sprintf("edit rejected: %s would have %d characters, limit %d", action.File, n, limit)
	}
	r.setFile(action.File, next)
	r.edits++
	return "edit " + action.Op + ": ok"
}

// search scores document lines and saved records by shared terms.
func (r *memoryAgentRun) search(query string) string {
	terms := splitSearchTerms(query)
	if len(terms) == 0 {
		return "search: empty query"
	}
	score := func(text string) int {
		lower := strings.ToLower(text)
		n := 0
		for _, term := range terms {
			if strings.Contains(lower, strings.ToLower(term)) {
				n++
			}
		}
		return n
	}
	type hit struct {
		text     string
		recordID string
		score    int
	}
	var hits []hit
	files := []string{"user.md", "now.md"}
	for slug := range r.topics {
		files = append(files, memoryTopicsDir+"/"+slug+".md")
	}
	sort.Strings(files[2:])
	for _, file := range files {
		text, _ := r.file(file)
		for _, line := range memoryDocLines(text) {
			if s := score(line); s > 0 {
				hits = append(hits, hit{text: file + ": " + line, score: s})
			}
		}
		if slug := topicSlugFromFile(file); slug != "" {
			if s := score(r.topics[slug].Summary); s > 0 {
				hits = append(hits, hit{text: file + " (summary): " + r.topics[slug].Summary, score: s})
			}
		}
	}
	for _, record := range r.records {
		if s := score(record.Content); s > 0 {
			hits = append(hits, hit{
				text:     fmt.Sprintf("record %s (%s): %s", record.ID, record.Type, record.Content),
				recordID: record.ID,
				score:    s,
			})
		}
	}
	if len(hits) == 0 {
		return "search: no matches for " + query
	}
	sort.SliceStable(hits, func(i, j int) bool { return hits[i].score > hits[j].score })
	if len(hits) > memoryAgentSearchResults {
		hits = hits[:memoryAgentSearchResults]
	}
	lines := make([]string, len(hits))
	for i, h := range hits {
		lines[i] = h.text
		if h.recordID != "" {
			r.seenIDs[h.recordID] = true
		}
	}
	return "search results:\n" + strings.Join(lines, "\n")
}

// forgetContent deletes entries and marks records for deletion. The texts of
// both are redacted from the ledger when the run is committed.
func (r *memoryAgentRun) forgetContent(action memoryAgentAction) string {
	var results []string
	applied := false
	for _, line := range action.Lines {
		result := r.edit(memoryAgentAction{File: action.File, Op: "delete", Old: line})
		if strings.HasSuffix(result, ": ok") {
			r.forgotten = append(r.forgotten, normalizeMemoryDocList(line))
			applied = true
		}
		results = append(results, result)
	}
	for _, id := range action.RecordIDs {
		id = strings.TrimSpace(id)
		if _, ok := r.deletable[id]; !ok || !r.seenIDs[id] {
			results = append(results, "forget: "+id+" is not a record returned by search or listed in the input")
			continue
		}
		r.forget = append(r.forget, id)
		applied = true
		for _, record := range r.records {
			if record.ID == id {
				r.forgotten = append(r.forgotten, record.Content)
			}
		}
		results = append(results, "forget: record "+id+" will be deleted")
	}
	if applied {
		r.forgetRejected = false
	}
	if len(results) == 0 {
		return "forget: give lines or record_ids"
	}
	return strings.Join(results, "\n")
}
