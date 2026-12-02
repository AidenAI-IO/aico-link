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
