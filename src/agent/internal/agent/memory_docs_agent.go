package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	agentmessages "aico-agent/internal/agent/messages"
	"aico-agent/internal/agent/model"

	"github.com/tmc/langchaingo/llms"
)

// The memory agent maintains the user documents in several steps instead of
// one rewrite. Each step it returns JSON actions; code runs them against a
// working copy and returns the results. Edits change single entries, so the
// documents are never regenerated wholesale, and every edit is checked when
// it is made. The working copy is committed only after the whole run passes
// the same validation as a single rewrite. The protocol is plain JSON rather
// than provider tool calling so every model behaves the same.
const (
	memoryAgentMaxSteps   = 6
	memoryAgentMaxActions = 24
	// A model that reasons by default spends output tokens before it
	// answers, so a step has room for that and one retry with twice as much.
	memoryAgentStepMaxTokens = 4000
	memoryAgentTimeout       = 90 * time.Second
	memoryAgentSearchResults = 8
)

const memoryAgentInstructions = `You maintain two short memory documents about the user of a personal assistant, using tools. You see the documents, the user's new messages and new saved records. Work in steps. In each step return JSON {"actions": [...], "done": false}; you receive the results, then continue. When finished return {"actions": [], "done": true}.

Documents:
- user.md: stable facts about the user: identity, how to address them, preferences, rules, addresses, people in their life, work, health constraints such as allergies.
- now.md: what the user is dealing with now: trips, plans, appointments, deadlines, things they wait for. Use absolute dates from current_time; a date the user gives without a year is its next occurrence on or after current_time.
- topics/<slug>.md: background that does not need to be in front of the assistant every turn, one subject per file, such as a relative, a project or a finished trip. Each topic has a one-line summary that appears in the topic index. Only user.md and now.md are always read; a topic is read only when the assistant searches for it.
Keep what the user may ask about next in user.md and now.md: an ongoing or upcoming matter stays in now.md with its date, place, times, bookings and people, even when a topic holds more about it. Move a matter into a topic once it is finished, or move background details when space is short.
Each entry is one line starting with "- ", written as a statement about the user in the user's language, such as "- 用户希望回复尽量简短".

Tools (each action is an object with "tool" and its fields):
- {"tool": "view", "file": "user.md" | "now.md" | "topics/<slug>.md"}: show a document.
- {"tool": "search", "query": "words"}: search the documents, topics and saved records for related entries; returns record ids.
- {"tool": "edit", "file": "user.md" | "now.md" | "topics/<slug>.md", "op": "add", "line": "- ..."}: add an entry. Adding to a topic that does not exist creates it.
- {"tool": "topic", "file": "topics/<slug>.md", "summary": "one line", "until": "YYYY-MM-DD" (optional end date of a time-bound matter), "state": "active" | "archived" (optional)}: set a topic's summary, end date or state. Every new topic needs a summary. Slugs use lowercase letters, digits and hyphens.
- {"tool": "edit", "file": ..., "op": "replace", "old": "- exact existing line", "line": "- new line"}: change an entry.
- {"tool": "edit", "file": ..., "op": "delete", "old": "- exact existing line"}: remove an entry.
- {"tool": "forget", "file": "user.md" | "now.md", "lines": ["- exact existing line"], "record_ids": ["id"]}: when the user asks to forget something, delete it everywhere: the entries and the saved records that state it. Use only record ids returned by search or listed in the input. Also use record_ids alone for records that state something the user corrected.

Rules:
- Only the user's own words in new_user_messages and new_records may add or change entries. Assistant replies are not evidence.
- Every new record must end up in user.md, now.md or a topic unless it is small talk, a secret or no longer true: the record itself is deleted after this run.
- Before adding, search for an existing entry on the same subject; replace it instead of adding a duplicate. When you merge entries into one line, the merged line must keep every detail of the lines it replaces: dates, times, places, bookings, names and numbers. Keep different facts separate even on one subject, such as the user's own address and a relative's address.
- When the user corrects something, replace the old entry and forget the records that state the old version. When the user asks to forget something, use forget.
- Remove now.md entries whose date has passed.
- Do not record small talk, passing remarks without lasting value, one-off requests, questions to the assistant, or secrets such as passwords and codes.
- Change nothing the input does not support. If nothing needs to change, return done immediately.
- user.md must stay under 2000 characters, now.md under 1500 and each topic under 3000. When space is short, move details into a topic rather than dropping them. Keep the topic index to about 30 topics by merging or archiving topics that no longer matter.`

