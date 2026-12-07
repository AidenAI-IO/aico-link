package agent

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"aico-agent/internal/agenttask"
	"aico-agent/internal/ble"
	"aico-agent/internal/eventqueue"
	"github.com/tmc/langchaingo/agents"
	"github.com/tmc/langchaingo/llms"
)

func TestSubmitMemoryTaskConfirmation(t *testing.T) {
	for _, tt := range []struct {
		answer    string
		confirmed bool
	}{
		{"DONE", true},
		{"Done.", true},
		{" **DONE!** ", true},
		{"`done`", true},
		{"DONE? No, I could not finish.", false},
		{"done — but one record failed", false},
		{"I cannot produce that response.", false},
		{"Not done yet", false},
	} {
		t.Run(tt.answer, func(t *testing.T) {
			model := &memoryDocsScriptedModel{responses: []string{tt.answer}}
			err := submitMemoryTask(context.Background(), testWorkerTasks(t, nativeFixture(model), nil), agenttask.Request{Prompt: "recap", SystemPrompt: "recap"})
			if tt.confirmed && err != nil {
				t.Fatalf("confirmed answer failed: %v", err)
			}
			if !tt.confirmed && (!errors.Is(err, errMemoryTaskUnconfirmed) || !memoryTaskFailedDefinitively(err)) {
				t.Fatalf("unconfirmed answer: err=%v", err)
			}
			if !tt.confirmed && strings.Contains(err.Error(), tt.answer) {
				t.Fatalf("unconfirmed answer leaked model text into error: %v", err)
			}
		})
	}
}

func TestMemoryTaskFailureClassification(t *testing.T) {
	for _, err := range []error{errWorkerIncomplete, errModelOutputTruncated, errMemoryTaskUnconfirmed, errMemoryEditsRejected} {
		if !memoryTaskFailedDefinitively(errors.Join(errors.New("context"), err)) {
			t.Fatalf("%v is not definitive", err)
		}
	}
	for _, err := range []error{errors.New("connection reset"), context.Canceled, context.DeadlineExceeded, agenttask.ErrKindBusy} {
		if memoryTaskFailedDefinitively(err) {
			t.Fatalf("%v counted as definitive", err)
		}
	}
}

// Material the worker cannot finish is dropped after repeated runs, so idle
// maintenance does not spend a model call on it forever.
func TestMemoryDocsDropsMaterialAfterRepeatedDefinitiveFailures(t *testing.T) {
	ctx := context.Background()
	memoryDir := t.TempDir()
	store := newMemoryDocStore(memoryDir)
	longTerm := NewLongTermMemoryStore(filepath.Join(memoryDir, "long_term"))
	if _, err := longTerm.AddMemory(ctx, MemoryItem{ID: "kept", Type: "fact", Content: "用户住在杭州", EvidenceExcerpts: []string{"e"}}); err != nil {
		t.Fatal(err)
	}
	if err := store.AppendMaterial([]string{"poison material"}, time.Now()); err != nil {
		t.Fatal(err)
	}
	model := &memoryDocsScriptedModel{}
	for i := 0; i < memoryDocsMaxFailures; i++ {
		model.responses = append(model.responses, "I cannot produce that response.")
	}
	consolidator := &memoryDocsConsolidator{store: store, longTerm: longTerm, tasks: testWorkerTasks(t, nativeFixture(model), nil), location: time.UTC, now: time.Now}

	for i := 1; i < memoryDocsMaxFailures; i++ {
		if err := consolidator.ConsolidateIfStale(ctx); !errors.Is(err, errMemoryTaskUnconfirmed) {
			t.Fatalf("run %d: err=%v", i, err)
		}
		if failures := store.readStateForTest().Failures; failures != i {
			t.Fatalf("run %d: failures=%d", i, failures)
		}
	}
	if err := consolidator.ConsolidateIfStale(ctx); err != nil {
		t.Fatalf("final run should drop the material: %v", err)
	}
	if err := consolidator.ConsolidateIfStale(ctx); err != nil {
		t.Fatal(err)
	}
	if model.calls != memoryDocsMaxFailures {
		t.Fatalf("model calls=%d, want %d", model.calls, memoryDocsMaxFailures)
	}
	state := store.readStateForTest()
	if state.Failures != 0 || state.MaterialPending || state.RecordsPending {
		t.Fatalf("state after drop = %+v", state)
	}
	if left, err := longTerm.Search(ctx, MemoryQuery{Limit: 10}); err != nil || len(left) != 1 {
		t.Fatalf("a dropped batch must keep its saved records: %d (err=%v)", len(left), err)
	}
}

func TestMemoryDocsDoesNotCountTransientFailures(t *testing.T) {
	ctx := context.Background()
	store := newMemoryDocStore(t.TempDir())
	if err := store.AppendMaterial([]string{"以后咖啡都喝无糖"}, time.Now()); err != nil {
		t.Fatal(err)
	}
	// An empty script fails every model call, like a provider outage.
	model := &memoryDocsScriptedModel{}
	consolidator := &memoryDocsConsolidator{store: store, tasks: testWorkerTasks(t, nativeFixture(model), nil), location: time.UTC, now: time.Now}
	for i := 0; i < memoryDocsMaxFailures+1; i++ {
		if err := consolidator.ConsolidateIfStale(ctx); err == nil || memoryTaskFailedDefinitively(err) {
			t.Fatalf("run %d: err=%v", i, err)
		}
	}
	if failures := store.readStateForTest().Failures; failures != 0 {
		t.Fatalf("transient failures counted: %d", failures)
	}
	model.responses = append(model.responses, `{"actions": [{"tool": "edit", "file": "user.md", "op": "add", "line": "- 用户喝无糖咖啡"}], "done": true}`)
	if err := consolidator.ConsolidateIfStale(ctx); err != nil {
		t.Fatal(err)
	}
	if docs, err := store.Read(); err != nil || !strings.Contains(docs.User, "无糖") {
		t.Fatalf("material was not kept through the outage: %+v (err=%v)", docs, err)
	}
}

