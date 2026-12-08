package agent

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"aico-agent/internal/agent/agentpath"
	"aico-agent/internal/agent/contextmanager"
	"aico-agent/internal/agent/messages"
	"aico-agent/internal/agent/model"
	"aico-agent/internal/agenttask"
)

const memoryDocsEnvVar = "AICO_MEMORY_CONSOLIDATION"

// Document maintenance reads user messages and saved records into user.md and now.md.
const (
	memoryDocsUserMaxRunes      = 2000
	memoryDocsNowMaxRunes       = 1500
	memoryDocsMaterialLimit     = 40
	memoryDocsRecordLimit       = 200
	memoryDocsFactLimit         = 50
	memoryDocsMinRemovableLines = 3
	memoryDocsRecordBatchChars  = 12000
	memoryAgentRecordBatchMax   = 12
	// Records saved since the last consolidation that the prompt lists
	// until the worker merges them.
	memoryDocsUnmergedPromptRecords = 20
	memoryDocsUnmergedPromptRunes   = 2000
	// Consecutive definitive failures on the same material before it is
	// dropped. Outages and cancellation are not counted.
	memoryDocsMaxFailures = 3
)

// memoryDocsEnabled reports whether the document memory layer is active.
// The agent document consolidation layer is now the sole production mode.
func memoryDocsEnabled() bool {
	return true
}

type memoryDocs struct {
	User string `json:"user_md"`
	Now  string `json:"now_md"`
}

func (d memoryDocs) empty() bool {
	return strings.TrimSpace(d.User) == "" && strings.TrimSpace(d.Now) == ""
}

// memoryDocsMaterial is one user message waiting to be consolidated.
type memoryDocsMaterial struct {
	At   string `json:"at"`
	Text string `json:"text"`
}

// memoryDocsState records which store contents the documents already reflect.
type memoryDocsState struct {
	LongTerm       string `json:"long_term"`
	Temporary      string `json:"temporary"`
	ConsolidatedAt string `json:"consolidated_at,omitempty"`
	// Records maps each saved record already consolidated to its revision,
	// and RecordCreatedAt records its creation time so a replacement saved
	// later under the same id at revision 1 is recognized as new work.
	Records         map[string]int    `json:"records,omitempty"`
	RecordCreatedAt map[string]string `json:"record_created_at,omitempty"`
	// RecordsPending reports that changed records did not fit one batch and
	// wait for the next run.
	RecordsPending bool `json:"records_pending,omitempty"`
	// Failures counts consecutive definitive failures of the material named by
	// FailedMaterial. Different material starts a new count.
	Failures       int    `json:"failures,omitempty"`
	FailedMaterial string `json:"failed_material,omitempty"`
	// PendingForgets are the removals that committed forgets still owe. Each
	// is recorded before its run publishes the documents and settled once
	// its records are deleted and the ledger redacted. Each run first retries
	// them, and their records are kept out of consolidation meanwhile.
	PendingForgets []forgetIntent `json:"pending_forgets,omitempty"`
	// Cursors maps each session folder to the timestamp of the last message
	// already consolidated. Material is read only after it, so a conversation
	// is consolidated once and never reprocessed.
	Cursors map[string]string `json:"cursors,omitempty"`
	// MaterialPending reports that more session messages wait than one run
	// takes.
	MaterialPending bool `json:"material_pending,omitempty"`
}

var memoryDocStoreMutexes sync.Map

type memoryDocStoreLocks struct {
	mu            sync.Mutex
	consolidateMu sync.Mutex
}

// MemoryDocStore keeps the documents under <memory>/user/. mu protects short
// disk and state reads/writes and is never held across model calls;
// consolidateMu serializes background consolidations without blocking
// foreground operations.
type MemoryDocStore struct {
	dir           string
	mu            *sync.Mutex
	consolidateMu *sync.Mutex
}

func newMemoryDocStore(memoryDir string) *MemoryDocStore {
	if strings.TrimSpace(memoryDir) == "" {
		return nil
	}
	dir := filepath.Join(memoryDir, "user")
	raw, _ := memoryDocStoreMutexes.LoadOrStore(dir, &memoryDocStoreLocks{})
	locks := raw.(*memoryDocStoreLocks)
	return &MemoryDocStore{dir: dir, mu: &locks.mu, consolidateMu: &locks.consolidateMu}
}

// memoryDocStoreFor returns the document store beside a long-term store, which
// lives at <memory>/long_term.
func memoryDocStoreFor(longTerm *LongTermMemoryStore) *MemoryDocStore {
	if longTerm == nil || longTerm.RootDir() == "" {
		return nil
	}
	return newMemoryDocStore(filepath.Dir(longTerm.RootDir()))
}

func (s *MemoryDocStore) Read() (memoryDocs, error) {
	if s == nil {
		return memoryDocs{}, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.readLocked()
}

func (s *MemoryDocStore) readLocked() (memoryDocs, error) {
	var docs memoryDocs
	for _, file := range []struct {
		name   string
		target *string
	}{{"user.md", &docs.User}, {"now.md", &docs.Now}} {
		data, err := os.ReadFile(filepath.Join(s.dir, file.name))
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return memoryDocs{}, fmt.Errorf("read memory document %s: %w", file.name, err)
		}
		*file.target = strings.TrimSpace(string(data))
	}
	return docs, nil
}

// writeLocked snapshots the current documents and replaces them.
func (s *MemoryDocStore) writeLocked(previous, next memoryDocs, now time.Time, writer string, sources []string) error {
	if err := os.MkdirAll(s.dir, 0o755); err != nil {
		return fmt.Errorf("create memory document directory: %w", err)
	}
	// The ledger is written first, so a change is never applied without a
	// record of it.
	if err := s.appendLedgerLocked(map[string][2]string{
		"user.md": {previous.User, next.User},
		"now.md":  {previous.Now, next.Now},
	}, writer, sources, now); err != nil {
		return err
	}
	if err := writeFileAtomic(filepath.Join(s.dir, "user.md"), []byte(next.User+"\n"), 0o644); err != nil {
		return fmt.Errorf("write user.md: %w", err)
	}
	if err := writeFileAtomic(filepath.Join(s.dir, "now.md"), []byte(next.Now+"\n"), 0o644); err != nil {
		return fmt.Errorf("write now.md: %w", err)
	}
	return nil
}

