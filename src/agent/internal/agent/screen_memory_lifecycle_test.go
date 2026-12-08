package agent

import (
	"context"
	"path/filepath"
	"testing"
	"time"
)

func TestCommitEpisodeDoesNotReviseRecalledScreenMemory(t *testing.T) {
	ctx := context.Background()
	memoryDir := filepath.Join(t.TempDir(), "memory")
	longTerm := NewLongTermMemoryStore(filepath.Join(memoryDir, "long_term"))
	if _, err := longTerm.AddMemory(ctx, MemoryItem{
		ID:               "mem_screen_snapshot",
		Type:             MemoryTypeScreenSnapshot,
		Status:           "active",
		Priority:         80,
		Confidence:       0.9,
		Title:            "Saved screen",
		Content:          "Tracking number QC-1234",
		EvidenceExcerpts: []string{"Tracking number QC-1234"},
		TTL:              "90d",
	}); err != nil {
		t.Fatalf("AddMemory() error = %v", err)
	}
	original, err := readMemoryMarkdown(longTerm.memoryPath("mem_screen_snapshot"))
	if err != nil {
		t.Fatalf("read original screen memory: %v", err)
	}

	plane := NewFilesystemMemoryPlane(memoryDir, DefaultMemoryExtractionConfig(), nil)
	for _, testCase := range []struct {
		id      string
		outcome TaskEpisodeOutcome
	}{
		{id: "ep_screen_success", outcome: TaskEpisodeOutcome{Success: true, VerifierReason: "answer accepted"}},
		{id: "ep_screen_failure", outcome: TaskEpisodeOutcome{Success: false, FailureReason: "answer rejected"}},
	} {
		if err := plane.CommitEpisode(ctx, TaskEpisode{
			ID:                  testCase.id,
			Status:              "active",
			StartedAt:           "2026-08-20T00:00:00Z",
			EndedAt:             "2026-08-20T00:00:01Z",
			UserGoal:            "Recall the saved tracking number",
			RetrievedMemoryRefs: []string{"mem_screen_snapshot"},
			Outcome:             testCase.outcome,
			Events: []TaskEpisodeEvent{
				{EventID: "evt_recall", Type: runEventToolCall, ToolName: "recall_memory"},
			},
		}); err != nil {
			t.Fatalf("CommitEpisode(%s) error = %v", testCase.id, err)
		}
	}

	updated, err := readMemoryMarkdown(longTerm.memoryPath("mem_screen_snapshot"))
	if err != nil {
		t.Fatalf("read updated screen memory: %v", err)
	}
	if updated.Item.Status != original.Item.Status ||
		updated.Item.Confidence != original.Item.Confidence ||
		updated.Item.SuccessCount != original.Item.SuccessCount ||
		updated.Item.FailureCount != original.Item.FailureCount ||
		updated.Item.ExpiresAt != original.Item.ExpiresAt {
		t.Fatalf("episode outcome revised a screen observation: before=%#v after=%#v", original.Item, updated.Item)
	}
}

func TestScreenSnapshotIsNotProfileRelevant(t *testing.T) {
	if isProfileRelevantType(MemoryTypeScreenSnapshot) {
		t.Fatal("screen_snapshot is profile-relevant, want excluded from the User Profile")
	}
}

func TestScreenSnapshotExcludedFromMemoryDocsConsolidation(t *testing.T) {
	ctx := context.Background()
	memoryDir := t.TempDir()
	longTerm := NewLongTermMemoryStore(filepath.Join(memoryDir, "long_term"))
	if _, err := longTerm.AddMemory(ctx, MemoryItem{
		ID:               "mem_qc_shipping",
		Type:             MemoryTypeScreenSnapshot,
		Status:           "active",
		Title:            "WeChat shipping",
		Content:          "SF-93A7-0019-ZX",
		EvidenceExcerpts: []string{"SF-93A7-0019-ZX"},
		Tags:             []string{"shipping"},
		Priority:         95,
	}); err != nil {
		t.Fatalf("AddMemory screen_snapshot: %v", err)
	}

	// Screen snapshots alone must not be offered to memory-docs or trigger an LLM call.
	store := newMemoryDocStore(memoryDir)
	scripted := &memoryDocsScriptedModel{}
	consolidator := &memoryDocsConsolidator{
		store: store, longTerm: longTerm, tasks: testWorkerTasks(t, nativeFixture(scripted), nil),
		location: time.UTC, now: func() time.Time { return time.Date(2027, 3, 1, 9, 0, 0, 0, time.UTC) },
	}
	if err := consolidator.ConsolidateIfStale(ctx); err != nil {
		t.Fatalf("ConsolidateIfStale: %v", err)
	}
	if scripted.calls != 0 {
		t.Fatalf("screen_snapshot triggered %d memory-docs LLM call(s), want 0", scripted.calls)
	}
	if section, err := store.PromptSection(); err != nil || section != "" {
		t.Fatalf("PromptSection = %q, err = %v; want empty", section, err)
	}

	// Screen snapshots also must not consume the memoryDocsRecords limit ahead of ordinary records.
	if _, err := longTerm.AddMemory(ctx, MemoryItem{
		ID:               "mem_fact_theme",
		Type:             "fact",
		Status:           "active",
		Title:            "Theme preference",
		Content:          "Prefers dark mode",
		EvidenceExcerpts: []string{"Prefers dark mode"},
		Priority:         50,
	}); err != nil {
		t.Fatalf("AddMemory fact: %v", err)
	}
	records, err := memoryDocsRecords(ctx, longTerm, 1)
	if err != nil {
		t.Fatalf("memoryDocsRecords: %v", err)
	}
	if len(records) != 1 || records[0].ID != "mem_fact_theme" {
		t.Fatalf("memoryDocsRecords(limit=1) = %+v, want only mem_fact_theme", records)
	}
	// The screen_snapshot remains intact for explicit recall_memory queries and explicit replacements.
	recalled, err := longTerm.Search(ctx, MemoryQuery{Types: []string{MemoryTypeScreenSnapshot}, Limit: 5})
	if err != nil || len(recalled) != 1 || recalled[0].ID != "mem_qc_shipping" {
		t.Fatalf("explicit screen_snapshot search = %+v, err = %v", recalled, err)
	}
	if matched := matchingRecordID(ctx, longTerm, "mem_qc_shipping"); matched != "mem_qc_shipping" {
		t.Fatalf("matchingRecordID(screen_snapshot) = %q, want mem_qc_shipping", matched)
	}
}
