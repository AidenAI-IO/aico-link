package agent

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestMemoryAgentEditsEntriesAndForgetsRecords(t *testing.T) {
	t.Setenv(memoryDocsEnvVar, "agent")
	ctx := context.Background()
	memoryDir := t.TempDir()
	longTerm := NewLongTermMemoryStore(filepath.Join(memoryDir, "long_term"))
	temporary := NewLongTermMemoryStore(filepath.Join(memoryDir, "temporary"))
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
	consolidator := &memoryDocsConsolidator{store: store, longTerm: longTerm, temporary: temporary, model: scripted, location: time.UTC, now: time.Now}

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
	if !strings.Contains(scripted.inputs[2], "record employer") || !strings.Contains(scripted.inputs[2], "old line not found") {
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
