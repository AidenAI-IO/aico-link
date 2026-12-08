package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/tmc/langchaingo/llms"
)

func TestMemoryAgentEditsEntriesAndForgetsRecords(t *testing.T) {
	t.Setenv(memoryDocsEnvVar, "agent")
	ctx := context.Background()
	memoryDir := t.TempDir()
	longTerm := NewLongTermMemoryStore(filepath.Join(memoryDir, "long_term"))

	store := newMemoryDocStore(memoryDir)
	if _, err := longTerm.AddMemory(ctx, MemoryItem{ID: "employer", Type: "profile", Content: "用户在星河科技上班。", EvidenceExcerpts: []string{"e"}}); err != nil {
		t.Fatal(err)
	}
	scripted := &memoryDocsScriptedModel{responses: []string{
		// First consolidation: integrate the record.
		`{"actions": [{"tool": "edit", "file": "user.md", "op": "add", "line": "- 用户在星河科技上班"}], "done": true}`,
		// The user asks to forget the employer and mentions coffee.
		`{"actions": [{"tool": "search", "query": "星河科技"}, {"tool": "edit", "file": "user.md", "op": "delete", "old": "- 不存在的条目"}], "done": false}`,
		`{"actions": [{"tool": "forget", "file": "user.md", "lines": ["- 用户在星河科技上班"], "record_ids": ["employer"]}, {"tool": "edit", "file": "user.md", "op": "add", "line": "- 用户喝咖啡不加糖"}], "done": true}`,
	}}
	consolidator := &memoryDocsConsolidator{store: store, longTerm: longTerm, tasks: testWorkerTasks(t, nativeFixture(scripted), nil), location: time.UTC, now: time.Now}

	if err := consolidator.ConsolidateIfStale(ctx); err != nil {
		t.Fatal(err)
	}
	if err := store.AppendMaterial([]string{"把我公司的信息忘掉吧，另外我喝咖啡不加糖"}, time.Now()); err != nil {
		t.Fatal(err)
	}
	if err := consolidator.ConsolidateIfStale(ctx); err != nil {
		t.Fatal(err)
	}
	if scripted.calls != 3 {
		t.Fatalf("model calls = %d, want 3", scripted.calls)
	}
	// The second step's results report the search hit and the rejected edit.
	// The record was migrated into user.md and deleted by the first run, so
	// search finds only the document entry.
	if !strings.Contains(scripted.inputs[2], "user.md: - 用户在星河科技上班") || strings.Contains(scripted.inputs[2], "record employer") || !strings.Contains(scripted.inputs[2], "old line not found") {
		t.Fatalf("step results = %s", scripted.inputs[2])
	}
	docs, err := store.Read()
	if err != nil || docs.User != "- 用户喝咖啡不加糖" {
		t.Fatalf("user.md = %q, err = %v", docs.User, err)
	}
	if results, err := longTerm.Search(ctx, MemoryQuery{Limit: 10}); err != nil || len(results) != 0 {
		t.Fatalf("records after forget = %#v, err = %v", results, err)
	}
	// Forgetting deletes the record file and leaves no copy in the ledger.
	if _, err := os.Stat(longTerm.memoryPath("employer")); !os.IsNotExist(err) {
		t.Fatalf("forgotten record file still exists: %v", err)
	}
	ledger, err := os.ReadFile(filepath.Join(memoryDir, "user", memoryDocsLedgerFile))
	if err != nil || strings.Contains(string(ledger), "星河科技") || !strings.Contains(string(ledger), memoryDocsForgottenMarker) || !strings.Contains(string(ledger), "用户喝咖啡不加糖") {
		t.Fatalf("ledger = %s, err = %v", ledger, err)
	}
}