// AppendMaterial records the user's messages from a run for the next
// consolidation. It makes no model call.
func (s *MemoryDocStore) AppendMaterial(texts []string, at time.Time) error {
	if s == nil {
		return nil
	}
	items := make([]memoryDocsMaterial, 0, len(texts))
	for _, text := range texts {
		items = append(items, memoryDocsMaterial{At: at.Format(time.RFC3339), Text: text})
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.appendMaterialLocked(items)
}

func (s *MemoryDocStore) appendMaterialLocked(items []memoryDocsMaterial) error {
	var buf bytes.Buffer
	for _, item := range items {
		item.Text = strings.TrimSpace(item.Text)
		if item.Text == "" {
			continue
		}
		line, _ := json.Marshal(item)
		buf.Write(line)
		buf.WriteByte('\n')
	}
	if buf.Len() == 0 {
		return nil
	}
	if err := os.MkdirAll(s.dir, 0o755); err != nil {
		return fmt.Errorf("create memory document directory: %w", err)
	}
	file, err := os.OpenFile(filepath.Join(s.dir, "material.jsonl"), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return fmt.Errorf("open memory material: %w", err)
	}
	defer file.Close()
	if _, err := file.Write(buf.Bytes()); err != nil {
		return fmt.Errorf("append memory material: %w", err)
	}
	return nil
}

func (s *MemoryDocStore) readMaterialLocked() ([]memoryDocsMaterial, error) {
	data, err := os.ReadFile(filepath.Join(s.dir, "material.jsonl"))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read memory material: %w", err)
	}
	var material []memoryDocsMaterial
	for _, line := range bytes.Split(data, []byte("\n")) {
		var item memoryDocsMaterial
		if json.Unmarshal(bytes.TrimSpace(line), &item) == nil && strings.TrimSpace(item.Text) != "" {
			material = append(material, item)
		}
	}
	if len(material) > memoryDocsMaterialLimit {
		material = material[:memoryDocsMaterialLimit]
	}
	return material, nil
}

// consumeMaterialLocked removes the processed entries from material.jsonl,
// each matched once by time and text, and keeps everything else, including
// entries appended while consolidation ran. It reports whether entries remain.
func (s *MemoryDocStore) consumeMaterialLocked(processed []memoryDocsMaterial) (bool, error) {
	path := filepath.Join(s.dir, "material.jsonl")
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("read memory material: %w", err)
	}
	done := make(map[memoryDocsMaterial]int, len(processed))
	for _, item := range processed {
		done[memoryDocsMaterial{At: item.At, Text: strings.TrimSpace(item.Text)}]++
	}
	var remaining []memoryDocsMaterial
	for _, line := range bytes.Split(data, []byte("\n")) {
		var item memoryDocsMaterial
		if json.Unmarshal(bytes.TrimSpace(line), &item) != nil || strings.TrimSpace(item.Text) == "" {
			continue
		}
		key := memoryDocsMaterial{At: item.At, Text: strings.TrimSpace(item.Text)}
		if done[key] > 0 {
			done[key]--
			continue
		}
		remaining = append(remaining, item)
	}
	if len(remaining) == 0 {
		if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			return false, err
		}
		return false, nil
	}
	var buf bytes.Buffer
	for _, item := range remaining {
		line, _ := json.Marshal(item)
		buf.Write(line)
		buf.WriteByte('\n')
	}
	return true, writeFileAtomic(path, buf.Bytes(), 0o644)
}

// markMaterialPending asks the memory worker for another run, after a
// consolidation was dropped because the documents changed during it.
func (c *memoryDocsConsolidator) markMaterialPending() error {
	c.store.mu.Lock()
	defer c.store.mu.Unlock()
	state := c.store.readStateLocked()
	state.MaterialPending = true
	return c.store.writeStateLocked(state)
}

func (s *MemoryDocStore) readStateLocked() memoryDocsState {
	var state memoryDocsState
	data, err := os.ReadFile(filepath.Join(s.dir, "state.json"))
	if err == nil {
		_ = json.Unmarshal(data, &state)
	}
	return state
}

func (s *MemoryDocStore) writeStateLocked(state memoryDocsState) error {
	data, _ := json.Marshal(state)
	return writeFileAtomic(filepath.Join(s.dir, "state.json"), data, 0o644)
}

// PromptSection renders the documents for the user profile section of the
// system prompt, or "" when both are empty.
func (s *MemoryDocStore) PromptSection() (string, error) {
	docs, err := s.Read()
	if err != nil {
		return "", err
	}
	s.mu.Lock()
	index := s.readIndexLocked()
	s.mu.Unlock()
	if docs.empty() && index == "" {
		return "", nil
	}
	var b strings.Builder
	if docs.User != "" {
		b.WriteString("### About the user (user.md)\n")
		b.WriteString(docs.User)
		b.WriteString("\n")
	}
	if docs.Now != "" {
		b.WriteString("### Current matters (now.md)\n")
		b.WriteString(docs.Now)
		b.WriteString("\n")
	}
	if index != "" {
		b.WriteString("### Topics (index.md; open one with recall_memory)\n")
		b.WriteString(index)
		b.WriteString("\n")
	}
	return strings.TrimSpace(b.String()), nil
}

// memoryDocsConsolidator rewrites the documents from pending material.
type memoryDocsConsolidator struct {
	// sessionFolders are the conversations whose user messages are material.
	sessionFolders []string
	store          *MemoryDocStore
	longTerm       *LongTermMemoryStore
	tasks          *agenttask.Manager
	location       *time.Location
	now            func() time.Time
	logger         *Logger
	// beforeConsume, when set, runs under the store lock just before queued
	// material is consumed. Tests use it to observe what is durable by then.
	beforeConsume func()
}

type memoryDocsInput struct {
	CurrentTime      string               `json:"current_time"`
	CurrentDocuments memoryDocs           `json:"current_documents"`
	NewUserMessages  []memoryDocsMaterial `json:"new_user_messages"`
	SavedRecords     []memoryDocsRecord   `json:"saved_records"`
	ExistingRecords  []memoryDocsRecord   `json:"existing_records,omitempty"`
}

type memoryDocsRecord struct {
	ID        string `json:"id,omitempty"`
	Type      string `json:"type"`
	Content   string `json:"content"`
	ExpiresAt string `json:"expires_at,omitempty"`
	revision  int
	createdAt string
}

// pendingForget identifies the record a forget removes: its revision and
// creation time, so a different record saved later under the same id is
// never removed in its place.
type pendingForget struct {
	Revision  int    `json:"revision"`
	CreatedAt string `json:"created_at,omitempty"`
}

