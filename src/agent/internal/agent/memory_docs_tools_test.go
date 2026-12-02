package agent

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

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