func TestMemoryAgentMovesDetailsIntoTopics(t *testing.T) {
	t.Setenv(memoryDocsEnvVar, "agent")
	ctx := context.Background()
	memoryDir := t.TempDir()
	store := newMemoryDocStore(memoryDir)
	// Four entries: removing more than three without a move would be rejected.
	start := "- 用户女儿叫朵朵\n- 朵朵读二年级\n- 朵朵在西湖小学\n- 朵朵喜欢乐高\n- 用户喝咖啡不加糖"
	store.mu.Lock()
	if err := store.writeLocked(memoryDocs{}, memoryDocs{User: start}, time.Now(), "test", nil); err != nil {
		t.Fatal(err)
	}
	if err := store.writeStateLocked(memoryDocsState{ConsolidatedAt: time.Now().Format(time.RFC3339)}); err != nil {
		t.Fatal(err)
	}
	store.mu.Unlock()
	scripted := &memoryDocsScriptedModel{responses: []string{
		`{"actions": [
			{"tool": "edit", "file": "topics/family.md", "op": "add", "line": "- 朵朵读二年级"},
			{"tool": "edit", "file": "topics/family.md", "op": "add", "line": "- 朵朵在西湖小学"},
			{"tool": "edit", "file": "topics/family.md", "op": "add", "line": "- 朵朵喜欢乐高"},
			{"tool": "topic", "file": "topics/family.md", "summary": "家人：女儿朵朵的学校和爱好"},
			{"tool": "edit", "file": "user.md", "op": "delete", "old": "- 朵朵读二年级"},
			{"tool": "edit", "file": "user.md", "op": "delete", "old": "- 朵朵在西湖小学"},
			{"tool": "edit", "file": "user.md", "op": "delete", "old": "- 朵朵喜欢乐高"},
			{"tool": "edit", "file": "user.md", "op": "delete", "old": "- 用户喝咖啡不加糖"}
		], "done": false}`,
		// The deleted entry is reported back once; the agent confirms it.
		`{"actions": [], "done": true}`,
	}}
	consolidator := &memoryDocsConsolidator{store: store, longTerm: NewLongTermMemoryStore(filepath.Join(memoryDir, "long_term")), tasks: testWorkerTasks(t, nativeFixture(scripted), nil), location: time.UTC, now: time.Now}
	if err := store.AppendMaterial([]string{"整理一下我女儿的信息"}, time.Now()); err != nil {
		t.Fatal(err)
	}
	if err := consolidator.ConsolidateIfStale(ctx); err != nil {
		t.Fatal(err)
	}
	// Only the entry whose words appear nowhere else is reported back.
	if scripted.calls != 2 || !strings.Contains(scripted.inputs[1], "用户喝咖啡不加糖") || strings.Contains(scripted.inputs[1], "朵朵读二年级") {
		t.Fatalf("calls = %d, review = %v", scripted.calls, scripted.inputs)
	}
	// Three moved entries do not count as removals; the one real removal is
	// within the limit.
	docs, _ := store.Read()
	if docs.User != "- 用户女儿叫朵朵" {
		t.Fatalf("user.md = %q", docs.User)
	}
	section, err := store.PromptSection()
	if err != nil || !strings.Contains(section, "topics/family.md: 家人：女儿朵朵的学校和爱好") {
		t.Fatalf("prompt section = %q, err = %v", section, err)
	}
}

func TestMemoryTopicLifecycleArchivesEndedAndOverBudgetTopics(t *testing.T) {
	store := newMemoryDocStore(t.TempDir())
	now := time.Date(2027, 6, 1, 0, 0, 0, 0, time.UTC)
	store.mu.Lock()
	defer store.mu.Unlock()
	write := func(topic memoryTopic, used time.Time) {
		t.Helper()
		if err := store.writeTopicLocked(memoryTopic{}, topic, now, "test", nil); err != nil {
			t.Fatal(err)
		}
		if err := store.touchTopicsLocked([]string{topic.Slug}, used); err != nil {
			t.Fatal(err)
		}
	}
	write(memoryTopic{Slug: "trip", State: "active", Summary: "三月北京出差", Until: "2027-03-12", Body: "- 住王府井"}, now.Add(-time.Hour))
	for i := 0; i < memoryIndexMaxTopics+2; i++ {
		write(memoryTopic{Slug: fmt.Sprintf("t%02d", i), State: "active", Summary: "主题", Body: "- x"}, now.Add(-time.Duration(i)*time.Hour))
	}
	if err := store.regenerateIndexLocked(now); err != nil {
		t.Fatal(err)
	}
	topics, _ := store.readTopicsLocked()
	if topics["trip"].State != "archived" {
		t.Fatalf("ended trip state = %q", topics["trip"].State)
	}
	// The least recently used topics leave the index first.
	if topics["t00"].State != "active" || topics[fmt.Sprintf("t%02d", memoryIndexMaxTopics+1)].State != "archived" {
		t.Fatalf("budget fallback archived the wrong topics")
	}
	if index := store.readIndexLocked(); strings.Count(index, "\n")+1 > memoryIndexMaxTopics || strings.Contains(index, "trip") {
		t.Fatalf("index = %s", index)
	}
}