func (p pendingForget) matches(record memoryDocsRecord) bool {
	return p.Revision == record.revision && (p.CreatedAt == "" || p.CreatedAt == record.createdAt)
}

// forgetIntent is what one committed forget must still remove: its records
// and the ledger text to redact. Lines are the document lines the run
// removed or replaced. If every one of them is still in its file, the run did
// not publish: the intent is dropped without removing anything, and the
// request, which a run consumes only after publishing, is consolidated again.
// If any line is already gone, publication happened (fully or partially) and
// the pending removal and redaction continue.
type forgetIntent struct {
	ID      string                   `json:"id"`
	Records map[string]pendingForget `json:"records,omitempty"`
	Lines   []forgottenLine          `json:"lines,omitempty"`
	Redact  []string                 `json:"redact,omitempty"`
}

type forgottenLine struct {
	File string `json:"file"`
	Line string `json:"line"`
}

func (i forgetIntent) pending() bool {
	return len(i.Records) > 0 || len(i.Redact) > 0
}

// pendingForgetRecords lists the records that pending forgets still remove.
func pendingForgetRecords(intents []forgetIntent) map[string]pendingForget {
	records := make(map[string]pendingForget)
	for _, intent := range intents {
		for id, record := range intent.Records {
			records[id] = record
		}
	}
	return records
}

// forgetPublishedLocked reports whether the run that recorded intent
// published any of its document removals: at least one removed line is no
// longer in its file. If every removed line is still present, the run did not
// publish.
func (s *MemoryDocStore) forgetPublishedLocked(intent forgetIntent) (bool, error) {
	if len(intent.Lines) == 0 {
		return true, nil
	}
	docs, err := s.readLocked()
	if err != nil {
		return false, err
	}
	topics, err := s.readTopicsLocked()
	if err != nil {
		return false, err
	}
	for _, forgotten := range intent.Lines {
		var text string
		switch forgotten.File {
		case "user.md":
			text = docs.User
		case "now.md":
			text = docs.Now
		default:
			text = topics[topicSlugFromFile(forgotten.File)].Body
		}
		present := false
		for _, line := range memoryDocLines(text) {
			if memoryDocMatchKey(line) == memoryDocMatchKey(forgotten.Line) {
				present = true
				break
			}
		}
		if !present {
			return true, nil
		}
	}
	return false, nil
}

// memoryDocsRewriteResult is the outcome of one rewrite or agent run: the
// documents now in effect, whether the proposal was committed, and whether it
// was dropped because the documents changed while the model was working.
type memoryDocsRewriteResult struct {
	docs     memoryDocs
	accepted bool
	conflict bool
	// keepRecords reports a committed run that had an edit rejected, so a
	// new record's content may not have reached the documents.
	keepRecords bool
	// forget is what the committed run forgot, already recorded in the
	// document state.
	forget forgetIntent
}

func mergeMemoryDocsCursors(existing, next map[string]string) map[string]string {
	merged := make(map[string]string, len(existing)+len(next))
	for folder, ts := range existing {
		merged[folder] = ts
	}
	for folder, ts := range next {
		cur, ok := merged[folder]
		if !ok || cur == "" {
			merged[folder] = ts
			continue
		}
		tCur, errCur := time.Parse(time.RFC3339Nano, cur)
		tNext, errNext := time.Parse(time.RFC3339Nano, ts)
		if errCur != nil || (errNext == nil && tNext.After(tCur)) {
			merged[folder] = ts
		}
	}
	return merged
}