func TestNotificationMemorySkipsABatchAfterRepeatedDefinitiveFailures(t *testing.T) {
	root := t.TempDir()
	ctxStore, err := NewNotificationContext(root, func(context.Context, string, string, int) (ble.EventPage, error) {
		return ble.EventPage{Generation: "g", Events: []ble.NotificationEvent{{
			ID: "1", Source: "android", SourceID: "n1", NotificationUID: 1, SourceEventID: "evt-1",
			AppIdentifier: "com.mail", Title: "会议", Message: "明天开会", Event: "added", ReceivedAt: "2026-08-21T00:00:00Z",
		}}}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	model := &memoryDocsScriptedModel{}
	for i := 0; i < notificationMemoryMaxFailures; i++ {
		model.responses = append(model.responses, "I cannot produce that response.")
	}
	processor := NewNotificationMemoryProcessor(ctxStore, root, nil, testWorkerTasks(t, nativeFixture(model), nil))
	for i := 1; i < notificationMemoryMaxFailures; i++ {
		if _, err := processor.ProcessBatch(context.Background(), nil); err == nil || ctxStore.State().MemoryCursor != "" {
			t.Fatalf("run %d: err=%v cursor=%q", i, err, ctxStore.State().MemoryCursor)
		}
		if failures := ctxStore.State().MemoryFailures; failures != i {
			t.Fatalf("run %d: failures=%d", i, failures)
		}
	}
	if _, err := processor.ProcessBatch(context.Background(), nil); err != nil {
		t.Fatalf("final run should skip the batch: %v", err)
	}
	if state := ctxStore.State(); state.MemoryCursor != "1" || state.MemoryFailures != 0 {
		t.Fatalf("state after skip = %+v", state)
	}
}

func TestNotificationMemoryDoesNotCountTransientFailures(t *testing.T) {
	root := t.TempDir()
	ctxStore, err := NewNotificationContext(root, func(context.Context, string, string, int) (ble.EventPage, error) {
		return ble.EventPage{Generation: "g", Events: []ble.NotificationEvent{{
			ID: "1", Source: "android", SourceID: "n1", NotificationUID: 1, SourceEventID: "evt-1",
			AppIdentifier: "com.mail", Title: "会议", Message: "明天开会", Event: "added", ReceivedAt: "2026-08-21T00:00:00Z",
		}}}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	processor := NewNotificationMemoryProcessor(ctxStore, root, nil, testWorkerTasks(t, nativeFixture(&memoryDocsScriptedModel{}), nil))
	for i := 0; i < notificationMemoryMaxFailures+1; i++ {
		if _, err := processor.ProcessBatch(context.Background(), nil); err == nil {
			t.Fatalf("run %d succeeded during an outage", i)
		}
	}
	if state := ctxStore.State(); state.MemoryCursor != "" || state.MemoryFailures != 0 {
		t.Fatalf("transient failures advanced or counted: %+v", state)
	}
}

// Annotating saved facts is optional enrichment: a run that cannot finish is
// not retried until the facts or now.md change.
func TestNotificationFactReviewSettlesAfterADefinitiveFailure(t *testing.T) {
	ctx := context.Background()
	memoryDir := t.TempDir()
	docStore := newMemoryDocStore(memoryDir)
	now := time.Date(2027, 3, 9, 10, 0, 0, 0, time.UTC)
	docStore.mu.Lock()
	if err := docStore.writeLocked(memoryDocs{}, memoryDocs{Now: "- 2027-03-10 CA1234 08:30 飞北京"}, now, "test", nil); err != nil {
		docStore.mu.Unlock()
		t.Fatal(err)
	}
	docStore.mu.Unlock()
	model := &memoryDocsScriptedModel{responses: []string{"I cannot produce that response."}}
	processor := NewNotificationMemoryProcessor(nil, memoryDir, nil, testWorkerTasks(t, nativeFixture(model), nil))
	processor.now = func() time.Time { return now }
	if _, err := processor.temporary.AddMemory(ctx, MemoryItem{ID: "tmp_1", Type: "fact", TimeScope: "temporary", Content: "CA1234 延误至 10:30",
		ExpiresAt: "2027-03-12T00:00:00Z", Origin: memoryOriginNotification, EvidenceExcerpts: []string{"CA1234 延误至 10:30"}}); err != nil {
		t.Fatal(err)
	}
	if handled, err := processor.maintainNotificationFacts(ctx); !handled || err != nil {
		t.Fatalf("first review: handled=%t err=%v", handled, err)
	}
	if handled, err := processor.maintainNotificationFacts(ctx); handled || err != nil {
		t.Fatalf("settled review ran again: handled=%t err=%v", handled, err)
	}
	if model.calls != 1 {
		t.Fatalf("model calls=%d", model.calls)
	}
}

func (s *MemoryDocStore) readStateForTest() memoryDocsState {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.readStateLocked()
}

// The native tool definitions carry the usage rules the recap protocol had
// in its action list. Without them a model forgets new records it was asked
// to integrate.
func TestRecapToolDefinitionsKeepTheirUsageRules(t *testing.T) {
	definition := func(tools []agenttask.Tool, name string) string {
		for _, tool := range tools {
			if tool.Name() == name {
				impl := tool.Implementation.(memoryTool)
				encoded, _ := json.Marshal(impl.schema)
				return impl.description + "\n" + string(encoded)
			}
		}
		t.Fatalf("tool %s missing", name)
		return ""
	}
	docs := documentTools.bind(&memoryAgentRun{})
	notifications := notificationTools.bind(&notificationAgentRun{})
	for _, check := range []struct {
		text, want string
	}{
		{definition(docs, "forget"), "when the user asks to forget something"},
		{definition(docs, "forget"), "corrected"},
		{definition(docs, "edit"), "creates it"},
		{definition(docs, "topic"), "lowercase letters, digits and hyphens"},
		{definition(notifications, "update_fact"), "newer notification updates the same event"},
		{definition(notifications, "save_fact"), "defaults to +7 days"},
		{definition(notifications, "annotate_now"), "cannot edit user.md"},
	} {
		if !strings.Contains(check.text, check.want) {
			t.Errorf("tool definition lacks %q:\n%s", check.want, check.text)
		}
	}
}

// A saved-fact review that succeeds must not hide a failed ingestion, or the
// worker stops retrying the source.
func TestNotificationIngestionErrorSurvivesASuccessfulFactReview(t *testing.T) {
	ctx := context.Background()
	memoryDir := t.TempDir()
	docStore := newMemoryDocStore(memoryDir)
	now := time.Date(2027, 3, 9, 10, 0, 0, 0, time.UTC)
	docStore.mu.Lock()
	if err := docStore.writeLocked(memoryDocs{}, memoryDocs{Now: "- 2027-03-10 CA1234 08:30 飞北京"}, now, "test", nil); err != nil {
		docStore.mu.Unlock()
		t.Fatal(err)
	}
	docStore.mu.Unlock()
	ingestErr := errors.New("ble source unavailable")
	ctxStore, err := NewNotificationContext(memoryDir, func(context.Context, string, string, int) (ble.EventPage, error) {
		return ble.EventPage{}, ingestErr
	})
	if err != nil {
		t.Fatal(err)
	}
	model := &memoryDocsScriptedModel{responses: []string{"DONE"}}
	processor := NewNotificationMemoryProcessor(ctxStore, memoryDir, nil, testWorkerTasks(t, nativeFixture(model), nil))
	processor.now = func() time.Time { return now }
	if _, err := processor.temporary.AddMemory(ctx, MemoryItem{ID: "tmp_1", Type: "fact", TimeScope: "temporary", Content: "CA1234 延误至 10:30",
		ExpiresAt: "2027-03-12T00:00:00Z", Origin: memoryOriginNotification, EvidenceExcerpts: []string{"CA1234 延误至 10:30"}}); err != nil {
		t.Fatal(err)
	}
	result, err := processor.ProcessBatch(ctx, nil)
	if !errors.Is(err, ingestErr) || !result.HasPending {
		t.Fatalf("result=%+v err=%v, want the ingestion error kept pending", result, err)
	}
	if model.calls != 1 {
		t.Fatalf("fact review did not run: calls=%d", model.calls)
	}
}

// Failures count against the exact material that failed. Material that joins
// the batch later gets its own attempts and is not dropped with the old one.
func TestMemoryDocsFailureCountFollowsTheAttemptedMaterial(t *testing.T) {
	ctx := context.Background()
	store := newMemoryDocStore(t.TempDir())
	if err := store.AppendMaterial([]string{"poison material"}, time.Now()); err != nil {
		t.Fatal(err)
	}
	model := &memoryDocsScriptedModel{responses: []string{"I cannot.", "I cannot.", "I cannot."}}
	consolidator := &memoryDocsConsolidator{store: store, tasks: testWorkerTasks(t, nativeFixture(model), nil), location: time.UTC, now: time.Now}
	for i := 0; i < 2; i++ {
		if err := consolidator.ConsolidateIfStale(ctx); !errors.Is(err, errMemoryTaskUnconfirmed) {
			t.Fatalf("run %d: %v", i, err)
		}
	}
	if err := store.AppendMaterial([]string{"以后咖啡都喝无糖"}, time.Now()); err != nil {
		t.Fatal(err)
	}
	if err := consolidator.ConsolidateIfStale(ctx); !errors.Is(err, errMemoryTaskUnconfirmed) {
		t.Fatalf("combined batch was dropped instead of retried: %v", err)
	}
	if failures := store.readStateForTest().Failures; failures != 1 {
		t.Fatalf("failures on the new combined material = %d, want 1", failures)
	}
}

func TestNotificationFailureCountFollowsTheAttemptedBatch(t *testing.T) {
	root := t.TempDir()
	events := []ble.NotificationEvent{{
		ID: "1", Source: "android", SourceID: "n1", NotificationUID: 1, SourceEventID: "evt-1",
		AppIdentifier: "com.mail", Title: "会议", Message: "明天开会", Event: "added", ReceivedAt: "2026-08-21T00:00:00Z",
	}}
	ctxStore, err := NewNotificationContext(root, func(context.Context, string, string, int) (ble.EventPage, error) {
		return ble.EventPage{Generation: "g", Events: events}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	model := &memoryDocsScriptedModel{responses: []string{"I cannot.", "I cannot.", "I cannot."}}
	processor := NewNotificationMemoryProcessor(ctxStore, root, nil, testWorkerTasks(t, nativeFixture(model), nil))
	for i := 0; i < 2; i++ {
		if _, err := processor.ProcessBatch(context.Background(), nil); err == nil {
			t.Fatalf("run %d succeeded", i)
		}
	}
	events = append(events, ble.NotificationEvent{
		ID: "2", Source: "android", SourceID: "n2", NotificationUID: 2, SourceEventID: "evt-2",
		AppIdentifier: "com.delivery", Title: "包裹", Message: "包裹已到驿站", Event: "added", ReceivedAt: "2026-08-21T00:01:00Z",
	})
	if _, err := processor.ProcessBatch(context.Background(), nil); err == nil {
		t.Fatal("the combined batch was skipped")
	}
	if state := ctxStore.State(); state.MemoryCursor != "" || state.MemoryFailures != 1 {
		t.Fatalf("state after a failure on the combined batch = %+v", state)
	}
}

// A live batch about another notification does not settle the review of an
// earlier saved fact against a matter added to now.md since.
func TestLiveNotificationBatchLeavesAnOutstandingFactReview(t *testing.T) {
	ctx := context.Background()
	memoryDir := t.TempDir()
	docStore := newMemoryDocStore(memoryDir)
	now := time.Date(2027, 3, 9, 10, 0, 0, 0, time.UTC)
	model := &memoryDocsScriptedModel{responses: []string{
		`{"actions": [{"tool": "save_fact", "content": "顺丰包裹已到驿站", "expires_at": "2027-03-12", "source_ids": ["ctx_parcel"]}], "done": true}`,
		"DONE",
	}}
	processor := NewNotificationMemoryProcessor(nil, memoryDir, nil, testWorkerTasks(t, nativeFixture(model), nil))
	processor.now = func() time.Time { return now }
	if _, err := processor.temporary.AddMemory(ctx, MemoryItem{ID: "tmp_flight", Type: "fact", TimeScope: "temporary", Content: "CA1234 延误至 10:30",
		ExpiresAt: "2027-03-12T00:00:00Z", Origin: memoryOriginNotification, EvidenceExcerpts: []string{"CA1234 延误至 10:30"}}); err != nil {
		t.Fatal(err)
	}
	// The user adds the flight to now.md after the fact was saved.
	docStore.mu.Lock()
	if err := docStore.writeLocked(memoryDocs{}, memoryDocs{Now: "- 2027-03-10 CA1234 08:30 飞北京"}, now, "test", nil); err != nil {
		docStore.mu.Unlock()
		t.Fatal(err)
	}
	docStore.mu.Unlock()
	if err := processor.processNotificationRecords(ctx, []NotificationRecord{{
		ContextID: "ctx_parcel",
		NotificationEvent: ble.NotificationEvent{ID: "ev_parcel", SourceEventID: "ev_parcel",
			AppIdentifier: "com.sf", Title: "包裹", Message: "顺丰包裹已到驿站"},
	}}); err != nil {
		t.Fatal(err)
	}
	if handled, err := processor.maintainNotificationFacts(ctx); !handled || err != nil {
		t.Fatalf("saved-fact review was settled by an unrelated batch: handled=%t err=%v", handled, err)
	}
}

// A forget the documents already reflect is retried until the record is
// deleted, so the record cannot stay searchable after a failed removal.
func TestMemoryDocsRetriesAForgetWhoseRecordRemovalFailed(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores the directory permission that makes the removal fail")
	}
	ctx := context.Background()
	memoryDir := t.TempDir()
	recordsDir := filepath.Join(memoryDir, "long_term")
	longTerm := NewLongTermMemoryStore(recordsDir)
	store := newMemoryDocStore(memoryDir)
	if _, err := longTerm.AddMemory(ctx, MemoryItem{ID: "employer", Type: "profile", Content: "用户在星河科技上班。", EvidenceExcerpts: []string{"e"}}); err != nil {
		t.Fatal(err)
	}
	if err := store.AppendMaterial([]string{"把我公司的信息忘掉"}, time.Now()); err != nil {
		t.Fatal(err)
	}
	model := &memoryDocsScriptedModel{responses: []string{
		`{"actions": [{"tool": "forget", "record_ids": ["employer"]}], "done": true}`,
	}}
	consolidator := &memoryDocsConsolidator{store: store, longTerm: longTerm, tasks: testWorkerTasks(t, nativeFixture(model), nil), location: time.UTC, now: time.Now}
	// Capture the durable state at the moment the queued request is consumed.
	var forgetPersistedBeforeConsume map[string]pendingForget
	consolidator.beforeConsume = func() { forgetPersistedBeforeConsume = pendingForgetRecords(store.readStateLocked().PendingForgets) }
	recordDir := filepath.Dir(longTerm.memoryPath("employer"))
	if err := os.Chmod(recordDir, 0o500); err != nil {
		t.Fatal(err)
	}
	err := consolidator.ConsolidateIfStale(ctx)
	if chmodErr := os.Chmod(recordDir, 0o700); chmodErr != nil {
		t.Fatal(chmodErr)
	}
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(longTerm.memoryPath("employer")); err != nil {
		t.Fatalf("fixture: the removal did not fail: %v", err)
	}
	if pending := pendingForgetRecords(store.readStateForTest().PendingForgets); pending["employer"].Revision == 0 {
		t.Fatalf("failed forget was not kept for retry: %+v", pending)
	}
	if pending := forgetPersistedBeforeConsume; pending["employer"].Revision == 0 {
		t.Fatalf("the pending forget was not durable before the request was consumed: %+v", pending)
	}
	if err := consolidator.ConsolidateIfStale(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(longTerm.memoryPath("employer")); !os.IsNotExist(err) {
		t.Fatalf("forgotten record still exists after the retry: %v", err)
	}
	if pending := pendingForgetRecords(store.readStateForTest().PendingForgets); len(pending) != 0 {
		t.Fatalf("retried forget stayed pending: %+v", pending)
	}
}

// A forget whose removal keeps failing is retried on a schedule, including
// after a restart, without another wake event.
func TestMemoryDocsSchedulesTheRetryOfAPendingForget(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores the directory permission that makes the removal fail")
	}
	ctx := context.Background()
	plane := NewFilesystemMemoryPlane(t.TempDir(), DefaultMemoryExtractionConfig(), nil)
	runtime := &Runtime{config: Config{ConfigDir: t.TempDir()}, models: &testModelResolver{model: &scriptedModel{}}, memoryPlane: plane}
	defer runtime.TaskManager().Close()
	longTerm := plane.longTerm
	if _, err := longTerm.AddMemory(ctx, MemoryItem{ID: "employer", Type: "profile", Content: "用户在星河科技上班。", EvidenceExcerpts: []string{"e"}}); err != nil {
		t.Fatal(err)
	}
	records, err := memoryDocsRecords(ctx, longTerm, memoryDocsRecordLimit)
	if err != nil || len(records) != 1 {
		t.Fatalf("records=%+v err=%v", records, err)
	}
	// A previous process recorded the forget after its removal failed.
	store := runtime.memoryDocStore()
	store.mu.Lock()
	state := store.readStateLocked()
	state.PendingForgets = []forgetIntent{{ID: "earlier", Records: map[string]pendingForget{"employer": {Revision: records[0].revision, CreatedAt: records[0].createdAt}}}}
	if err := store.writeStateLocked(state); err != nil {
		t.Fatal(err)
	}
	store.mu.Unlock()
	recordDir := filepath.Dir(longTerm.memoryPath("employer"))
	if err := os.Chmod(recordDir, 0o500); err != nil {
		t.Fatal(err)
	}
	defer os.Chmod(recordDir, 0o700)

	processor := &memoryDocsProcessor{runtime: runtime, forgetRetryDelay: 20 * time.Millisecond}
	worker := newMemoryWorker(processor, time.Millisecond)
	if err := worker.Start(); err != nil {
		t.Fatal(err)
	}
	defer worker.Stop()
	// Let the first attempts fail, then let the removal succeed.
	time.Sleep(150 * time.Millisecond)
	if _, err := os.Stat(longTerm.memoryPath("employer")); err != nil {
		t.Fatalf("fixture: the removal did not fail: %v", err)
	}
	if err := os.Chmod(recordDir, 0o700); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(2 * time.Second)
	for {
		_, err := os.Stat(longTerm.memoryPath("employer"))
		pending := pendingForgetRecords(store.readStateForTest().PendingForgets)
		if os.IsNotExist(err) && len(pending) == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("pending forget did not settle: statErr=%v pending=%+v", err, pending)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

type blockingRecapModel struct {
	scriptedModel
	retryPolicy *providerRetryPolicy
}

func (m *blockingRecapModel) GenerateContent(ctx context.Context, _ []llms.MessageContent, opts ...llms.CallOption) (*llms.ContentResponse, error) {
	if m.retryPolicy != nil {
		return withProviderRetry(ctx, *m.retryPolicy, opts, func(attemptCtx context.Context, _ []llms.CallOption) (*llms.ContentResponse, error) {
			<-attemptCtx.Done()
			return nil, attemptCtx.Err()
		})
	}
	<-ctx.Done()
	return nil, ctx.Err()
}

// A recap that runs out of its own execution timeout after dispatch counts as
// incomplete work; waiting while suspended, a caller deadline/cancellation, or
// provider retry outages that exhaust the deadline do not.
func TestRecapDeadlineCountsAsIncompleteWork(t *testing.T) {
	t.Run("execution_timeout_counts", func(t *testing.T) {
		tasks := testWorkerTasks(t, &blockingRecapModel{}, nil)
		err := submitMemoryTask(context.Background(), tasks, agenttask.Request{
			Prompt: "recap", SystemPrompt: "recap", Timeout: 25 * time.Millisecond,
		})
		if !memoryTaskFailedDefinitively(err) || !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("execution timeout = %v, want a definitive failure", err)
		}
	})
	t.Run("provider_retry_outage_does_not_count", func(t *testing.T) {
		policy := providerRetryPolicy{maxRetries: 5, retryDelayBase: 10 * time.Millisecond, requestTimeout: 10 * time.Millisecond}
		tasks := testWorkerTasks(t, &blockingRecapModel{retryPolicy: &policy}, nil)
		err := submitMemoryTask(context.Background(), tasks, agenttask.Request{
			Prompt: "recap", SystemPrompt: "recap", Timeout: 45 * time.Millisecond,
		})
		if err == nil || !errors.Is(err, context.DeadlineExceeded) || memoryTaskFailedDefinitively(err) {
			t.Fatalf("provider retry outage = %v, want non-definitive DeadlineExceeded", err)
		}
	})
	t.Run("suspended_wait_does_not_burn_execution_timeout", func(t *testing.T) {
		tasks := testWorkerTasks(t, nativeFixture(&memoryDocsScriptedModel{responses: []string{"DONE"}}), nil)
		queued := make(chan struct{}, 1)
		tasks.SetLifecycleObserver(func(_ agenttask.Task, phase string) {
			if phase == "queued" {
				select {
				case queued <- struct{}{}:
				default:
				}
			}
		})
		tasks.Suspend()
		done := make(chan error, 1)
		go func() {
			done <- submitMemoryTask(context.Background(), tasks, agenttask.Request{
				Prompt: "recap", SystemPrompt: "recap", Timeout: 40 * time.Millisecond,
			})
		}()
		select {
		case <-queued:
		case <-time.After(time.Second):
			t.Fatal("recap task was not queued while suspended")
		}
		time.Sleep(60 * time.Millisecond)
		queue, err := eventqueue.Open(filepath.Join(t.TempDir(), "events.json"))
		if err != nil {
			t.Fatal(err)
		}
		if err := tasks.SetDeliveryQueue(queue); err != nil {
			t.Fatal(err)
		}
		select {
		case err := <-done:
			if err != nil {
				t.Fatalf("queued recap failed after resume: %v", err)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("queued recap did not finish after resume")
		}
	})
	t.Run("caller_deadline_and_cancel_do_not_count", func(t *testing.T) {
		tasks := testWorkerTasks(t, &blockingRecapModel{}, nil)
		callerCtx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
		defer cancel()
		err := submitMemoryTask(callerCtx, tasks, agenttask.Request{
			Prompt: "recap", SystemPrompt: "recap", Timeout: time.Second,
		})
		if !errors.Is(err, context.DeadlineExceeded) || memoryTaskFailedDefinitively(err) {
			t.Fatalf("caller deadline = %v, want non-definitive DeadlineExceeded", err)
		}
		if !memoryTaskFailedDefinitively(agents.ErrAgentNoReturn) {
			t.Fatal("agents.ErrAgentNoReturn must remain definitive")
		}
	})
}

// A notification recap that drops sibling calls in a multi-call response does
// not commit partial facts or mark the batch reviewed when the model replies
// DONE, even when the first call names an unavailable tool.
func TestNotificationRecapRejectsOmittedMultiCall(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Minute)
	expires := now.Add(72 * time.Hour).Format("2006-01-02")
	for _, tc := range []struct {
		name  string
		calls []llms.ToolCall
	}{
		{
			name: "two_save_facts",
			calls: []llms.ToolCall{
				{ID: "call_1", Type: "function", FunctionCall: &llms.FunctionCall{Name: "save_fact", Arguments: `{"content":"顺丰包裹已到","expires_at":"` + expires + `","source_ids":["ctx_1"]}`}},
				{ID: "call_2", Type: "function", FunctionCall: &llms.FunctionCall{Name: "save_fact", Arguments: `{"content":"航班延误至15点","expires_at":"` + expires + `","source_ids":["ctx_2"]}`}},
			},
		},
		{
			name: "unknown_tool_then_save_fact",
			calls: []llms.ToolCall{
				{ID: "call_1", Type: "function", FunctionCall: &llms.FunctionCall{Name: "unknown_tool", Arguments: `{}`}},
				{ID: "call_2", Type: "function", FunctionCall: &llms.FunctionCall{Name: "save_fact", Arguments: `{"content":"顺丰包裹已到","expires_at":"` + expires + `","source_ids":["ctx_1"]}`}},
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			memoryDir := t.TempDir()
			resp := &llms.ContentResponse{Choices: []*llms.ContentChoice{{ToolCalls: tc.calls}}}
			model := &scriptedModel{responses: []*llms.ContentResponse{resp, contentResponse("DONE")}}
			processor := NewNotificationMemoryProcessor(nil, memoryDir, nil, testWorkerTasks(t, model, nil))
			processor.now = func() time.Time { return now }
			err := processor.processNotificationRecords(ctx, []NotificationRecord{
				{ContextID: "ctx_1", NotificationEvent: ble.NotificationEvent{ID: "ev_1", SourceEventID: "ev_1", AppIdentifier: "com.sf", Title: "包裹", Message: "顺丰包裹已到"}},
				{ContextID: "ctx_2", NotificationEvent: ble.NotificationEvent{ID: "ev_2", SourceEventID: "ev_2", AppIdentifier: "com.air", Title: "航班", Message: "航班延误至15点"}},
			})
			if !errors.Is(err, errMemoryEditsRejected) || !memoryTaskFailedDefinitively(err) {
				t.Fatalf("multi-call notification recap = %v, want definitive errMemoryEditsRejected", err)
			}
			saved, err := processor.temporary.Search(ctx, MemoryQuery{Limit: 10})
			if err != nil {
				t.Fatal(err)
			}
			if len(saved) != 0 {
				t.Fatalf("partial notification facts were committed: %+v", saved)
			}
		})
	}
}

// A forget tool call whose arguments fail to decode does not consume the
// user's forget request if the model replies DONE without issuing a valid call.
func TestMalformedForgetCallKeepsRequestRetryable(t *testing.T) {
	ctx := context.Background()
	memoryDir := t.TempDir()
	longTerm := NewLongTermMemoryStore(filepath.Join(memoryDir, "long_term"))
	store := newMemoryDocStore(memoryDir)
	store.mu.Lock()
	if err := store.writeLocked(memoryDocs{}, memoryDocs{User: "- 用户在星河科技上班"}, time.Now(), "test", nil); err != nil {
		store.mu.Unlock()
		t.Fatal(err)
	}
	store.mu.Unlock()
	if err := store.AppendMaterial([]string{"把我公司的信息忘掉"}, time.Now()); err != nil {
		t.Fatal(err)
	}
	badForget := &llms.ContentResponse{Choices: []*llms.ContentChoice{{ToolCalls: []llms.ToolCall{
		{ID: "call_1", Type: "function", FunctionCall: &llms.FunctionCall{Name: "forget", Arguments: `{"file":"user.md","lines":"- 用户在星河科技上班"}`}},
	}}}}
	model := &scriptedModel{responses: []*llms.ContentResponse{badForget, contentResponse("DONE")}}
	consolidator := &memoryDocsConsolidator{store: store, longTerm: longTerm, tasks: testWorkerTasks(t, model, nil), location: time.UTC, now: time.Now}
	err := consolidator.ConsolidateIfStale(ctx)
	if !errors.Is(err, errMemoryEditsRejected) {
		t.Fatalf("malformed forget = %v, want errMemoryEditsRejected", err)
	}
	store.mu.Lock()
	remaining, readErr := store.readMaterialLocked()
	store.mu.Unlock()
	if readErr != nil || len(remaining) != 1 {
		t.Fatalf("forget request was consumed after malformed forget call: remaining=%+v err=%v", remaining, readErr)
	}
}

// A pending forget names one record. A different record saved later under the
// same id, which starts again at revision 1, is not removed in its place.
func TestPendingForgetSparesALaterRecordWithTheSameID(t *testing.T) {
	ctx := context.Background()
	memoryDir := t.TempDir()
	longTerm := NewLongTermMemoryStore(filepath.Join(memoryDir, "long_term"))
	store := newMemoryDocStore(memoryDir)
	if _, err := longTerm.AddMemory(ctx, MemoryItem{ID: "employer", Type: "profile", Content: "用户在星河科技上班。", EvidenceExcerpts: []string{"e"}}); err != nil {
		t.Fatal(err)
	}
	original, err := memoryDocsRecords(ctx, longTerm, memoryDocsRecordLimit)
	if err != nil || len(original) != 1 {
		t.Fatalf("records=%+v err=%v", original, err)
	}
	store.mu.Lock()
	state := store.readStateLocked()
	state.PendingForgets = []forgetIntent{{ID: "earlier", Records: map[string]pendingForget{"employer": {Revision: original[0].revision, CreatedAt: original[0].createdAt}}}}
	if err := store.writeStateLocked(state); err != nil {
		t.Fatal(err)
	}
	store.mu.Unlock()
	if err := longTerm.Purge(ctx, "employer"); err != nil {
		t.Fatal(err)
	}
	time.Sleep(2 * time.Millisecond)
	if _, err := longTerm.AddMemory(ctx, MemoryItem{ID: "employer", Type: "profile", Content: "用户在云帆科技上班。", EvidenceExcerpts: []string{"e"}}); err != nil {
		t.Fatal(err)
	}
	consolidator := &memoryDocsConsolidator{store: store, longTerm: longTerm}
	if _, err := consolidator.retryPendingForget(ctx, store.readStateForTest().PendingForgets); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(longTerm.memoryPath("employer")); err != nil {
		t.Fatalf("the later record was removed by an old forget: %v", err)
	}
	if pending := pendingForgetRecords(store.readStateForTest().PendingForgets); len(pending) != 0 {
		t.Fatalf("a forget whose record is gone stayed pending: %+v", pending)
	}
}

// The forget is durable before the documents stop stating the record: if it
// cannot be recorded, the documents are not published.
func TestForgetIsRecordedBeforeTheDocumentsArePublished(t *testing.T) {
	ctx := context.Background()
	memoryDir := t.TempDir()
	longTerm := NewLongTermMemoryStore(filepath.Join(memoryDir, "long_term"))
	store := newMemoryDocStore(memoryDir)
	if _, err := longTerm.AddMemory(ctx, MemoryItem{ID: "employer", Type: "profile", Content: "用户在星河科技上班。", EvidenceExcerpts: []string{"e"}}); err != nil {
		t.Fatal(err)
	}
	if err := store.AppendMaterial([]string{"把我公司的信息忘掉，另外我喝咖啡不加糖"}, time.Now()); err != nil {
		t.Fatal(err)
	}
	model := &memoryDocsScriptedModel{responses: []string{
		`{"actions": [{"tool": "forget", "record_ids": ["employer"]}, {"tool": "edit", "file": "user.md", "op": "add", "line": "- 用户喝咖啡不加糖"}], "done": true}`,
	}}
	consolidator := &memoryDocsConsolidator{store: store, longTerm: longTerm, tasks: testWorkerTasks(t, nativeFixture(model), nil), location: time.UTC, now: time.Now}
	// The document state cannot be written.
	if err := os.MkdirAll(filepath.Join(store.dir, "state.json"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := consolidator.ConsolidateIfStale(ctx); err == nil {
		t.Fatal("the run succeeded without recording its forget")
	}
	if docs, err := store.Read(); err != nil || docs.User != "" {
		t.Fatalf("documents were published before the forget was recorded: %q err=%v", docs.User, err)
	}
	if _, err := os.Stat(longTerm.memoryPath("employer")); err != nil {
		t.Fatalf("the record was removed without a recorded forget: %v", err)
	}
}

// A record whose forget is still pending is not material for consolidation,
// so a recap cannot write the forgotten fact back into the documents.
func TestPendingForgetKeepsTheRecordOutOfConsolidation(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores the directory permission that makes the removal fail")
	}
	ctx := context.Background()
	memoryDir := t.TempDir()
	longTerm := NewLongTermMemoryStore(filepath.Join(memoryDir, "long_term"))
	store := newMemoryDocStore(memoryDir)
	if _, err := longTerm.AddMemory(ctx, MemoryItem{ID: "employer", Type: "profile", Content: "用户在星河科技上班。", EvidenceExcerpts: []string{"e"}}); err != nil {
		t.Fatal(err)
	}
	original, err := memoryDocsRecords(ctx, longTerm, memoryDocsRecordLimit)
	if err != nil || len(original) != 1 {
		t.Fatalf("records=%+v err=%v", original, err)
	}
	store.mu.Lock()
	state := store.readStateLocked()
	state.PendingForgets = []forgetIntent{{ID: "earlier", Records: map[string]pendingForget{"employer": {Revision: original[0].revision, CreatedAt: original[0].createdAt}}}}
	if err := store.writeStateLocked(state); err != nil {
		t.Fatal(err)
	}
	store.mu.Unlock()
	if err := store.AppendMaterial([]string{"我喝咖啡不加糖"}, time.Now()); err != nil {
		t.Fatal(err)
	}
	recordDir := filepath.Dir(longTerm.memoryPath("employer"))
	if err := os.Chmod(recordDir, 0o500); err != nil {
		t.Fatal(err)
	}
	defer os.Chmod(recordDir, 0o700)
	model := &memoryDocsScriptedModel{responses: []string{
		`{"actions": [{"tool": "search", "query": "星河科技"}, {"tool": "edit", "file": "user.md", "op": "add", "line": "- 用户喝咖啡不加糖"}], "done": true}`,
	}}
	consolidator := &memoryDocsConsolidator{store: store, longTerm: longTerm, tasks: testWorkerTasks(t, nativeFixture(model), nil), location: time.UTC, now: time.Now}
	if err := consolidator.ConsolidateIfStale(ctx); err != nil {
		t.Fatal(err)
	}
	for i, input := range model.inputs {
		if strings.Contains(input, "星河科技上班") {
			t.Fatalf("model input %d contains a record pending its forget: %s", i, input)
		}
	}
	if state := store.readStateForTest(); state.RecordsPending {
		t.Fatalf("the excluded record keeps consolidation pending: %+v", state)
	}
}

// beforeCallModel runs a hook before the first model call, to change state
// while a recap is in progress.
type beforeCallModel struct {
	*memoryDocsScriptedModel
	hook func()
}

func (m *beforeCallModel) GenerateContent(ctx context.Context, messages []llms.MessageContent, options ...llms.CallOption) (*llms.ContentResponse, error) {
	if m.hook != nil {
		m.hook()
		m.hook = nil
	}
	return m.memoryDocsScriptedModel.GenerateContent(ctx, messages, options...)
}

// A saved fact written while a notification recap runs was not reviewed by
// it, so the saved-fact review stays outstanding and later sees that fact.
func TestFactsChangedDuringARecapStayUnreviewed(t *testing.T) {
	ctx := context.Background()
	memoryDir := t.TempDir()
	docStore := newMemoryDocStore(memoryDir)
	// Search filters expired facts by the wall clock, so the fixture follows it.
	now := time.Now().UTC().Truncate(time.Minute)
	expires := now.Add(72 * time.Hour)
	nowMD := "- " + now.Add(24*time.Hour).Format("2006-01-02") + " G102 13:00 去上海"
	scripted := &memoryDocsScriptedModel{responses: []string{
		`{"actions": [{"tool": "save_fact", "content": "顺丰包裹已到驿站", "expires_at": "` + expires.Format("2006-01-02") + `", "source_ids": ["ctx_parcel"]}], "done": true}`,
		"DONE",
	}}
	var processor *NotificationMemoryProcessor
	model := &beforeCallModel{memoryDocsScriptedModel: scripted, hook: func() {
		if _, err := processor.temporary.AddMemory(ctx, MemoryItem{ID: "tmp_train", Type: "fact", TimeScope: "temporary", Content: "G102 改签至 15:00",
			ExpiresAt: expires.Format(time.RFC3339), Origin: memoryOriginNotification, EvidenceExcerpts: []string{"G102 改签至 15:00"}}); err != nil {
			t.Error(err)
		}
	}}
	processor = NewNotificationMemoryProcessor(nil, memoryDir, nil, testWorkerTasks(t, nativeFixture(model), nil))
	processor.now = func() time.Time { return now }
	docStore.mu.Lock()
	if err := docStore.writeLocked(memoryDocs{}, memoryDocs{Now: nowMD}, now, "test", nil); err != nil {
		docStore.mu.Unlock()
		t.Fatal(err)
	}
	docStore.mu.Unlock()
	// The saved facts were already reviewed against this now.md.
	if _, err := processor.temporary.AddMemory(ctx, MemoryItem{ID: "tmp_flight", Type: "fact", TimeScope: "temporary", Content: "CA1234 延误至 10:30",
		ExpiresAt: expires.Format(time.RFC3339), Origin: memoryOriginNotification, EvidenceExcerpts: []string{"CA1234 延误至 10:30"}}); err != nil {
		t.Fatal(err)
	}
	docStore.mu.Lock()
	state := docStore.readStateLocked()
	state.Temporary = stableMemoryID(storeIndexSignature(processor.temporary), nowMD)
	if err := docStore.writeStateLocked(state); err != nil {
		docStore.mu.Unlock()
		t.Fatal(err)
	}
	docStore.mu.Unlock()
	if !processor.savedFactsReviewed(memoryDocs{Now: nowMD}) {
		t.Fatal("fixture: a review was outstanding before the batch")
	}
	if err := processor.processNotificationRecords(ctx, []NotificationRecord{{
		ContextID: "ctx_parcel",
		NotificationEvent: ble.NotificationEvent{ID: "ev_parcel", SourceEventID: "ev_parcel",
			AppIdentifier: "com.sf", Title: "包裹", Message: "顺丰包裹已到驿站"},
	}}); err != nil {
		t.Fatal(err)
	}
	if handled, err := processor.maintainNotificationFacts(ctx); !handled || err != nil {
		t.Fatalf("a fact written during the recap was marked reviewed: handled=%t err=%v", handled, err)
	}
	if len(scripted.inputs) != 2 || !strings.Contains(scripted.inputs[1], "G102 改签至 15:00") {
		t.Fatalf("the follow-up review did not see the fact written during the recap: %q", scripted.inputs)
	}
}

// A forget recorded by a run that stopped before publishing is dropped
// without removing its record: the documents still state the line, and the
// request, still queued, is consolidated again with the record in view.
func TestForgetOfARunThatDidNotPublishIsDropped(t *testing.T) {
	ctx := context.Background()
	memoryDir := t.TempDir()
	longTerm := NewLongTermMemoryStore(filepath.Join(memoryDir, "long_term"))
	store := newMemoryDocStore(memoryDir)
	if _, err := longTerm.AddMemory(ctx, MemoryItem{ID: "employer", Type: "profile", Content: "用户在星河科技上班。", EvidenceExcerpts: []string{"e"}}); err != nil {
		t.Fatal(err)
	}
	records, err := memoryDocsRecords(ctx, longTerm, memoryDocsRecordLimit)
	if err != nil || len(records) != 1 {
		t.Fatalf("records=%+v err=%v", records, err)
	}
	store.mu.Lock()
	if err := store.writeLocked(memoryDocs{}, memoryDocs{User: "- 用户在星河科技上班"}, time.Now(), "test", nil); err != nil {
		store.mu.Unlock()
		t.Fatal(err)
	}
	state := store.readStateLocked()
	state.PendingForgets = []forgetIntent{{ID: "unpublished",
		Records: map[string]pendingForget{"employer": {Revision: records[0].revision, CreatedAt: records[0].createdAt}},
		Lines:   []forgottenLine{{File: "user.md", Line: "- 用户在星河科技上班"}}}}
	if err := store.writeStateLocked(state); err != nil {
		store.mu.Unlock()
		t.Fatal(err)
	}
	store.mu.Unlock()
	consolidator := &memoryDocsConsolidator{store: store, longTerm: longTerm}
	remaining, err := consolidator.retryPendingForget(ctx, store.readStateForTest().PendingForgets)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(longTerm.memoryPath("employer")); err != nil {
		t.Fatalf("the record of an unpublished forget was removed: %v", err)
	}
	if len(remaining) != 0 || len(store.readStateForTest().PendingForgets) != 0 {
		t.Fatalf("the unpublished forget stayed pending: %+v", store.readStateForTest().PendingForgets)
	}
}

// A forget whose run partially published (removing a line from user.md before
// failing on now.md) still completes its record purge and ledger redaction.
func TestForgetOfAPartiallyPublishedRunResumesCleanup(t *testing.T) {
	ctx := context.Background()
	memoryDir := t.TempDir()
	longTerm := NewLongTermMemoryStore(filepath.Join(memoryDir, "long_term"))
	store := newMemoryDocStore(memoryDir)
	if _, err := longTerm.AddMemory(ctx, MemoryItem{ID: "employer", Type: "profile", Content: "用户在星河科技上班。", EvidenceExcerpts: []string{"e"}}); err != nil {
		t.Fatal(err)
	}
	records, err := memoryDocsRecords(ctx, longTerm, memoryDocsRecordLimit)
	if err != nil || len(records) != 1 {
		t.Fatalf("records=%+v err=%v", records, err)
	}
	store.mu.Lock()
	if err := store.writeLocked(memoryDocs{}, memoryDocs{User: "- 用户在星河科技上班", Now: "- 明天去星河科技面试"}, time.Now(), "test", nil); err != nil {
		store.mu.Unlock()
		t.Fatal(err)
	}
	// Simulate partial publication: user.md removed the line, now.md still has it.
	if err := store.writeLocked(memoryDocs{User: "- 用户在星河科技上班", Now: "- 明天去星河科技面试"}, memoryDocs{Now: "- 明天去星河科技面试"}, time.Now(), "test", nil); err != nil {
		store.mu.Unlock()
		t.Fatal(err)
	}
	state := store.readStateLocked()
	state.PendingForgets = []forgetIntent{{
		ID:      "partial",
		Records: map[string]pendingForget{"employer": {Revision: records[0].revision, CreatedAt: records[0].createdAt}},
		Lines: []forgottenLine{
			{File: "user.md", Line: "- 用户在星河科技上班"},
			{File: "now.md", Line: "- 明天去星河科技面试"},
		},
		Redact: []string{"- 用户在星河科技上班"},
	}}
	if err := store.writeStateLocked(state); err != nil {
		store.mu.Unlock()
		t.Fatal(err)
	}
	store.mu.Unlock()
	consolidator := &memoryDocsConsolidator{store: store, longTerm: longTerm}
	if _, err := consolidator.retryPendingForget(ctx, store.readStateForTest().PendingForgets); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(longTerm.memoryPath("employer")); !os.IsNotExist(err) {
		t.Fatalf("partially published forget did not purge record: %v", err)
	}
	if pending := store.readStateForTest().PendingForgets; len(pending) != 0 {
		t.Fatalf("settled forget stayed pending: %+v", pending)
	}
}

// Ledger redaction that failed after publication is part of the pending
// forget and is retried even when its records are already gone.
func TestForgetRetriesLedgerRedaction(t *testing.T) {
	ctx := context.Background()
	memoryDir := t.TempDir()
	longTerm := NewLongTermMemoryStore(filepath.Join(memoryDir, "long_term"))
	store := newMemoryDocStore(memoryDir)
	store.mu.Lock()
	if err := store.writeLocked(memoryDocs{}, memoryDocs{User: "- 用户在星河科技上班"}, time.Now(), "test", nil); err != nil {
		store.mu.Unlock()
		t.Fatal(err)
	}
	// The run published the removal, but its ledger redaction failed.
	if err := store.writeLocked(memoryDocs{User: "- 用户在星河科技上班"}, memoryDocs{}, time.Now(), "test", nil); err != nil {
		store.mu.Unlock()
		t.Fatal(err)
	}
	state := store.readStateLocked()
	state.PendingForgets = []forgetIntent{{ID: "redact",
		Lines:  []forgottenLine{{File: "user.md", Line: "- 用户在星河科技上班"}},
		Redact: []string{"- 用户在星河科技上班"}}}
	if err := store.writeStateLocked(state); err != nil {
		store.mu.Unlock()
		t.Fatal(err)
	}
	store.mu.Unlock()
	consolidator := &memoryDocsConsolidator{store: store, longTerm: longTerm}
	if _, err := consolidator.retryPendingForget(ctx, store.readStateForTest().PendingForgets); err != nil {
		t.Fatal(err)
	}
	ledger, err := os.ReadFile(filepath.Join(memoryDir, "user", memoryDocsLedgerFile))
	if err != nil || strings.Contains(string(ledger), "星河科技") {
		t.Fatalf("ledger still holds the forgotten line: %s err=%v", ledger, err)
	}
	if pending := store.readStateForTest().PendingForgets; len(pending) != 0 {
		t.Fatalf("a completed redaction stayed pending: %+v", pending)
	}
}

// A record replaced under the same id and revision while the recap ran is a
// different record; the commit conflicts instead of forgetting it.
func TestForgetSparesARecordReplacedDuringTheRecap(t *testing.T) {
	ctx := context.Background()
	memoryDir := t.TempDir()
	longTerm := NewLongTermMemoryStore(filepath.Join(memoryDir, "long_term"))
	store := newMemoryDocStore(memoryDir)
	if _, err := longTerm.AddMemory(ctx, MemoryItem{ID: "employer", Type: "profile", Content: "用户在星河科技上班。", EvidenceExcerpts: []string{"e"}}); err != nil {
		t.Fatal(err)
	}
	if err := store.AppendMaterial([]string{"把我公司的信息忘掉"}, time.Now()); err != nil {
		t.Fatal(err)
	}
	scripted := &memoryDocsScriptedModel{responses: []string{
		`{"actions": [{"tool": "forget", "record_ids": ["employer"]}], "done": true}`,
	}}
	model := &beforeCallModel{memoryDocsScriptedModel: scripted, hook: func() {
		if err := longTerm.Purge(ctx, "employer"); err != nil {
			t.Error(err)
		}
		time.Sleep(2 * time.Millisecond)
		if _, err := longTerm.AddMemory(ctx, MemoryItem{ID: "employer", Type: "profile", Content: "用户在云帆科技上班。", EvidenceExcerpts: []string{"e"}}); err != nil {
			t.Error(err)
		}
	}}
	consolidator := &memoryDocsConsolidator{store: store, longTerm: longTerm, tasks: testWorkerTasks(t, nativeFixture(model), nil), location: time.UTC, now: time.Now}
	if err := consolidator.ConsolidateIfStale(ctx); err != nil {
		t.Fatal(err)
	}
	item, err := readMemoryMarkdown(longTerm.memoryPath("employer"))
	if err != nil || !strings.Contains(item.Content, "云帆科技") {
		t.Fatalf("the replacement record was forgotten: %+v err=%v", item, err)
	}
}