// memoryDocsTruncatingModel reports a truncated answer once, then answers.
type memoryDocsTruncatingModel struct {
	memoryDocsScriptedModel
	truncated bool
}

func (m *memoryDocsTruncatingModel) GenerateContent(ctx context.Context, messages []llms.MessageContent, options ...llms.CallOption) (*llms.ContentResponse, error) {
	if !m.truncated {
		m.truncated = true
		return &llms.ContentResponse{Choices: []*llms.ContentChoice{{Content: "", StopReason: "length"}}}, nil
	}
	return m.memoryDocsScriptedModel.GenerateContent(ctx, messages, options...)
}

func TestMemoryAgentRetriesATruncatedStep(t *testing.T) {
	t.Setenv(memoryDocsEnvVar, "agent")
	memoryDir := t.TempDir()
	store := newMemoryDocStore(memoryDir)
	model := &memoryDocsTruncatingModel{memoryDocsScriptedModel: memoryDocsScriptedModel{responses: []string{
		`{"actions": [{"tool": "edit", "file": "now.md", "op": "add", "line": "- 2027-03-10 飞北京"}], "done": true}`,
	}}}
	consolidator := &memoryDocsConsolidator{store: store, longTerm: NewLongTermMemoryStore(filepath.Join(memoryDir, "long_term")), tasks: testWorkerTasks(t, nativeFixture(model), nil), location: time.UTC, now: time.Now}
	if err := store.AppendMaterial([]string{"3月10日我飞北京"}, time.Now()); err != nil {
		t.Fatal(err)
	}
	if err := consolidator.ConsolidateIfStale(context.Background()); err != nil {
		t.Fatal(err)
	}
	if docs, _ := store.Read(); docs.Now != "- 2027-03-10 飞北京" {
		t.Fatalf("now.md = %q", docs.Now)
	}
}

func TestMemoryAgentCapsRecordBatchAndRejectsUnfinishedRuns(t *testing.T) {
	t.Setenv(memoryDocsEnvVar, "agent")
	ctx := context.Background()
	memoryDir := t.TempDir()
	longTerm := NewLongTermMemoryStore(filepath.Join(memoryDir, "long_term"))

	store := newMemoryDocStore(memoryDir)
	total := memoryAgentRecordBatchMax + 3
	for i := 0; i < total; i++ {
		id := fmt.Sprintf("rec_%02d", i)
		if _, err := longTerm.AddMemory(ctx, MemoryItem{ID: id, Type: "fact", Content: fmt.Sprintf("事实 %02d", i), EvidenceExcerpts: []string{"e"}}); err != nil {
			t.Fatal(err)
		}
	}
	// First run exhausts all steps without finishing: nothing is committed
	// and no record is purged.
	responses := make([]string, 0, memoryAgentMaxSteps+1)
	for i := 0; i < memoryAgentMaxSteps; i++ {
		responses = append(responses, fmt.Sprintf(`{"actions": [{"tool": "edit", "file": "user.md", "op": "add", "line": "- 条目 %d"}], "done": false}`, i))
	}
	// Second run finishes cleanly: only the first batch is purged, leaving the rest pending.
	responses = append(responses, `{"actions": [{"tool": "edit", "file": "user.md", "op": "add", "line": "- 批次完成"}], "done": true}`)
	scripted := &memoryDocsScriptedModel{responses: responses}
	consolidator := &memoryDocsConsolidator{store: store, longTerm: longTerm, tasks: testWorkerTasks(t, nativeFixture(scripted), nil), location: time.UTC, now: time.Now}

	if err := consolidator.ConsolidateIfStale(ctx); err == nil {
		t.Fatal("unfinished worker reported success")
	}
	if n := strings.Count(scripted.inputs[0], `"id":"rec_`); n != memoryAgentRecordBatchMax {
		t.Fatalf("first agent batch held %d records, want %d", n, memoryAgentRecordBatchMax)
	}
	if left, err := longTerm.Search(ctx, MemoryQuery{Limit: 50}); err != nil || len(left) != total {
		t.Fatalf("records left after exhausted run = %d, want %d (err=%v)", len(left), total, err)
	}
	if docs, err := store.Read(); err != nil || strings.Contains(docs.User, "条目") {
		t.Fatalf("an unfinished run committed its edits: %#v (err=%v)", docs, err)
	}

	if err := consolidator.ConsolidateIfStale(ctx); err != nil {
		t.Fatal(err)
	}
	if left, err := longTerm.Search(ctx, MemoryQuery{Limit: 50}); err != nil || len(left) != total-memoryAgentRecordBatchMax {
		t.Fatalf("records left after completed batch = %d, want %d (err=%v)", len(left), total-memoryAgentRecordBatchMax, err)
	}
}