// ConsolidateIfStale rewrites the documents when user messages are waiting or
// the saved records changed since the last rewrite.
// Only short disk/state sections hold store.mu; model calls run without it so
// foreground reads and tool calls are never blocked.
func (c *memoryDocsConsolidator) ConsolidateIfStale(ctx context.Context) error {
	if c == nil || c.store == nil || c.tasks == nil {
		return nil
	}
	c.store.consolidateMu.Lock()
	defer c.store.consolidateMu.Unlock()

	c.store.mu.Lock()
	queued, err := c.store.readMaterialLocked()
	if err != nil {
		c.store.mu.Unlock()
		return err
	}
	state := c.store.readStateLocked()
	docs, err := c.store.readLocked()
	c.store.mu.Unlock()
	if err != nil {
		return err
	}
	forgetting, err := c.retryPendingForget(ctx, state.PendingForgets)
	if err != nil {
		return err
	}

	fromSessions, cursors, materialPending, err := c.sessionMaterial(state.Cursors)
	if err != nil {
		return err
	}
	material := append(append([]memoryDocsMaterial{}, queued...), fromSessions...)
	recordsChanged := storeIndexSignature(c.longTerm) != state.LongTerm
	if !memoryDocsStale(len(material), recordsChanged, state, materialPending) {
		return nil
	}
	now := c.now().In(c.location)
	records, err := memoryDocsRecords(ctx, c.longTerm, memoryDocsRecordLimit)
	if err != nil {
		return err
	}
	// A record whose forget is still pending is gone as far as the documents
	// are concerned, so it is neither integrated nor shown to search.
	kept := records[:0]
	for _, record := range records {
		if pending, ok := forgetting[record.ID]; ok && pending.matches(record) {
			continue
		}
		kept = append(kept, record)
	}
	records = kept
	// Only records that are new or changed since the last rewrite are
	// integrated. Unchanged records are listed for deletion only, so content
	// the documents dropped is not read back from a record that still exists.
	type recordIdentity struct {
		revision  int
		createdAt string
	}
	var changed, existing []memoryDocsRecord
	known := make(map[string]recordIdentity, len(records))
	deletable := make(map[string]int, len(records))
	for _, record := range records {
		known[record.ID] = recordIdentity{revision: record.revision, createdAt: record.createdAt}
		deletable[record.ID] = record.revision
		revision, ok := state.Records[record.ID]
		createdAt := state.RecordCreatedAt[record.ID]
		if ok && revision == record.revision && (createdAt == "" || createdAt == record.createdAt) {
			existing = append(existing, record)
		} else {
			changed = append(changed, record)
		}
	}
	// Changed records are integrated in batches that fit both the input budget
	// and, in agent mode, the action budget. Records outside this batch stay
	// unprocessed and wait for the next run.
	batch, pending := memoryDocsRecordBatch(changed, memoryDocsRecordBatchChars, memoryAgentRecordBatchMax)

	nowBeforeUserPass := docs.Now
	accepted, processed := false, false
	// The user's own words and saved records are consolidated without any
	// third-party content, so notification text cannot reach the profile or
	// start a matter even when both kinds of material are waiting.
	if len(material) > 0 || len(batch) > 0 {
		input := memoryDocsInput{
			CurrentTime: now.Format("2006-01-02 15:04 Monday MST"), CurrentDocuments: docs,
			NewUserMessages: material, SavedRecords: batch, ExistingRecords: existing,
		}
		res, err := c.agentRewrite(ctx, docs, input, records, now, deletable)
		if err == nil && res.conflict {
			c.logf("[memory-docs] skipped commit after a source record or document changed; keeping material for retry")
			return c.markMaterialPending()
		}
		if err == nil && !res.accepted {
			err = errMemoryEditsRejected
		}
		if err != nil {
			if !memoryTaskFailedDefinitively(err) {
				return err
			}
			failures, stateErr := c.recordFailure(memoryDocsAttempt(material, batch))
			if stateErr != nil {
				return errors.Join(err, stateErr)
			}
			if failures < memoryDocsMaxFailures {
				c.logf("[memory-docs] run failed %d/%d, keeping material for retry: %v", failures, memoryDocsMaxFailures, err)
				return err
			}
			// The material is consumed and the batch is marked integrated
			// without purging, so the saved records stay searchable.
			c.logf("[memory-docs] dropped %d messages and %d records after %d failed runs: %v", len(material), len(batch), failures, err)
		} else {
			docs = res.docs
			accepted = true
			// Integrated records now live in the documents and topics. The
			// documents are committed, so the copies go even if ctx ends.
			// After a rejected edit the batch is still marked integrated, so
			// it is not consolidated again, but its records stay searchable.
			if res.keepRecords {
				c.logf("[memory-docs] kept %d records after a rejected edit", len(batch))
			} else {
				purgeCtx := context.WithoutCancel(ctx)
				for _, record := range batch {
					if record.Type != "screen_snapshot" && c.longTerm != nil {
						if err := c.longTerm.purgeRecord(purgeCtx, record.ID, record.revision, record.createdAt); err != nil && !errors.Is(err, errMemoryRevisionChanged) {
							c.logf("[memory-docs] delete migrated record %s failed: %v", record.ID, err)
						}
					}
				}
			}
		}
		processed = true
	} else if state.ConsolidatedAt == "" {
		// Nothing to consolidate on a fresh install: mark the document layer
		// initialized without spending a model call on empty input.
		accepted = true
	}
	after, afterErr := memoryDocsRecords(ctx, c.longTerm, memoryDocsRecordLimit)
	longTermSig := storeIndexSignature(c.longTerm)
	// The long-term signature is taken after this run's own deletions; a
	// record saved meanwhile is not in known and keeps the records pending.
	arrived := false
	for _, record := range after {
		if pending, ok := forgetting[record.ID]; ok && pending.matches(record) {
			continue
		}
		if identity, ok := known[record.ID]; !ok || identity.revision != record.revision || identity.createdAt != record.createdAt {
			arrived = true
		}
	}

	c.store.mu.Lock()
	defer c.store.mu.Unlock()
	// The queue may have grown while the model worked, including the same
	// session messages queued again by a history clear, so exactly the
	// processed entries are removed rather than a count from the front.
	if c.beforeConsume != nil {
		c.beforeConsume()
	}
	queueRemaining, err := c.store.consumeMaterialLocked(material)
	if err != nil {
		return err
	}
	liveState := c.store.readStateLocked()
	if docs.Now != nowBeforeUserPass {
		// Existing notification facts may now match a newly added matter.
		liveState.Temporary = ""
	}
	// A search can create or rebuild an index, and a deletion changes it, so
	// the state records the signatures after this rewrite. Records in this
	// batch take their current revision; others keep what was recorded
	// before, so changed records outside the batch stay pending.
	next := memoryDocsState{
		LongTerm: longTermSig, Temporary: liveState.Temporary,
		ConsolidatedAt:  liveState.ConsolidatedAt,
		RecordsPending:  len(pending) > 0 || arrived,
		Cursors:         mergeMemoryDocsCursors(liveState.Cursors, cursors),
		PendingForgets:  liveState.PendingForgets,
		MaterialPending: materialPending || queueRemaining,
	}
	inBatch := make(map[string]bool, len(batch))
	if processed {
		for _, record := range batch {
			inBatch[record.ID] = true
		}
	}
	if afterErr == nil {
		next.Records = make(map[string]int, len(after))
		next.RecordCreatedAt = make(map[string]string, len(after))
		for _, record := range after {
			if inBatch[record.ID] {
				identity := known[record.ID]
				next.Records[record.ID] = identity.revision
				if identity.createdAt != "" {
					next.RecordCreatedAt[record.ID] = identity.createdAt
				}
			} else if revision, ok := liveState.Records[record.ID]; ok {
				next.Records[record.ID] = revision
				if createdAt := liveState.RecordCreatedAt[record.ID]; createdAt != "" {
					next.RecordCreatedAt[record.ID] = createdAt
				}
			}
		}
	}
	// Until a rewrite has been accepted, the profile records stay in use: a
	// rejected first rewrite must not leave the user with an empty profile.
	if accepted || liveState.ConsolidatedAt != "" {
		next.ConsolidatedAt = now.Format(time.RFC3339)
	}
	if err := c.store.regenerateIndexLocked(now); err != nil {
		c.logf("[memory-docs] regenerate topic index failed: %v", err)
	}
	return c.store.writeStateLocked(next)
}

// retryPendingForget completes the forgets left by earlier runs and returns
// the records they still remove.
func (c *memoryDocsConsolidator) retryPendingForget(ctx context.Context, intents []forgetIntent) (map[string]pendingForget, error) {
	if len(intents) == 0 || c.longTerm == nil {
		return pendingForgetRecords(intents), nil
	}
	settled := make(map[string]forgetIntent, len(intents))
	var remaining []forgetIntent
	for _, intent := range intents {
		c.store.mu.Lock()
		published, err := c.store.forgetPublishedLocked(intent)
		c.store.mu.Unlock()
		if err != nil {
			return nil, err
		}
		if !published {
			c.logf("[memory-docs] dropped the forget of a run that did not publish; its request is consolidated again")
			settled[intent.ID] = forgetIntent{}
			continue
		}
		next := forgetIntent{ID: intent.ID, Records: make(map[string]pendingForget)}
		for id, record := range intent.Records {
			if err := c.longTerm.purgeRecord(ctx, id, record.Revision, record.CreatedAt); err != nil && !errors.Is(err, errMemoryRevisionChanged) {
				next.Records[id] = record
				c.logf("[memory-docs] forget record %s failed again; retrying on the next run: %v", id, err)
			}
		}
		if len(intent.Redact) > 0 {
			c.store.mu.Lock()
			err := c.store.redactLedgerLocked(intent.Redact)
			c.store.mu.Unlock()
			if err != nil {
				next.Redact = intent.Redact
				c.logf("[memory-docs] redact forgotten ledger text failed again; retrying on the next run: %v", err)
			}
		}
		settled[intent.ID] = next
		if next.pending() {
			remaining = append(remaining, next)
		}
	}
	return pendingForgetRecords(remaining), c.settleForgetIntents(settled)
}

