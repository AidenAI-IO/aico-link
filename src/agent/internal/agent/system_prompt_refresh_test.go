package agent

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"aico-agent/internal/agent/contextmanager"
	"aico-agent/internal/agent/messages"
)

func TestWithUserProfileSectionReplacesAndRemoves(t *testing.T) {
	base := "You are the Aiden agent."
	withProfile := withUserProfileSection(base, "- (preference) 用户希望回复尽量简短。")
	if !strings.HasPrefix(withProfile, base+currentUserProfileSectionHeader()) || !strings.HasSuffix(withProfile, "用户希望回复尽量简短。") {
		t.Fatalf("added section = %q", withProfile)
	}
	replaced := withUserProfileSection(withProfile, "- (rule) Always use metric units.")
	if strings.Contains(replaced, "简短") || strings.Count(replaced, "## User profile") != 1 {
		t.Fatalf("replaced section = %q", replaced)
	}
	if got := withUserProfileSection(replaced, ""); got != base {
		t.Fatalf("removed section = %q, want %q", got, base)
	}
}

// The system prompt is written once per session and a session can last for
// days, so a changed profile must replace it in place: a memory the user
// forgets has to leave the prompt before the next model request.
func TestRefreshUserProfileSectionRewritesSystemMessageOnChange(t *testing.T) {
	ctx := context.Background()
	store := NewLongTermMemoryStore(filepath.Join(t.TempDir(), "long_term"))
	if _, err := store.AddMemory(ctx, MemoryItem{ID: "mem_brevity", Type: "preference", Priority: 80, Confidence: 0.9, Content: "用户希望回复尽量简短。", EvidenceExcerpts: []string{"说短一点"}}); err != nil {
		t.Fatal(err)
	}
	profile := func() string {
		value, err := store.ProfilePrompt(ctx, userProfilePromptMaxChars)
		if err != nil {
			t.Fatal(err)
		}
		return value
	}
	manager, err := contextmanager.NewContextManagerFromMessageList(t.TempDir(), []messages.Message{
		{Role: messages.MessageRoleSystem, Content: withUserProfileSection("You are the Aiden agent.", profile())},
		{Role: messages.MessageRoleUser, Content: "hello"},
		{Role: messages.MessageRoleAssistant, Content: "hi", ResponsesResponseID: "resp_1"},
	})
	if err != nil {
		t.Fatal(err)
	}
	sessionID := manager.GetSessionID()

	// Unchanged profile: the session is left alone.
	if err := refreshUserProfileSection(manager, profile()); err != nil {
		t.Fatal(err)
	}
	if manager.GetSessionID() != sessionID {
		t.Fatal("unchanged profile created a new revision")
	}

	if err := store.Forget(ctx, "mem_brevity", "user asked"); err != nil {
		t.Fatal(err)
	}
	if err := refreshUserProfileSection(manager, profile()); err != nil {
		t.Fatal(err)
	}
	messageList := manager.MessageListDump().Messages
	if manager.GetSessionID() == sessionID {
		t.Fatal("changed profile did not create a new revision")
	}
	if messageList[0].Content != "You are the Aiden agent." {
		t.Fatalf("system message = %q, want the profile section removed", messageList[0].Content)
	}
	if len(messageList) != 3 || messageList[1].Content != "hello" || messageList[2].Content != "hi" {
		t.Fatalf("conversation not preserved: %#v", messageList)
	}
	if messageList[2].ResponsesResponseID != "" {
		t.Fatal("revision kept a stale Responses ID")
	}
	if ok, err := manager.HasSessionAncestor(sessionID); err != nil || !ok {
		t.Fatalf("revision lost its lineage to %s: ok=%v err=%v", sessionID, ok, err)
	}
}