func TestMemoryAgentReportsDetailsDroppedByAMerge(t *testing.T) {
	original := memoryDocs{Now: "- 3月18日去上海见客户\n- 上海之行订了外滩附近的英迪格酒店\n- 用户的办公城市是杭州"}
	for _, tc := range []struct {
		name string
		now  string
		want []string
	}{
		{"merge keeps the hotel", "- 2027年3月18日去上海见客户，住外滩附近的英迪格酒店\n- 用户的办公城市是杭州", nil},
		{"merge drops the hotel", "- 2027年3月18日去上海见客户，下午两点在陆家嘴\n- 用户的办公城市是杭州", []string{"- 上海之行订了外滩附近的英迪格酒店"}},
		{"a corrected value is not a loss", "- 3月18日去上海见客户\n- 上海之行订了外滩附近的英迪格酒店\n- 用户的办公城市是深圳", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			run := &memoryAgentRun{docs: memoryDocs{Now: tc.now}}
			if got := run.droppedLines(original); strings.Join(got, "|") != strings.Join(tc.want, "|") {
				t.Fatalf("dropped = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestMemoryDocsSkipsEmptyInitialConsolidation(t *testing.T) {
	t.Setenv(memoryDocsEnvVar, "agent")
	ctx := context.Background()
	memoryDir := t.TempDir()
	longTerm := NewLongTermMemoryStore(filepath.Join(memoryDir, "long_term"))

	// Simulate a fresh install whose empty index already exists on disk.
	if _, err := longTerm.Search(ctx, MemoryQuery{Limit: 1}); err != nil {
		t.Fatal(err)
	}
	store := newMemoryDocStore(memoryDir)
	scripted := &memoryDocsScriptedModel{responses: []string{`{"actions": [], "done": true}`}}
	consolidator := &memoryDocsConsolidator{store: store, longTerm: longTerm, tasks: testWorkerTasks(t, nativeFixture(scripted), nil), location: time.UTC, now: time.Now}

	if err := consolidator.ConsolidateIfStale(ctx); err != nil {
		t.Fatal(err)
	}
	if len(scripted.inputs) != 0 {
		t.Fatalf("empty initial consolidation called model %d times, want 0", len(scripted.inputs))
	}
	if !store.consolidated() {
		t.Fatal("store.consolidated() = false after empty initial consolidation, want true")
	}
}

type memoryAgentUsageModel struct {
	memoryDocsScriptedModel
	usageResponses []*llms.ContentResponse
}

func (m *memoryAgentUsageModel) GenerateContent(_ context.Context, _ []llms.MessageContent, _ ...llms.CallOption) (*llms.ContentResponse, error) {
	idx := m.calls
	if idx >= len(m.usageResponses) {
		idx = len(m.usageResponses) - 1
	}
	m.calls++
	return m.usageResponses[idx], nil
}

func TestMemoryAgentLogsStepsAndTokenUsage(t *testing.T) {
	t.Setenv(memoryDocsEnvVar, "agent")
	ctx := context.Background()
	memoryDir := t.TempDir()
	longTerm := NewLongTermMemoryStore(filepath.Join(memoryDir, "long_term"))

	if _, err := longTerm.AddMemory(ctx, MemoryItem{ID: "rec_1", Type: "preference", Content: "用户喜欢喝黑咖啡", EvidenceExcerpts: []string{"黑咖啡"}}); err != nil {
		t.Fatal(err)
	}
	store := newMemoryDocStore(memoryDir)
	usageModel := &memoryAgentUsageModel{
		usageResponses: []*llms.ContentResponse{
			{Choices: []*llms.ContentChoice{{
				Content: `{"actions": [{"tool": "search", "query": "咖啡"}], "done": false}`,
				GenerationInfo: map[string]any{
					"prompt_tokens":     1000,
					"cached_tokens":     400,
					"completion_tokens": 50,
				},
			}}},
			{Choices: []*llms.ContentChoice{{
				Content: `{"actions": [{"tool": "edit", "file": "user.md", "op": "add", "line": "- 用户喜欢喝黑咖啡"}], "done": true}`,
				GenerationInfo: map[string]any{
					"prompt_tokens":     1200,
					"cached_tokens":     900,
					"completion_tokens": 80,
				},
			}}},
		},
	}
	var logBuf bytes.Buffer
	logger := &Logger{logger: log.New(&logBuf, "", 0), minimumLevel: configuredLoggingLevel("info")}
	consolidator := &memoryDocsConsolidator{
		store: store, longTerm: longTerm, tasks: testWorkerTasks(t, nativeFixture(usageModel), logger),
		location: time.UTC, now: time.Now, logger: logger,
	}
	if err := consolidator.ConsolidateIfStale(ctx); err != nil {
		t.Fatal(err)
	}
	joined := logBuf.String()
	for _, want := range []string{
		"step=1 tokens=in:1000/cached:400/out:50",
		"step=2 tokens=in:1200/cached:900/out:80",
		"tokens=in:2200/cached:1300/out:130",
	} {
		if !strings.Contains(joined, want) {
			t.Fatalf("logs missing %q:\n%s", want, joined)
		}
	}
}

// A run that had an edit rejected may have lost a new record's content, so it
// commits its other edits but keeps the batch's records, marked integrated so
// they are not consolidated again.
func TestMemoryAgentKeepsRecordsWhenAnEditWasRejected(t *testing.T) {
	t.Setenv(memoryDocsEnvVar, "agent")
	ctx := context.Background()
	memoryDir := t.TempDir()
	longTerm := NewLongTermMemoryStore(filepath.Join(memoryDir, "long_term"))
	store := newMemoryDocStore(memoryDir)
	for id, content := range map[string]string{"coffee": "用户喝咖啡不加糖。", "allergy": "用户对花生过敏。"} {
		if _, err := longTerm.AddMemory(ctx, MemoryItem{ID: id, Type: "profile", Content: content, EvidenceExcerpts: []string{"e"}}); err != nil {
			t.Fatal(err)
		}
	}
	scripted := &memoryDocsScriptedModel{responses: []string{
		`{"actions": [{"tool": "edit", "file": "user.md", "op": "add", "line": "- 用户喝咖啡不加糖"}, {"tool": "edit", "file": "user.md", "op": "replace", "old": "- 不存在的条目", "line": "- 用户对花生过敏"}], "done": true}`,
	}}
	consolidator := &memoryDocsConsolidator{store: store, longTerm: longTerm, tasks: testWorkerTasks(t, nativeFixture(scripted), nil), location: time.UTC, now: time.Now}

	if err := consolidator.ConsolidateIfStale(ctx); err != nil {
		t.Fatal(err)
	}
	if docs, err := store.Read(); err != nil || docs.User != "- 用户喝咖啡不加糖" {
		t.Fatalf("accepted edits were not committed: user.md = %q, err = %v", docs.User, err)
	}
	for _, id := range []string{"coffee", "allergy"} {
		if _, err := os.Stat(longTerm.memoryPath(id)); err != nil {
			t.Fatalf("record %s was deleted after a rejected edit: %v", id, err)
		}
	}
	if err := consolidator.ConsolidateIfStale(ctx); err != nil || scripted.calls != 1 {
		t.Fatalf("kept records were consolidated again: calls=%d err=%v", scripted.calls, err)
	}
}

// An edit whose arguments cannot be decoded (whether invalid JSON caught by
// ValidateInput or valid JSON with wrong field types) never ran, so it counts
// as a rejected edit and the batch keeps its records.
func TestMemoryAgentKeepsRecordsWhenEditArgumentsAreMalformed(t *testing.T) {
	t.Setenv(memoryDocsEnvVar, "agent")
	for _, tc := range []struct {
		name string
		args string
	}{
		{name: "wrong_type", args: `{"file":"user.md","op":"add","line":["- 用户对花生过敏"]}`},
		{name: "invalid_json", args: `{"file":"user.md","op":"add","line":"- 用户对花生过敏"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			memoryDir := t.TempDir()
			longTerm := NewLongTermMemoryStore(filepath.Join(memoryDir, "long_term"))
			store := newMemoryDocStore(memoryDir)
			if _, err := longTerm.AddMemory(ctx, MemoryItem{ID: "allergy", Type: "profile", Content: "用户对花生过敏。", EvidenceExcerpts: []string{"e"}}); err != nil {
				t.Fatal(err)
			}
			badEdit := &llms.ContentResponse{Choices: []*llms.ContentChoice{{ToolCalls: []llms.ToolCall{
				{ID: "call_1", Type: "function", FunctionCall: &llms.FunctionCall{Name: "edit", Arguments: tc.args}},
			}}}}
			model := &scriptedModel{responses: []*llms.ContentResponse{badEdit, contentResponse("DONE")}}
			consolidator := &memoryDocsConsolidator{store: store, longTerm: longTerm, tasks: testWorkerTasks(t, model, nil), location: time.UTC, now: time.Now}
			if err := consolidator.ConsolidateIfStale(ctx); err != nil {
				t.Fatal(err)
			}
			if _, err := os.Stat(longTerm.memoryPath("allergy")); err != nil {
				t.Fatalf("record was deleted after a malformed edit: %v", err)
			}
		})
	}
}

// A response that asks for two edits runs one. If the model then replies
// DONE without resending the other, the batch keeps its records — including
// on native Interactions where all calls stay in the transcript.
func TestMemoryAgentKeepsRecordsWhenACallDidNotRun(t *testing.T) {
	t.Setenv(memoryDocsEnvVar, "agent")
	for _, tc := range []struct {
		name         string
		interactions bool
	}{
		{name: "responses"},
		{name: "interactions", interactions: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			memoryDir := t.TempDir()
			longTerm := NewLongTermMemoryStore(filepath.Join(memoryDir, "long_term"))
			store := newMemoryDocStore(memoryDir)
			for id, content := range map[string]string{"coffee": "用户喝咖啡不加糖。", "allergy": "用户对花生过敏。"} {
				if _, err := longTerm.AddMemory(ctx, MemoryItem{ID: id, Type: "profile", Content: content, EvidenceExcerpts: []string{"e"}}); err != nil {
					t.Fatal(err)
				}
			}
			choice := &llms.ContentChoice{ToolCalls: []llms.ToolCall{
				{ID: "call_1", Type: "function", FunctionCall: &llms.FunctionCall{Name: "edit", Arguments: `{"file":"user.md","op":"add","line":"- 用户喝咖啡不加糖"}`}},
				{ID: "call_2", Type: "function", FunctionCall: &llms.FunctionCall{Name: "edit", Arguments: `{"file":"user.md","op":"add","line":"- 用户对花生过敏"}`}},
			}}
			if tc.interactions {
				choice.GenerationInfo = map[string]any{
					"interactions_steps": []json.RawMessage{
						json.RawMessage(`{"type":"function_call","id":"call_1","name":"edit"}`),
						json.RawMessage(`{"type":"function_call","id":"call_2","name":"edit"}`),
					},
				}
			}
			twoEdits := &llms.ContentResponse{Choices: []*llms.ContentChoice{choice}}
			model := &scriptedModel{responses: []*llms.ContentResponse{twoEdits, contentResponse("DONE")}}
			consolidator := &memoryDocsConsolidator{store: store, longTerm: longTerm, tasks: testWorkerTasks(t, model, nil), location: time.UTC, now: time.Now}
			if err := consolidator.ConsolidateIfStale(ctx); err != nil {
				t.Fatal(err)
			}
			for _, id := range []string{"coffee", "allergy"} {
				if _, err := os.Stat(longTerm.memoryPath(id)); err != nil {
					t.Fatalf("record %s was deleted although an edit did not run: %v", id, err)
				}
			}
		})
	}
}