// settleForgetIntents replaces each settled intent with what it still owes,
// dropping it when nothing is left. Other intents stay as they are.
func (c *memoryDocsConsolidator) settleForgetIntents(settled map[string]forgetIntent) error {
	if len(settled) == 0 {
		return nil
	}
	c.store.mu.Lock()
	defer c.store.mu.Unlock()
	state := c.store.readStateLocked()
	var kept []forgetIntent
	for _, intent := range state.PendingForgets {
		if next, ok := settled[intent.ID]; ok {
			if next.pending() {
				kept = append(kept, next)
			}
			continue
		}
		kept = append(kept, intent)
	}
	state.PendingForgets = kept
	return c.store.writeStateLocked(state)
}

// recordFailure counts a definitive failure of attempt and returns how many
// consecutive runs failed on that same material. A successful run writes a
// fresh state.
func (c *memoryDocsConsolidator) recordFailure(attempt string) (int, error) {
	c.store.mu.Lock()
	defer c.store.mu.Unlock()
	state := c.store.readStateLocked()
	if state.FailedMaterial != attempt {
		state.FailedMaterial, state.Failures = attempt, 0
	}
	state.Failures++
	return state.Failures, c.store.writeStateLocked(state)
}

// memoryDocsAttempt identifies the material of one run: the messages and the
// revisions of the records in its batch.
func memoryDocsAttempt(material []memoryDocsMaterial, batch []memoryDocsRecord) string {
	h := sha256.New()
	for _, m := range material {
		fmt.Fprintf(h, "m\x00%s\x00%s\x00", m.At, m.Text)
	}
	for _, r := range batch {
		fmt.Fprintf(h, "r\x00%s\x00%d\x00%s\x00", r.ID, r.revision, r.createdAt)
	}
	return hex.EncodeToString(h.Sum(nil)[:12])
}

// memoryDocsRecordBatch splits records into a first batch that fits charBudget
// characters and (when maxCount > 0) at most maxCount records, always holding
// at least one record, and the rest.
func memoryDocsRecordBatch(records []memoryDocsRecord, charBudget, maxCount int) ([]memoryDocsRecord, []memoryDocsRecord) {
	used := 0
	for i, record := range records {
		size := utf8.RuneCountInString(record.Content) + len(record.ID) + len(record.Type) + 32
		if i > 0 && ((maxCount > 0 && i >= maxCount) || used+size > charBudget) {
			return records[:i], records[i:]
		}
		used += size
	}
	return records, nil
}

// sessionMaterial returns the user's messages stored after each folder's
// cursor, oldest first and at most memoryDocsMaterialLimit, with the cursors
// that would follow them and whether more remain. Compaction summaries and
// scheduled-task prompts are not the user's words and are skipped.
func (c *memoryDocsConsolidator) sessionMaterial(previous map[string]string) ([]memoryDocsMaterial, map[string]string, bool, error) {
	cursors := make(map[string]string, len(previous))
	for folder, cursor := range previous {
		cursors[folder] = cursor
	}
	var material []memoryDocsMaterial
	pending := false
	for _, folder := range c.sessionFolders {
		list, err := contextmanager.ReadCurrentSessionMessages(folder)
		if err != nil {
			return nil, previous, false, err
		}
		after, _ := time.Parse(time.RFC3339Nano, cursors[folder])
		latest := after
		for _, message := range list {
			if message.Timestamp.IsZero() || !message.Timestamp.After(after) {
				continue
			}
			text := strings.TrimSpace(message.Content)
			if message.Role == messages.MessageRoleUser && !message.CompactionSummary && text != "" && !strings.HasPrefix(text, "Scheduled task ") {
				if len(material) >= memoryDocsMaterialLimit {
					pending = true
					break
				}
				material = append(material, memoryDocsMaterial{At: message.Timestamp.Format(time.RFC3339), Text: text})
			}
			latest = message.Timestamp
		}
		if !latest.IsZero() {
			cursors[folder] = latest.Format(time.RFC3339Nano)
		}
	}
	return material, cursors, pending, nil
}

// memoryDocsSources names the material a rewrite relied on, for the ledger.
func memoryDocsSources(input memoryDocsInput) []string {
	var sources []string
	for _, item := range input.NewUserMessages {
		sources = append(sources, "message:"+item.At)
	}
	for _, record := range input.SavedRecords {
		sources = append(sources, "record:"+record.ID)
	}
	return sources
}

// queueSessionMaterial moves the user's messages after the cursors into the
// material queue and advances the cursors, without a model call.
func (c *memoryDocsConsolidator) queueSessionMaterial() error {
	c.store.mu.Lock()
	defer c.store.mu.Unlock()
	state := c.store.readStateLocked()
	for {
		material, cursors, pending, err := c.sessionMaterial(state.Cursors)
		if err != nil {
			return err
		}
		if len(material) > 0 {
			if err := c.store.appendMaterialLocked(material); err != nil {
				return err
			}
		}
		state.Cursors = cursors
		if !pending {
			break
		}
	}
	state.MaterialPending = false
	return c.store.writeStateLocked(state)
}

