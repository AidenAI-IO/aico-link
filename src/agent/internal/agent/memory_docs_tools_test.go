package agent

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func callMemoryRecall(t *testing.T, tool *RecallMemoryTool, input string) []MemoryResult {
	t.Helper()
	raw, err := tool.Call(context.Background(), input)
	if err != nil {
		t.Fatal(err)
	}
	var out struct{ Results []MemoryResult }
	if err := json.Unmarshal([]byte(raw), &out); err != nil {
		t.Fatal(err)
	}
	return out.Results
}

func TestRecallMemoryScreensIsolatedAndNewestFirst(t *testing.T) {
	root := t.TempDir()
	store := NewLongTermMemoryStore(filepath.Join(root, "long_term"))
	temp := NewLongTermMemoryStore(filepath.Join(root, "temporary"))
	docs := memoryDocStoreFor(store)
	if err := docs.writeLocked(memoryDocs{}, memoryDocs{User: strings.Repeat("- parcel\n", 20), Now: "- parcel today"}, time.Now(), "test", nil); err != nil {
		t.Fatal(err)
	}
	for _, s := range []*LongTermMemoryStore{store, temp} {
		if _, err := s.AddMemory(context.Background(), MemoryItem{Type: "fact", Content: "parcel", Tags: []string{"parcel"}, EvidenceExcerpts: []string{"test"}}); err != nil {
			t.Fatal(err)
		}
	}
	tool := NewRecallMemoryToolWithTemporary(store, temp)
	query := `{"types":["screen_snapshot"],"tags":["parcel"]}`
	if got := callMemoryRecall(t, tool, query); len(got) != 0 {
		t.Fatalf("got %d results without saved screens", len(got))
	}
	for i, id := range []string{"mem_b", "mem_c", "mem_a"} {
		item := MemoryItem{ID: id, Type: MemoryTypeScreenSnapshot, Content: "parcel", CreatedAt: time.Unix(1700000000+int64(i), 0).UTC().Format(time.RFC3339), Priority: 90 - i, EvidenceExcerpts: []string{"test"}}
		if i == 0 {
			item.Tags = []string{"parcel"}
		}
		if _, err := store.AddMemory(context.Background(), item); err != nil {
			t.Fatal(err)
		}
	}
	for input, want := range map[string]string{
		`{"types":["screen_snapshot"]}`:           "mem_a,mem_c,mem_b",
		`{"types":["screen_snapshot"],"limit":1}`: "mem_a",
		query: "mem_b,mem_a,mem_c",
	} {
		var ids []string
		for _, result := range callMemoryRecall(t, tool, input) {
			ids = append(ids, result.ID)
		}
		if got := strings.Join(ids, ","); got != want {
			t.Errorf("%s: got %s, want %s", input, got, want)
		}
	}
}

func TestRecallMemoryRanksDocumentsWithRecords(t *testing.T) {
	store := NewLongTermMemoryStore(filepath.Join(t.TempDir(), "long_term"))
	docs := memoryDocStoreFor(store)
	before := memoryDocs{User: "- 喜欢靠窗\n- 喜欢看书", Now: "- 明天取快递"}
	if err := docs.writeLocked(memoryDocs{}, before, time.Now(), "test", nil); err != nil {
		t.Fatal(err)
	}
	topic := memoryTopic{Slug: "shipping", State: "active", Summary: "快递", Body: "- 取件柜在楼下"}
	if err := docs.writeTopicLocked(memoryTopic{}, topic, time.Now(), "test", nil); err != nil {
		t.Fatal(err)
	}
	if _, err := store.AddMemory(context.Background(), MemoryItem{ID: "mem_exact", Type: "fact", Tags: []string{"快递公司"}, Content: "顺丰", EvidenceExcerpts: []string{"test"}}); err != nil {
		t.Fatal(err)
	}
	tool := NewRecallMemoryTool(store)
	query := `{"tags":["快递公司"],"limit":1}`
	tool.SetRerankModel(&recallRerankScriptedModel{raw: `{"ids":["topics/shipping.md"]}`})
	if got := callMemoryRecall(t, tool, query); len(got) != 1 || got[0].ID != "mem_exact" {
		t.Fatalf("exact match lost to partial document hit: %+v", got)
	}
	if docs.readUsageLocked()["shipping"] != "" {
		t.Fatal("discarded topic was marked used")
	}
	if got := callMemoryRecall(t, tool, `{"limit":2}`); len(got) != 2 || got[0].ID != "mem_exact" || got[1].MemoryScope != "document" {
		t.Fatalf("browse failed to include both sources: %+v", got)
	}
	if got := callMemoryRecall(t, tool, `{"types":["fact"],"limit":2}`); len(got) != 2 || got[1].Title != "now.md" {
		t.Fatalf("fact browse lost the current plan: %+v", got)
	}
	// A second matching record enables the existing model rerank. The
	// duplicate document line should occupy only one slot.
	if _, err := store.AddMemory(context.Background(), MemoryItem{ID: "mem_copy", Type: "fact", Tags: []string{"快递公司"}, Content: "明天取快递", EvidenceExcerpts: []string{"test"}}); err != nil {
		t.Fatal(err)
	}
	if got := callMemoryRecall(t, tool, query); len(got) != 1 || got[0].ID != topic.file() || docs.readUsageLocked()["shipping"] == "" {
		t.Fatalf("reranked topic not returned and tracked: %+v", got)
	}
	if got := callMemoryRecall(t, tool, `{"tags":["快递公司"]}`); len(got) != 3 {
		t.Fatalf("expected one result for the duplicate line: %+v", got)
	}
	if after, err := docs.Read(); err != nil || after != before {
		t.Fatalf("recall changed documents: %+v, %v", after, err)
	}
}

