package contextmanager

import (
	"fmt"
	"testing"

	"aico-agent/internal/agent/messages"
)

func TestLatestTaskSessionUsesActivatedRevisionsAndLegacyMetadata(t *testing.T) {
	for _, legacy := range []bool{false, true} {
		t.Run(fmt.Sprintf("legacy=%t", legacy), func(t *testing.T) {
			folder := t.TempDir()
			manager, err := NewContextManager(folder, "system")
			if err != nil {
				t.Fatal(err)
			}
			origin := manager.GetSessionID()
			child, err := NewContextManagerRevisionFromMessageList(manager, manager.CloneMessageList())
			if err != nil {
				t.Fatal(err)
			}
			if legacy {
				for _, id := range []string{origin, child.GetSessionID()} {
					metadata, _, err := loadSessionMetadata(folder, id)
					if err != nil {
						t.Fatal(err)
					}
					metadata.ConversationID = ""
					if err := saveSessionMetadata(folder, id, metadata); err != nil {
						t.Fatal(err)
					}
				}
			}
			if got, err := manager.LatestTaskSession(origin); err != nil || got != origin {
				t.Fatalf("unactivated candidate selected: %s, %v", got, err)
			}
			if err := manager.Activate(child); err != nil {
				t.Fatal(err)
			}
			_, version := manager.MessageSnapshot()
			other, err := NewTaskRevisionFromMessageListAtVersion(manager, manager.CloneMessageList(), version, "")
			if err != nil {
				t.Fatal(err)
			}
			if err := manager.Activate(other); err != nil {
				t.Fatal(err)
			}
			manager, err = LoadContextManagerFromCurrentSession(folder)
			if err != nil {
				t.Fatal(err)
			}
			if got, err := manager.LatestTaskSession(origin); err != nil || got != child.GetSessionID() {
				t.Fatalf("latest task revision = %s, %v; want %s", got, err, child.GetSessionID())
			}
		})
	}
}

func TestHasSessionAncestorFollowsCompactionAndClearedRoot(t *testing.T) {
	folder := t.TempDir()
	root, err := NewContextManagerFromMessageList(folder, []messages.Message{{Role: messages.MessageRoleSystem, Content: "system"}})
	if err != nil {
		t.Fatal(err)
	}
	child, err := NewContextManagerRevisionFromMessageList(root, root.CloneMessageList())
	if err != nil {
		t.Fatal(err)
	}
	grandchild, err := NewContextManagerRevisionFromMessageList(child, child.CloneMessageList())
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{root.GetSessionID(), child.GetSessionID(), grandchild.GetSessionID()} {
		ok, err := grandchild.HasSessionAncestor(id)
		if err != nil || !ok {
			t.Fatalf("HasSessionAncestor(%q) = %v, %v", id, ok, err)
		}
	}
	if ok, err := grandchild.HasSessionAncestor("unrelated"); err != nil || ok {
		t.Fatalf("unrelated = %v, %v", ok, err)
	}

	cleared, err := NewContextManagerCandidate(folder, "new root")
	if err != nil {
		t.Fatal(err)
	}
	if err := grandchild.Activate(cleared); err != nil {
		t.Fatal(err)
	}
	if ok, err := grandchild.HasSessionAncestor(root.GetSessionID()); err != nil || ok {
		t.Fatalf("cleared root still matched: %v, %v", ok, err)
	}
}