// consolidated reports whether the documents have been built at least once,
// after which they replace the saved profile records even when empty.
func (s *MemoryDocStore) consolidated() bool {
	if s == nil {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.readStateLocked().ConsolidatedAt != ""
}

// validateMemoryDocs returns why a proposed rewrite must be rejected, or "".
func validateMemoryDocs(current, proposed memoryDocs, notificationOnly bool) string {
	return validateMemoryDocsMoves(current, proposed, notificationOnly, nil)
}

// validateMemoryDocsMoves is validateMemoryDocs where entries in moved, added
// to a topic in the same run, do not count as removals.
func validateMemoryDocsMoves(current, proposed memoryDocs, notificationOnly bool, moved map[string]bool) string {
	if n := utf8.RuneCountInString(proposed.User); n > memoryDocsUserMaxRunes {
		return fmt.Sprintf("user.md has %d characters", n)
	}
	if n := utf8.RuneCountInString(proposed.Now); n > memoryDocsNowMaxRunes {
		return fmt.Sprintf("now.md has %d characters", n)
	}
	for _, doc := range []struct{ name, before, after string }{
		{"user.md", current.User, proposed.User},
		{"now.md", current.Now, proposed.Now},
	} {
		before, after := memoryDocLines(doc.before), memoryDocLines(doc.after)
		// A replaced entry removes one line and adds another; only entries
		// removed without a replacement count toward the limit.
		removed := countRemovedLines(before, after) - countRemovedLines(after, before)
		for _, line := range lineDifference(before, after) {
			if moved[line] {
				removed--
			}
		}
		limit := len(before) / 4
		if limit < memoryDocsMinRemovableLines {
			limit = memoryDocsMinRemovableLines
		}
		if removed > limit {
			return fmt.Sprintf("%s would lose %d of %d lines", doc.name, removed, len(before))
		}
	}
	// Notification facts come from third parties: they may update a current
	// matter but cannot add to the profile or start a new matter.
	if notificationOnly {
		if proposed.User != current.User {
			return "notification facts changed user.md"
		}
		if len(memoryDocLines(proposed.Now)) > len(memoryDocLines(current.Now)) {
			return "notification facts added a now.md entry"
		}
	}
	return ""
}

func memoryDocsRecords(ctx context.Context, store *LongTermMemoryStore, limit int) ([]memoryDocsRecord, error) {
	return loadMemoryDocsRecords(ctx, store, limit, true)
}

func loadMemoryDocsRecords(ctx context.Context, store *LongTermMemoryStore, limit int, excludeScreenSnapshots bool) ([]memoryDocsRecord, error) {
	if store == nil {
		return nil, nil
	}
	results, err := store.Search(ctx, MemoryQuery{Limit: limit, excludeScreenSnapshot: excludeScreenSnapshots})
	if err != nil {
		return nil, err
	}
	records := make([]memoryDocsRecord, 0, len(results))
	for _, result := range results {
		content := strings.Join(strings.Fields(result.Content), " ")
		if content == "" || result.Sensitive || (excludeScreenSnapshots && result.Type == MemoryTypeScreenSnapshot) {
			continue
		}
		records = append(records, memoryDocsRecord{ID: result.ID, Type: result.Type, Content: content, ExpiresAt: result.ExpiresAt, revision: result.Revision, createdAt: result.CreatedAt})
	}
	return records, nil
}

func storeIndexSignature(store *LongTermMemoryStore) string {
	if store == nil {
		return ""
	}
	data, err := os.ReadFile(store.indexPath())
	if err != nil {
		return ""
	}
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:12])
}

func normalizeMemoryDocList(text string) string {
	lines := make([]string, 0)
	for _, line := range strings.Split(text, "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "* ") {
			line = "- " + strings.TrimSpace(line[2:])
		}
		if strings.HasPrefix(line, "- ") && strings.TrimSpace(line[2:]) != "" {
			lines = append(lines, line)
		}
	}
	return strings.Join(lines, "\n")
}

func memoryDocLines(text string) []string {
	var lines []string
	for _, line := range strings.Split(text, "\n") {
		if line = strings.TrimSpace(line); line != "" {
			lines = append(lines, line)
		}
	}
	return lines
}

func countRemovedLines(before, after []string) int {
	kept := make(map[string]int, len(after))
	for _, line := range after {
		kept[line]++
	}
	removed := 0
	for _, line := range before {
		if kept[line] > 0 {
			kept[line]--
			continue
		}
		removed++
	}
	return removed
}

// extractJSONObject trims prose or code fences around a JSON object.
func extractJSONObject(text string) string {
	start := strings.Index(text, "{")
	end := strings.LastIndex(text, "}")
	if start < 0 || end < start {
		return text
	}
	return text[start : end+1]
}

func (c *memoryDocsConsolidator) logf(format string, args ...any) {
	if c.logger != nil {
		c.logger.Info(format, args...)
	}
}