// A background task starts without earlier tasks' turns, but a schedule
// created in an earlier task must still find its session.
func TestStartTaskConversationKeepsSystemAndLineage(t *testing.T) {
	ctx := context.Background()
	folder := t.TempDir()
	writer := NewSessionChunkWriter(folder)
	manager, err := contextmanager.NewContextManagerFromMessageList(folder, []messages.Message{
		{Role: messages.MessageRoleSystem, Content: "You are the Aiden agent."},
		{Role: messages.MessageRoleUser, Content: "Check the bookshop's featured title."},
		{Role: messages.MessageRoleState, Content: "screen metadata must not enter recall"},
		{Role: messages.MessageRoleToolResult, Content: "verbose device output must not enter recall"},
		{Role: messages.MessageRoleAssistant, Content: "The featured title is Northbound Lanterns.", ResponsesResponseID: "resp_1"},
	})
	if err != nil {
		t.Fatal(err)
	}
	previous := manager.GetSessionID()
	if err := startTaskConversation(ctx, manager, writer); err != nil {
		t.Fatal(err)
	}
	list := manager.CloneMessageList()
	if len(list) != 1 || list[0].Role != messages.MessageRoleSystem || list[0].Content != "You are the Aiden agent." || list[0].ResponsesResponseID != "" {
		t.Fatalf("task conversation = %+v, want only the system message", list)
	}
	if ok, err := manager.HasSessionAncestor(previous); err != nil || !ok {
		t.Fatalf("HasSessionAncestor(previous) = %v, %v; want true", ok, err)
	}
	fresh := manager.GetSessionID()
	if err := startTaskConversation(ctx, manager, writer); err != nil {
		t.Fatal(err)
	}
	if manager.GetSessionID() != fresh {
		t.Fatal("an already fresh conversation was revised again")
	}
	// An unrelated task and another boundary must not hide the earlier result.
	if err := manager.AppendMessage(messages.Message{Role: messages.MessageRoleUser, Content: "Read the battery level."}); err != nil {
		t.Fatal(err)
	}
	if err := manager.AppendMessage(messages.Message{Role: messages.MessageRoleAssistant, Content: "Battery is 72%."}); err != nil {
		t.Fatal(err)
	}
	if err := startTaskConversation(ctx, manager, writer); err != nil {
		t.Fatal(err)
	}
	tool := NewRecallSessionChunksTool(NewMultiSessionChunkStore(folder))
	output, err := tool.Call(ctx, `{"tags":["bookshop"],"limit":3}`)
	if err != nil {
		t.Fatal(err)
	}
	var recalled struct {
		Results []ChunkRecallResult `json:"results"`
	}
	if err := json.Unmarshal([]byte(output), &recalled); err != nil {
		t.Fatal(err)
	}
	if len(recalled.Results) != 1 || recalled.Results[0].SessionID != previous || !strings.Contains(recalled.Results[0].Summary, "Northbound Lanterns") {
		t.Fatalf("earlier task result not recalled: %s", output)
	}
	if strings.Contains(output, "must not enter recall") || strings.Contains(output, "You are the Aiden agent") {
		t.Fatalf("recall included system instructions or device traces: %s", output)
	}
}

func TestStartTaskConversationArchiveFailurePreservesConversation(t *testing.T) {
	for _, failure := range []string{"canceled", "storage"} {
		t.Run(failure, func(t *testing.T) {
			folder := t.TempDir()
			manager, err := contextmanager.NewContextManagerFromMessageList(folder, []messages.Message{
				{Role: messages.MessageRoleSystem, Content: "system"},
				{Role: messages.MessageRoleUser, Content: "previous task"},
				{Role: messages.MessageRoleNotice, Content: "Interrupt [canceled]; completion is unknown."},
			})
			if err != nil {
				t.Fatal(err)
			}
			previous := manager.GetSessionID()
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			if failure == "canceled" {
				cancel()
			} else if err := os.WriteFile(filepath.Join(folder, "chunks"), []byte("blocked"), 0600); err != nil {
				t.Fatal(err)
			}
			if err := startTaskConversation(ctx, manager, NewSessionChunkWriter(folder)); err == nil {
				t.Fatal("expected archive failure")
			}
			if manager.GetSessionID() != previous || len(manager.CloneMessageList()) != 3 {
				t.Fatal("archive failure discarded the previous task")
			}
		})
	}
}

func TestRestoreTaskConversationKeepsCurrentSettingsAndArchivesAtomically(t *testing.T) {
	for _, failure := range []string{"", "canceled", "storage"} {
		t.Run("failure="+failure, func(t *testing.T) {
			folder := t.TempDir()
			manager, err := contextmanager.NewContextManagerFromMessageList(folder, []messages.Message{
				{Role: messages.MessageRoleSystem, Content: "old settings"},
				{Role: messages.MessageRoleUser, Content: "task A"},
				{Role: messages.MessageRoleAssistant, Content: "waiting for login", ResponsesResponseID: "stale-response"},
			})
			if err != nil {
				t.Fatal(err)
			}
			suspended := manager.GetSessionID()
			_, version := manager.MessageSnapshot()
			other, err := contextmanager.NewTaskRevisionFromMessageListAtVersion(manager, []messages.Message{
				{Role: messages.MessageRoleSystem, Content: "current settings"},
				{Role: messages.MessageRoleUser, Content: "task B"},
				{Role: messages.MessageRoleAssistant, Content: "B is done"},
			}, version, "")
			if err != nil {
				t.Fatal(err)
			}
			if err := manager.Activate(other); err != nil {
				t.Fatal(err)
			}
			current := manager.GetSessionID()
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			if failure == "canceled" {
				cancel()
			} else if failure == "storage" {
				if err := os.WriteFile(filepath.Join(folder, "chunks"), []byte("blocked"), 0600); err != nil {
					t.Fatal(err)
				}
			}
			err = restoreTaskConversation(ctx, manager, suspended, NewSessionChunkWriter(folder))
			if failure != "" {
				if err == nil || manager.GetSessionID() != current || manager.CloneMessageList()[1].Content != "task B" {
					t.Fatalf("failed restore changed the active conversation: %v", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			list := manager.CloneMessageList()
			if list[0].Content != "current settings" || list[1].Content != "task A" || list[2].Content != "waiting for login" || list[2].ResponsesResponseID != "" {
				t.Fatalf("restored conversation has stale settings, turns, or response anchor: %+v", list)
			}
			if manager.GetParentSessionID() != current {
				t.Fatal("restore lost the intervening task's lineage")
			}
		})
	}
}
