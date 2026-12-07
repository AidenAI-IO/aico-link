package agent

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"aico-agent/internal/agent/messages"
)

func openTestGUIConversation(t *testing.T, writer *SessionChunkWriter) (string, func()) {
	t.Helper()
	cm, err := writer.openGUIConversation(context.Background(), "Operate the phone.", "")
	if err != nil {
		t.Fatal(err)
	}
	if err := cm.AppendMessage(messages.Message{Role: messages.MessageRoleUser, Content: "open the banking app"}); err != nil {
		t.Fatal(err)
	}
	return cm.GetSessionFolder(), func() {
		if err := writer.archiveGUIConversation(context.Background(), cm); err != nil {
			t.Fatal(err)
		}
	}
}

// A transcript shared by a paused task and a schedule survives until both
// owners let it go, in either order.
func TestGUIConversationKeepsTranscriptWhileAnyOwnerRemains(t *testing.T) {
	for _, first := range []string{guiOwnerScheduled, guiOwnerPaused} {
		writer := NewSessionChunkWriter(t.TempDir())
		dir, archive := openTestGUIConversation(t, writer)
		for _, owner := range []string{guiOwnerScheduled, guiOwnerPaused} {
			if err := markGUIConversation(dir, owner); err != nil {
				t.Fatal(err)
			}
		}
		archive()
		second := guiOwnerPaused
		if first == guiOwnerPaused {
			second = guiOwnerScheduled
		}
		if err := writer.cleanupGUIConversation(filepath.Base(dir), first); err != nil {
			t.Fatal(err)
		}
		if _, err := os.Stat(filepath.Join(dir, ".current_session")); err != nil {
			t.Fatalf("releasing %s removed a transcript still owned by %s: %v", first, second, err)
		}
		if err := writer.cleanupGUIConversation(filepath.Base(dir), second); err != nil {
			t.Fatal(err)
		}
		if _, err := os.Stat(dir); !os.IsNotExist(err) {
			t.Fatalf("transcript survived its last owner: %v", err)
		}
	}
}

// A paused task's transcript whose archive failed is archived by the next GUI
// run but kept for the resume.
func TestGUIArchiveRecoveryKeepsAPausedTranscript(t *testing.T) {
	writer := NewSessionChunkWriter(t.TempDir())
	dir, _ := openTestGUIConversation(t, writer)
	if err := markGUIConversation(dir, guiOwnerPaused); err != nil {
		t.Fatal(err)
	}
	// The archive at the end of the paused run did not happen; the pending
	// record still names this transcript.
	if _, err := writer.openGUIConversation(context.Background(), "Operate the phone.", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, ".current_session")); err != nil {
		t.Fatalf("recovery removed the paused transcript: %v", err)
	}
	if _, err := writer.openGUIConversation(context.Background(), "Operate the phone.", filepath.Base(dir)); err != nil {
		t.Fatalf("paused transcript cannot be resumed: %v", err)
	}
}

// Cancelling a paused task while its archive is pending releases the task's
// hold at once; the retried archive then removes the transcript.
func TestReleasingAPausedTranscriptWhileItsArchiveIsPending(t *testing.T) {
	writer := NewSessionChunkWriter(t.TempDir())
	dir, _ := openTestGUIConversation(t, writer)
	if err := markGUIConversation(dir, guiOwnerPaused); err != nil {
		t.Fatal(err)
	}
	// The archive at pause time failed, so the pending record still names it.
	if err := writer.cleanupGUIConversation(filepath.Base(dir), guiOwnerPaused); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, guiOwnerPaused)); !os.IsNotExist(err) {
		t.Fatalf("cancelled task still holds its transcript: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, ".current_session")); err != nil {
		t.Fatalf("transcript removed before its archive: %v", err)
	}
	if _, err := writer.openGUIConversation(context.Background(), "Operate the phone.", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatalf("archived transcript without owners survived: %v", err)
	}
}