// runUserTexts returns the user's own messages in this run: its input and any
// steer messages, without the earlier turns UserTexts also includes.
func (r *EpisodeRecorder) runUserTexts() []string {
	if r == nil {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	texts := []string{r.request.Input}
	for _, event := range r.events {
		if event.Type == "steer" {
			texts = append(texts, event.Content)
		}
	}
	return texts
}

// memoryDocStore returns the document store when the layer is on.
func (r *Runtime) memoryDocStore() *MemoryDocStore {
	if r == nil || !memoryDocsEnabled() {
		return nil
	}
	plane, ok := r.memoryPlane.(*FilesystemMemoryPlane)
	if !ok || plane.longTerm == nil {
		return nil
	}
	return memoryDocStoreFor(plane.longTerm)
}

func (r *Runtime) memoryDocsConsolidator(cfg Config, m model.Model) *memoryDocsConsolidator {
	store := r.memoryDocStore()
	if store == nil || m == nil {
		return nil
	}
	plane := r.memoryPlane.(*FilesystemMemoryPlane)
	location := time.Local
	if loaded, _, err := loadConfiguredTimezone(cfg.TimezoneOrDefault()); err == nil && loaded != nil {
		location = loaded
	}
	// The user's own words are in the backend conversation in text mode. In
	// realtime mode the backend holds tasks the voice model delegated, so
	// the voice conversation is the material.
	folder := agentpath.ContextManagerSessionFolder(cfg.ConfigDir)
	if r.userController != nil || cfg.InputModeOrDefault() == "realtime" {
		folder = agentpath.UserContextManagerSessionFolder(cfg.ConfigDir)
	}
	return &memoryDocsConsolidator{
		sessionFolders: []string{folder},
		store:          store, longTerm: plane.longTerm,
		tasks: r.TaskManager(), location: location, now: time.Now, logger: r.logger,
	}
}

// runUserProfilePrompt returns the user profile for a run. Consolidation
// never runs on the reply path: workers run when the device is idle, before
// a history clear, and after notification processing.
func (r *Runtime) runUserProfilePrompt(ctx context.Context, cfg Config, m model.Model) (string, error) {
	r.waitMemoryDocsConsolidation(ctx)
	return r.storedUserProfilePrompt(ctx)
}

var (
	memoryDocsInflightMu sync.Mutex
	memoryDocsInflight   = map[*Runtime]chan struct{}{}
)

// memoryDocsInflightWait bounds how long a run waits for a consolidation that
// a history clear started.
const memoryDocsInflightWait = 90 * time.Second

// prepareMemoryDocsForClear keeps the user's messages that a history clear is
// about to delete: it moves them into the material queue, which takes no
// model call, then consolidates in the background so the clear itself does
// not wait for the model.
func (r *Runtime) prepareMemoryDocsForClear() error {
	consolidator := r.memoryDocsConsolidator(r.ConfigSnapshot(), r.models)
	if consolidator == nil {
		return nil
	}
	if err := consolidator.queueSessionMaterial(); err != nil {
		if r.logger != nil {
			r.logger.Warn("[memory-docs] keep messages before clearing history failed: %v", err)
		}
		return err
	}
	memoryDocsInflightMu.Lock()
	if _, running := memoryDocsInflight[r]; running {
		memoryDocsInflightMu.Unlock()
		return nil
	}
	done := make(chan struct{})
	memoryDocsInflight[r] = done
	memoryDocsInflightMu.Unlock()
	go func() {
		defer func() {
			memoryDocsInflightMu.Lock()
			delete(memoryDocsInflight, r)
			memoryDocsInflightMu.Unlock()
			close(done)
		}()
		if err := r.consolidateMemoryDocsNow(context.Background()); err != nil && r.logger != nil {
			r.logger.Warn("[memory-docs] consolidation after clearing history failed: %v", err)
		}
	}()
	return nil
}

// waitMemoryDocsConsolidation waits for a consolidation started by a history
// clear, so the next run reads documents that include what was cleared.
func (r *Runtime) waitMemoryDocsConsolidation(ctx context.Context) {
	memoryDocsInflightMu.Lock()
	done := memoryDocsInflight[r]
	memoryDocsInflightMu.Unlock()
	if done == nil {
		return
	}
	timer := time.NewTimer(memoryDocsInflightWait)
	defer timer.Stop()
	select {
	case <-done:
	case <-timer.C:
	case <-ctx.Done():
	}
}

// storedUserProfilePrompt returns the documents once they have been built,
// even when empty, so a memory the documents dropped is not read back from
// the records. Before the first consolidation it returns the saved profile.
//
// Records saved since the last consolidation are listed after the documents
// until the worker merges them, so a fact saved or imported between two
// consolidations is in front of the model rather than only in recall.
func (r *Runtime) storedUserProfilePrompt(ctx context.Context) (string, error) {
	if store := r.memoryDocStore(); store != nil && store.consolidated() {
		section, err := store.PromptSection()
		if err != nil {
			return "", err
		}
		var longTerm *LongTermMemoryStore
		if plane, ok := r.memoryPlane.(*FilesystemMemoryPlane); ok {
			longTerm = plane.longTerm
		}
		if unmerged := store.unmergedRecordsSection(ctx, longTerm); unmerged != "" {
			section = strings.TrimSpace(section + "\n" + unmerged)
		}
		return section, nil
	}
	return r.memories.UserProfilePrompt(ctx)
}

// unmergedRecordsSection lists saved records that are new or changed since
// the documents last took them in, within a small budget.
func (s *MemoryDocStore) unmergedRecordsSection(ctx context.Context, longTerm *LongTermMemoryStore) string {
	records, err := memoryDocsRecords(ctx, longTerm, memoryDocsRecordLimit)
	if err != nil || len(records) == 0 {
		return ""
	}
	s.mu.Lock()
	state := s.readStateLocked()
	s.mu.Unlock()
	var b strings.Builder
	count, used := 0, 0
	for _, record := range records {
		if revision, ok := state.Records[record.ID]; (ok && revision == record.revision) || record.Type == "screen_snapshot" {
			continue
		}
		line := "- " + record.Content + "\n"
		size := utf8.RuneCountInString(line)
		if count >= memoryDocsUnmergedPromptRecords || used+size > memoryDocsUnmergedPromptRunes {
			break
		}
		b.WriteString(line)
		count++
		used += size
	}
	if count == 0 {
		return ""
	}
	return "### Saved recently, not yet merged into the documents\n" + b.String()
}

func memoryDocsStale(material int, recordsChanged bool, state memoryDocsState, materialPending bool) bool {
	return material > 0 || recordsChanged || materialPending || state.RecordsPending || state.MaterialPending
}

// consolidateMemoryDocsNow consolidates pending material with the runtime's
// model, outside any run.
func (r *Runtime) consolidateMemoryDocsNow(ctx context.Context) error {
	consolidator := r.memoryDocsConsolidator(r.ConfigSnapshot(), r.models)
	if consolidator == nil {
		return nil
	}
	return consolidator.ConsolidateIfStale(ctx)
}

// memoryDocsProcessor runs consolidation on the shared MemoryWorker, so it
// happens in the idle window and yields to foreground work like the other
// memory processors.
type memoryDocsProcessor struct {
	runtime *Runtime
	// forgetRetryDelay spaces retries of a forgotten record whose removal
	// keeps failing. Zero uses memoryDocsForgetRetryDelay.
	forgetRetryDelay time.Duration
}

// memoryDocsForgetRetryDelay is how long the worker waits before it retries
// removing a forgotten record whose removal failed.
const memoryDocsForgetRetryDelay = 5 * time.Minute

func (p *memoryDocsProcessor) Initialize() error { return nil }

// NextRunAt schedules the retry of a forget left by an earlier process, so a
// record the user asked to forget does not wait for an unrelated wake event.
func (p *memoryDocsProcessor) NextRunAt(context.Context) (time.Time, error) {
	if !p.forgetPending() {
		return time.Time{}, nil
	}
	return time.Now(), nil
}

func (p *memoryDocsProcessor) forgetPending() bool {
	store := p.runtime.memoryDocStore()
	if store == nil {
		return false
	}
	store.mu.Lock()
	defer store.mu.Unlock()
	return len(store.readStateLocked().PendingForgets) > 0
}

// forgetRetryAt is when to retry forgets whose removal failed, or zero.
func (p *memoryDocsProcessor) forgetRetryAt() time.Time {
	if !p.forgetPending() {
		return time.Time{}
	}
	delay := p.forgetRetryDelay
	if delay <= 0 {
		delay = memoryDocsForgetRetryDelay
	}
	return time.Now().Add(delay)
}

func (p *memoryDocsProcessor) ProcessBatch(ctx context.Context, _ func() bool) (MemoryBatchResult, error) {
	store := p.runtime.memoryDocStore()
	var beforeNow string
	if store != nil {
		store.mu.Lock()
		if before, err := store.readLocked(); err == nil {
			beforeNow = before.Now
		}
		store.mu.Unlock()
	}
	if err := p.runtime.consolidateMemoryDocsNow(ctx); err != nil {
		return MemoryBatchResult{HasPending: errors.Is(err, agenttask.ErrKindBusy)}, err
	}
	if store == nil {
		return MemoryBatchResult{}, nil
	}
	store.mu.Lock()
	state := store.readStateLocked()
	after, _ := store.readLocked()
	store.mu.Unlock()
	// Notification maintenance runs before document consolidation in the shared
	// worker. When consolidation updates now.md and clears the saved-fact
	// review marker, schedule another pass so saved facts can annotate it.
	factReviewPending := after.Now != beforeNow && strings.TrimSpace(after.Now) != "" && state.Temporary == ""
	return MemoryBatchResult{HasPending: state.RecordsPending || state.MaterialPending || factReviewPending, NextRunAt: p.forgetRetryAt()}, nil
}

func (p *memoryDocsProcessor) logBatchError(err error) {
	if err == nil || errors.Is(err, agenttask.ErrKindBusy) {
		return
	}
	if p.runtime.logger != nil {
		p.runtime.logger.Warn("[memory-docs] idle consolidation failed: %v", err)
	}
}

// startMemoryDocsWorker registers consolidation on the memory worker and
// after notification processing.
func (r *Runtime) startMemoryDocsWorker() {
	plane, ok := r.memoryPlane.(*FilesystemMemoryPlane)
	if !ok || plane == nil || r.memoryDocStore() == nil {
		return
	}
	plane.memoryWorkerMu.Lock()
	defer plane.memoryWorkerMu.Unlock()
	worker := plane.memoryWorker
	if worker == nil || plane.docsProcessor != nil {
		return
	}
	plane.afterNotificationMemory = func(context.Context) { r.WakeMemoryMaintenance() }
	processor := &memoryDocsProcessor{runtime: r}
	if err := worker.AddProcessor(processor); err != nil {
		if r.logger != nil {
			r.logger.Warn("[memory-docs] register idle consolidation failed: %v", err)
		}
		return
	}
	plane.docsProcessor = processor
}

// memoryDocsCacheLifetime approximates how long a provider keeps a prompt
// prefix cached. Refreshing the documents in the system message after a pause
// this long costs nothing extra, because the cache has already expired.
const memoryDocsCacheLifetime = 5 * time.Minute

var (
	memoryDocsPendingMu sync.Mutex
	memoryDocsPending   = map[*Runtime]string{}
	memoryDocsSeen      = map[*Runtime]memoryDocsView{}
)

// memoryDocsView records what the model has been shown in the current
// conversation: base is the profile section in the system message and seen
// adds every update sent since in state messages.
type memoryDocsView struct {
	base string
	seen string
}

// applyMemoryDocsProfile brings the run's profile into the conversation. With
// memory documents on, the system message is rewritten only at a boundary
// where the provider cache is already lost: the conversation is new or has
// been idle longer than the cache lifetime. Otherwise the system message keeps
// its documents, and the difference from what the model has already been
// shown, additions and removals, reaches it once in this turn's state message,
// so no copy of a whole document is left in the history and no change is
// repeated.
func (r *Runtime) applyMemoryDocsProfile(profile string) error {
	if r.memoryDocStore() == nil {
		return refreshUserProfileSection(r.contextManager, profile)
	}
	if r.contextManager == nil {
		return nil
	}
	list, _ := r.contextManager.MessageSnapshot()
	if len(list) == 0 || list[0].Role != messages.MessageRoleSystem {
		return nil
	}
	current := strings.TrimSpace(userProfileSection(list[0].Content))
	profile = strings.TrimSpace(profile)
	memoryDocsPendingMu.Lock()
	defer memoryDocsPendingMu.Unlock()
	view, ok := memoryDocsSeen[r]
	if !ok || view.base != current {
		// A new conversation, or a system message refreshed elsewhere.
		view = memoryDocsView{base: current, seen: current}
	}
	if memoryDocsAtBoundary(list, time.Now()) {
		if current != profile {
			if err := refreshUserProfileSection(r.contextManager, profile); err != nil {
				return err
			}
		}
		delete(memoryDocsPending, r)
		memoryDocsSeen[r] = memoryDocsView{base: profile, seen: profile}
		return nil
	}
	if view.seen == profile {
		memoryDocsSeen[r] = view
		return nil
	}
	added := addedMemoryDocLines(view.seen, profile)
	removed := addedMemoryDocLines(profile, view.seen)
	var update strings.Builder
	if added != "" {
		update.WriteString("Added:\n" + added + "\n")
	}
	if removed != "" {
		update.WriteString("No longer valid:\n" + removed + "\n")
	}
	if update.Len() > 0 {
		memoryDocsPending[r] = update.String()
	}
	view.seen = profile
	memoryDocsSeen[r] = view
	return nil
}

// takeMemoryDocsUpdate returns, once, the changes to the documents that the
// model has not been shown yet.
func (r *Runtime) takeMemoryDocsUpdate() string {
	memoryDocsPendingMu.Lock()
	defer memoryDocsPendingMu.Unlock()
	update := memoryDocsPending[r]
	delete(memoryDocsPending, r)
	if update == "" {
		return ""
	}
	return "Memory updated since this conversation began; it overrides the profile section where they differ.\n" + update
}

// memoryDocsAtBoundary reports whether the conversation has no messages yet or
// its last message is older than the provider cache lifetime.
func memoryDocsAtBoundary(list []messages.Message, now time.Time) bool {
	for i := len(list) - 1; i > 0; i-- {
		if list[i].Timestamp.IsZero() {
			continue
		}
		return now.Sub(list[i].Timestamp) > memoryDocsCacheLifetime
	}
	return true
}

// addedMemoryDocLines returns the list entries in next that previous lacks.
func addedMemoryDocLines(previous, next string) string {
	seen := make(map[string]bool)
	for _, line := range memoryDocLines(previous) {
		seen[line] = true
	}
	var added []string
	for _, line := range memoryDocLines(next) {
		if strings.HasPrefix(line, "- ") && !seen[line] {
			added = append(added, line)
		}
	}
	return strings.Join(added, "\n")
}