func TestMemoryDocsToolsSaveRecallAndForgetEntries(t *testing.T) {
	t.Setenv(memoryDocsEnvVar, "agent")
	ctx := context.Background()
	memoryDir := t.TempDir()
	longTerm := NewLongTermMemoryStore(filepath.Join(memoryDir, "long_term"))
	docs := memoryDocStoreFor(longTerm)
	docs.mu.Lock()
	if err := docs.writeStateLocked(memoryDocsState{ConsolidatedAt: time.Now().Format(time.RFC3339)}); err != nil {
		t.Fatal(err)
	}
	if err := docs.writeTopicLocked(memoryTopic{}, memoryTopic{Slug: "family", State: "active", Summary: "家人", Body: "- 女儿朵朵读二年级"}, time.Now(), "test", nil); err != nil {
		t.Fatal(err)
	}
	docs.mu.Unlock()

	// A durable fact goes to user.md and a one-off plan to now.md instead of
	// being refused.
	if out, err := NewSaveMemoryTool(longTerm).Call(ctx, `{"type":"preference","content":"用户喜欢靠过道座位","durable":true}`); err != nil || !strings.Contains(out, `"file":"user.md"`) {
		t.Fatalf("save durable = %s, err = %v", out, err)
	}
	out, err := NewSaveMemoryTool(longTerm).Call(ctx, `{"type":"fact","content":"用户 3月10日飞北京","durable":false}`)
	if err != nil || !strings.Contains(out, `"file":"now.md"`) {
		t.Fatalf("save plan = %s, err = %v", out, err)
	}
	// Recall finds document entries and topic content.
	recall := NewRecallMemoryToolWithTemporary(longTerm, NewLongTermMemoryStore(filepath.Join(memoryDir, "temporary")))
	if got := callMemoryRecall(t, recall, `{"types":["preference"],"tags":["过道"]}`); len(got) != 1 || got[0].Title != "user.md" {
		t.Fatalf("saved preference missing: %+v", got)
	}
	found, err := recall.Call(ctx, `{"tags":["北京"]}`)
	if err != nil || !strings.Contains(found, "now.md#") {
		t.Fatalf("recall plan = %s, err = %v", found, err)
	}
	if found, err = recall.Call(ctx, `{"tags":["朵朵"]}`); err != nil || !strings.Contains(found, "topics/family.md") {
		t.Fatalf("recall topic = %s, err = %v", found, err)
	}
	// Forgetting an entry by its id deletes it.
	id := memoryDocEntryID("now.md", "- 用户 3月10日飞北京")
	if _, err := NewForgetMemoryTool(longTerm).Call(ctx, `{"id":"`+id+`"}`); err != nil {
		t.Fatal(err)
	}
	if current, _ := docs.Read(); strings.Contains(current.Now, "北京") || !strings.Contains(current.User, "靠过道") {
		t.Fatalf("documents after forget = %#v", current)
	}
}

func TestMemoryDocsSaveReplacesTheNamedEntry(t *testing.T) {
	t.Setenv(memoryDocsEnvVar, "agent")
	ctx := context.Background()
	memoryDir := t.TempDir()
	longTerm := NewLongTermMemoryStore(filepath.Join(memoryDir, "long_term"))
	docs := memoryDocStoreFor(longTerm)
	docs.mu.Lock()
	if err := docs.writeLocked(memoryDocs{}, memoryDocs{User: "- 我的办公城市是杭州。\n- 用户喜欢靠过道座位"}, time.Now(), "test", nil); err != nil {
		t.Fatal(err)
	}
	if err := docs.writeStateLocked(memoryDocsState{ConsolidatedAt: time.Now().Format(time.RFC3339)}); err != nil {
		t.Fatal(err)
	}
	docs.mu.Unlock()
	if _, err := longTerm.AddMemory(ctx, MemoryItem{ID: "fixture_dark_mode", Type: "preference", Content: "The user prefers dark mode.", EvidenceExcerpts: []string{"e"}}); err != nil {
		t.Fatal(err)
	}
	save := NewSaveMemoryTool(longTerm)

	// The line as shown in the prompt, without its list marker, replaces it.
	if out, err := save.Call(ctx, `{"type":"profile","content":"我的办公城市是深圳","durable":true,"replaces_id":"我的办公城市是杭州"}`); err != nil || !strings.Contains(out, `"replaced"`) {
		t.Fatalf("replace by text = %s, err = %v", out, err)
	}
	// An id from recall names the entry too.
	id := memoryDocEntryID("user.md", "- 我的办公城市是深圳")
	if _, err := save.Call(ctx, `{"type":"profile","content":"我的办公城市是成都","durable":true,"replaces_id":"`+id+`","expected_revision":1}`); err != nil {
		t.Fatal(err)
	}
	// A record not yet merged is deleted so it cannot come back.
	if _, err := save.Call(ctx, `{"type":"preference","content":"用户界面用浅色模式","durable":true,"replaces_id":"The user prefers dark mode."}`); err != nil {
		t.Fatal(err)
	}
	current, _ := docs.Read()
	if strings.Contains(current.User, "杭州") || strings.Contains(current.User, "深圳") || !strings.Contains(current.User, "成都") || !strings.Contains(current.User, "靠过道") {
		t.Fatalf("user.md = %q", current.User)
	}
	if left, err := longTerm.Search(ctx, MemoryQuery{Limit: 10}); err != nil || len(left) != 0 {
		t.Fatalf("records left = %v, err = %v", left, err)
	}
}