type memoryAgentAction struct {
	Tool      string   `json:"tool"`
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

type memoryAgentStep struct {
	Actions []memoryAgentAction `json:"actions"`
	Done    bool                `json:"done"`
}

// memoryAgentRun holds the working copy and what the run may touch.
type memoryAgentRun struct {
	docs      memoryDocs
	records   []memoryDocsRecord
	deletable map[string]int
	seenIDs   map[string]bool
	forget    []string
	forgotten []string
	edits     int
	topics    map[string]memoryTopic
	original  map[string]memoryTopic
	used      map[string]bool
}

func (c *memoryDocsConsolidator) agentRewrite(ctx context.Context, current memoryDocs, input memoryDocsInput, records []memoryDocsRecord, now time.Time, deletable map[string]int) (memoryDocsRewriteResult, error) {
	started := time.Now()
	ctx, cancel := context.WithTimeout(ctx, memoryAgentTimeout)
	defer cancel()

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
	run := &memoryAgentRun{docs: current, records: records, deletable: deletable, seenIDs: map[string]bool{}, topics: topics, original: original, used: map[string]bool{}}
	// The consolidator already limits new records to one batch that fits the
	// input and action budgets; later batches arrive in later runs.
	newRecords := input.SavedRecords
	for _, record := range newRecords {
		run.seenIDs[record.ID] = true
	}
	opening, _ := json.Marshal(map[string]any{
		"current_time":       input.CurrentTime,
		"user_md":            current.User,
		"now_md":             current.Now,
		"new_user_messages":  input.NewUserMessages,
		"new_records":        newRecords,
		"saved_record_count": len(records),
		"topic_index":        topicIndex,
	})
	messages := []llms.MessageContent{
		llms.TextParts(llms.ChatMessageTypeSystem, memoryAgentInstructions),
		llms.TextParts(llms.ChatMessageTypeHuman, string(opening)),
	}
	actions, steps := 0, 0
	var totalUsage memoryAgentUsage
	completed, reviewed := false, false
	// review asks the agent once, when it first reports done, about entries
	// it removed whose details appear nowhere in the documents or topics, so
	// a merge cannot silently drop a hotel or a time. It reports whether the
	// run should stop.
	review := func(content string, results []string) bool {
		if reviewed || steps >= memoryAgentMaxSteps {
			return true
		}
		reviewed = true
		dropped := run.droppedLines(current)
		if len(dropped) == 0 {
			return true
		}
		payload, _ := json.Marshal(map[string]any{
			"results": results,
			"check":   "These entries were removed and their details no longer appear in any document or topic. If each is finished, no longer true, forgotten or corrected, return {\"actions\": [], \"done\": true}. Otherwise restore the missing details, for example by replacing the merged line with one that keeps them.",
			"removed": dropped,
		})
		messages = append(messages, llms.TextParts(llms.ChatMessageTypeAI, content),
			llms.TextParts(llms.ChatMessageTypeHuman, string(payload)))
		return false
	}
	for steps < memoryAgentMaxSteps && actions < memoryAgentMaxActions {
		steps++
		stepStarted := time.Now()
		content, stepUsage, err := c.generateMemoryJSON(ctx, messages, memoryAgentStepMaxTokens)
		totalUsage.add(stepUsage)
		if err != nil {
			return memoryDocsRewriteResult{docs: current}, fmt.Errorf("memory agent step %d: %w", steps, err)
		}
		var step memoryAgentStep
		if err := json.Unmarshal([]byte(extractJSONObject(content)), &step); err != nil {
			c.logf("[memory-docs] agent step=%d invalid_json tokens=in:%d/cached:%d/out:%d in %s",
				steps, stepUsage.input, stepUsage.cached, stepUsage.output, time.Since(stepStarted).Round(time.Millisecond))
			messages = append(messages, llms.TextParts(llms.ChatMessageTypeAI, content),
				llms.TextParts(llms.ChatMessageTypeHuman, "Invalid JSON. Return {\"actions\": [...], \"done\": false} or {\"actions\": [], \"done\": true}."))
			continue
		}
		if len(step.Actions) == 0 {
			stop := review(content, nil)
			c.logf("[memory-docs] agent step=%d actions=[] done=%t review=%t tokens=in:%d/cached:%d/out:%d in %s",
				steps, step.Done, !stop, stepUsage.input, stepUsage.cached, stepUsage.output, time.Since(stepStarted).Round(time.Millisecond))
			if stop {
				completed = true
				break
			}
			continue
		}
		budgetExhausted := false
		results := make([]string, 0, len(step.Actions))
		summaries := make([]string, 0, len(step.Actions))
		for _, action := range step.Actions {
			if actions >= memoryAgentMaxActions {
				budgetExhausted = true
				results = append(results, "action budget exhausted")
				summaries = append(summaries, "budget_exhausted")
				break
			}
			actions++
			res := run.do(action)
			results = append(results, res)
			summaries = append(summaries, memoryAgentActionSummary(action, res))
		}
		if step.Done {
			if budgetExhausted {
				c.logf("[memory-docs] agent step=%d actions=[%s] done=true review=false budget_exhausted=true tokens=in:%d/cached:%d/out:%d in %s",
					steps, strings.Join(summaries, ", "), stepUsage.input, stepUsage.cached, stepUsage.output, time.Since(stepStarted).Round(time.Millisecond))
				break
			}
			stop := review(content, results)
			c.logf("[memory-docs] agent step=%d actions=[%s] done=true review=%t tokens=in:%d/cached:%d/out:%d in %s",
				steps, strings.Join(summaries, ", "), !stop, stepUsage.input, stepUsage.cached, stepUsage.output, time.Since(stepStarted).Round(time.Millisecond))
			if stop {
				completed = true
				break
			}
			continue
		}
		c.logf("[memory-docs] agent step=%d actions=[%s] done=false review=false tokens=in:%d/cached:%d/out:%d in %s",
			steps, strings.Join(summaries, ", "), stepUsage.input, stepUsage.cached, stepUsage.output, time.Since(stepStarted).Round(time.Millisecond))
		payload, _ := json.Marshal(map[string]any{"results": results})
		messages = append(messages, llms.TextParts(llms.ChatMessageTypeAI, content),
			llms.TextParts(llms.ChatMessageTypeHuman, string(payload)))
	}
	// A run that ran out of steps or actions stopped partway through its
	// records; committing half of it and resending the batch would duplicate
	// entries, so it counts as a rejected run and the batch is retried whole.
	if !completed {
		c.logf("[memory-docs] rejected agent run after %d steps: did not finish within %d steps and %d actions", steps, memoryAgentMaxSteps, memoryAgentMaxActions)
		return memoryDocsRewriteResult{docs: current}, nil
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
		c.logf("[memory-docs] rejected agent run after %d steps: %s", steps, reason)
		return memoryDocsRewriteResult{docs: current}, nil
	}

	c.store.mu.Lock()
	liveDocs, err := c.store.readLocked()
	if err != nil {
		c.store.mu.Unlock()
		return memoryDocsRewriteResult{docs: current}, err
	}
	liveTopics, err := c.store.readTopicsLocked()
	if err != nil {
		c.store.mu.Unlock()
		return memoryDocsRewriteResult{docs: current}, err
	}
	if liveDocs != current {
		c.store.mu.Unlock()
		return memoryDocsRewriteResult{docs: liveDocs, conflict: true}, nil
	}
	for slug, topic := range run.topics {
		before, existed := run.original[slug]
		if !existed || before != topic {
			if liveTopic, liveOK := liveTopics[slug]; liveOK != existed || liveTopic != before {
				c.store.mu.Unlock()
				return memoryDocsRewriteResult{docs: liveDocs, conflict: true}, nil
			}
		}
	}
	if proposed != current {
		if err := c.store.writeLocked(current, proposed, now, "memory_agent", memoryDocsSources(input)); err != nil {
			c.store.mu.Unlock()
			return memoryDocsRewriteResult{docs: current}, err
		}
	}
	var used []string
	for slug, topic := range run.topics {
		if before, ok := run.original[slug]; !ok || before != topic {
			if err := c.store.writeTopicLocked(before, topic, now, "memory_agent", memoryDocsSources(input)); err != nil {
				c.store.mu.Unlock()
				return memoryDocsRewriteResult{docs: proposed, accepted: true}, err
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
		c.store.mu.Unlock()
		return memoryDocsRewriteResult{docs: proposed, accepted: true}, err
	}
	c.store.mu.Unlock()

	deleted := 0
	for _, id := range run.forget {
		if c.longTerm != nil && c.longTerm.Purge(ctx, id) == nil {
			deleted++
		}
	}
	c.logf("[memory-docs] agent run steps=%d actions=%d edits=%d deleted_records=%d user=%d now=%d runes material=%d records=%d tokens=in:%d/cached:%d/out:%d in %s",
		steps, actions, run.edits, deleted, utf8.RuneCountInString(proposed.User), utf8.RuneCountInString(proposed.Now),
		len(input.NewUserMessages), len(input.SavedRecords), totalUsage.input, totalUsage.cached, totalUsage.output, time.Since(started).Round(time.Millisecond))
	return memoryDocsRewriteResult{docs: proposed, accepted: true}, nil
}

// do runs one action against the working copy and describes the result.
func (r *memoryAgentRun) do(action memoryAgentAction) string {
	switch action.Tool {
	case "view":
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
	case "search":
		return r.search(action.Query)
	case "edit":
		return r.edit(action)
	case "forget":
		return r.forgetContent(action)
	case "topic":
		return r.setTopic(action)
	default:
		return "unknown tool " + action.Tool
	}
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
	for _, line := range action.Lines {
		result := r.edit(memoryAgentAction{File: action.File, Op: "delete", Old: line})
		if strings.HasSuffix(result, ": ok") {
			r.forgotten = append(r.forgotten, line)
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
		for _, record := range r.records {
			if record.ID == id {
				r.forgotten = append(r.forgotten, record.Content)
			}
		}
		results = append(results, "forget: record "+id+" will be deleted")
	}
	if len(results) == 0 {
		return "forget: give lines or record_ids"
	}
	return strings.Join(results, "\n")
}

type memoryAgentUsage struct {
	input  int
	cached int
	output int
}

func (u *memoryAgentUsage) add(other memoryAgentUsage) {
	u.input += other.input
	u.cached += other.cached
	u.output += other.output
}

func memoryAgentUsageFromResponse(resp *llms.ContentResponse) memoryAgentUsage {
	if resp == nil || len(resp.Choices) == 0 || resp.Choices[0] == nil {
		return memoryAgentUsage{}
	}
	info := resp.Choices[0].GenerationInfo
	if len(info) == 0 {
		return memoryAgentUsage{}
	}
	var u memoryAgentUsage
	if parsed := agentmessages.UsageFromGenerationInfo(info); parsed != nil {
		u.input = parsed.InputTokens
		u.output = parsed.OutputTokens
	}
	for _, key := range []string{"cached_tokens", "cache_read_input_tokens", "cached_prompt_tokens"} {
		if n, ok := memoryAgentUsageInt(info[key]); ok && n > 0 {
			u.cached = n
			break
		}
	}
	return u
}

func memoryAgentUsageInt(value any) (int, bool) {
	switch v := value.(type) {
	case int:
		return v, true
	case int32:
		return int(v), true
	case int64:
		return int(v), true
	case float64:
		return int(v), true
	case float32:
		return int(v), true
	default:
		return 0, false
	}
}

func memoryAgentActionSummary(action memoryAgentAction, result string) string {
	name := strings.TrimSpace(action.Tool)
	if name == "" {
		name = "unknown"
	}
	switch name {
	case "edit":
		if op := strings.TrimSpace(action.Op); op != "" {
			name += "." + op
		}
		if f := strings.TrimSpace(action.File); f != "" {
			name += "(" + f + ")"
		}
	case "view", "topic", "forget":
		if f := strings.TrimSpace(action.File); f != "" {
			name += "(" + f + ")"
		}
	}
	status := "ok"
	switch {
	case strings.HasPrefix(result, "search: no matches"):
		status = "empty"
	case strings.HasPrefix(result, "search results:"):
		status = "hits"
	case strings.Contains(result, "unknown ") || strings.Contains(result, "is required") ||
		strings.Contains(result, "not found") || strings.Contains(result, "is not a record") ||
		strings.Contains(result, "exceeds") || strings.Contains(result, "invalid "):
		status = "err"
	}
	return name + ":" + status
}

// generateMemoryJSON asks the model for a JSON answer. When reasoning uses up
// the output budget before the answer, it retries once with twice the
// budget and a request to answer directly.
func (c *memoryDocsConsolidator) generateMemoryJSON(ctx context.Context, messages []llms.MessageContent, maxTokens int) (string, memoryAgentUsage, error) {
	return generateMemoryJSON(ctx, c.model, messages, maxTokens, c.logf)
}

func generateMemoryJSON(ctx context.Context, m model.Model, messages []llms.MessageContent, maxTokens int, logf func(string, ...any)) (string, memoryAgentUsage, error) {
	response, err := m.GenerateContent(ctx, messages, llms.WithJSONMode(), llms.WithMaxTokens(maxTokens))
	if err != nil {
		return "", memoryAgentUsage{}, err
	}
	usage := memoryAgentUsageFromResponse(response)
	content, err := memoryMergeResponseContent(response, maxTokens)
	if !errors.Is(err, errMemoryMergeTruncated) {
		return content, usage, err
	}
	if logf != nil {
		logf("[memory-docs] output truncated at %d tokens; retrying with %d", maxTokens, maxTokens*2)
	}
	retry := append(append([]llms.MessageContent{}, messages...),
		llms.TextParts(llms.ChatMessageTypeHuman, "Your previous answer ran out of output tokens before the JSON. Answer with the JSON only, without long reasoning."))
	response, err = m.GenerateContent(ctx, retry, llms.WithJSONMode(), llms.WithMaxTokens(maxTokens*2))
	if err != nil {
		return "", usage, err
	}
	usage.add(memoryAgentUsageFromResponse(response))
	content, err = memoryMergeResponseContent(response, maxTokens*2)
	return content, usage, err
}
