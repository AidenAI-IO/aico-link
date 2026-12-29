package agent

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"aico-agent/internal/stream"
)

func TestRawConversationRetriesFailedAncestorSync(t *testing.T) {
	root := t.TempDir()
	store := newTestConversationStore(t, "", nil)
	store.path = filepath.Join(root, "new-config", "conversation", "messages.jsonl")
	ancestor := filepath.Join(root, "new-config")
	fail := true
	retried := false
	store.syncDirectory = func(path string) error {
		if path == ancestor {
			if fail {
				return errors.New("injected ancestor sync failure")
			}
			retried = true
		}
		return syncConversationDirectory(path)
	}
	message := ConversationMessage{ID: "user:durable", Message: Message{Type: "user", RequestID: "durable", Content: "question"}}
	record := conversationUpdate{Message: &message, Revision: 1}
	if store.persist(record) {
		t.Fatal("accepted a record before its ancestor sync completed")
	}
	if _, err := os.Stat(filepath.Dir(store.path)); err != nil {
		t.Fatal(err)
	}
	// The directories exist now; the unfinished ancestor sync must still run.
	fail = false
	if !store.persist(record) || !retried {
		t.Fatal("retry skipped the unfinished ancestor sync")
	}
	if got := newTestConversationStore(t, store.path, nil); len(got.messages) != 1 || got.messages[0].ID != message.ID {
		t.Fatal("successful retry did not persist the acceptance record")
	}
}

// Saving a result card drops the queue event it came from, so the card must be
// on stable storage first. A task card can be rebuilt.
func TestResultCardWaitsForStableStorage(t *testing.T) {
	store := newTestConversationStore(t, "", nil)
	store.path = filepath.Join(t.TempDir(), "messages.jsonl")
	store.syncDirectory = func(string) error { return errors.New("injected sync failure") }
	for kind, want := range map[string]bool{"result": false, "task": true} {
		message := ConversationMessage{ID: kind, Card: &Card{CardID: kind, Kind: kind}, Message: Message{Type: "card"}}
		if got := store.persist(conversationUpdate{Message: &message, Revision: 1}); got != want {
			t.Errorf("persist %s card = %t without a sync, want %t", kind, got, want)
		}
	}
}

func waitConversationError(t *testing.T, failures <-chan error) {
	t.Helper()
	select {
	case <-failures:
	case <-time.After(3 * time.Second):
		t.Fatal("journal failure was not observed")
	}
}

func blockConversationJournal(t *testing.T, store *conversationStore) func() {
	t.Helper()
	flushConversation(t, store)
	if err := os.Rename(store.path, store.path+".saved"); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(store.path, 0700); err != nil {
		t.Fatal(err)
	}
	return func() {
		t.Helper()
		if err := os.Remove(store.path); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(store.path+".saved", store.path); err != nil {
			t.Fatal(err)
		}
	}
}

func TestRawConversationRetriesInitialAppendBeforeCheckpointing(t *testing.T) {
	path := filepath.Join(t.TempDir(), "messages.jsonl")
	failures := make(chan error, 32)
	store := newTestConversationStore(t, path, func(err error) {
		select {
		case failures <- err:
		default:
		}
	})
	restore := blockConversationJournal(t, store)
	store.observe(conversationEvent(stream.EventTextDelta, "A"))
	waitConversationError(t, failures)
	// Repair while the worker is idle or waiting for disk, then enqueue a due
	// delta. The memory row already exists but its first journal append failed.
	store.persistence.disk.Lock()
	restore()
	store.mu.Lock()
	id := store.messages[0].ID
	store.checkpoints[id] = time.Now().Add(-2 * time.Second)
	store.mu.Unlock()
	store.observe(conversationEvent(stream.EventTextDelta, "B"))
	store.persistence.disk.Unlock()
	flushConversation(t, store)
	restored := newTestConversationStore(t, path, nil)
	if len(restored.messages) != 1 || restored.messages[0].ID != id || restored.messages[0].Content != "AB" || restored.messages[0].Status != "interrupted" {
		t.Fatalf("recovered initial append: %+v", restored.messages)
	}
}

func TestRawConversationFinalFallbackSurvivesRestartAndKeepsRevision(t *testing.T) {
	path := filepath.Join(t.TempDir(), "messages.jsonl")
	failures := make(chan error, 32)
	store := newConversationStore(path, func(err error) {
		select {
		case failures <- err:
		default:
		}
	})
	store.observe(conversationEvent(stream.EventTextDelta, "A"))
	flushConversation(t, store)
	store.mu.Lock()
	id := store.messages[0].ID
	store.checkpoints[id] = time.Now().Add(-2 * time.Second)
	store.mu.Unlock()
	store.observe(conversationEvent(stream.EventTextDelta, "B"))
	flushConversation(t, store)
	restore := blockConversationJournal(t, store)
	store.appendMessage(Message{Type: "assistant", RequestID: "run", Content: "ABC"})
	waitConversationError(t, failures)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := store.persistence.close(ctx); err == nil {
		t.Fatal("shutdown hid pending journal writes")
	}
	data, err := os.ReadFile(store.checkpointPath(id))
	if err != nil {
		t.Fatal(err)
	}
	var saved conversationUpdate
	if err := json.Unmarshal(data, &saved); err != nil {
		t.Fatal(err)
	}
	if saved.Message.Content != "ABC" || saved.Message.Status != "" {
		t.Fatalf("fallback=%+v", saved)
	}
	restore()
	restored := newTestConversationStore(t, path, nil)
	again := newTestConversationStore(t, path, nil)
	for _, snapshot := range []*conversationStore{restored, again} {
		if len(snapshot.messages) != 1 || snapshot.messages[0].ID != id || snapshot.messages[0].Content != "ABC" || snapshot.messages[0].Status != "" {
			t.Fatalf("final was lost after restart: %+v", snapshot.messages)
		}
	}
	if _, err := os.Stat(store.checkpointPath(id)); !os.IsNotExist(err) {
		t.Fatalf("durable final retained checkpoint: %v", err)
	}
}

func TestRawConversationSlowDiskDoesNotBlockSemanticDeliveryOrSnapshots(t *testing.T) {
	store := newTestConversationStore(t, filepath.Join(t.TempDir(), "messages.jsonl"), nil)
	broadcaster := newSemanticEventBroadcaster(16)
	broadcaster.observe = store.observe
	_, events, unsubscribe := broadcaster.SubscribeLatest()
	defer unsubscribe()
	store.persistence.disk.Lock()
	defer store.persistence.disk.Unlock()
	done := make(chan error, 1)
	go func() {
		for _, text := range []string{"first", " second"} {
			event := conversationEvent(stream.EventTextDelta, text)
			event.EventID = text
			if err := broadcaster.Publish(event); err != nil {
				done <- err
				return
			}
		}
		done <- nil
	}()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("disk blocked the semantic producer")
	}
	for expected := uint64(1); expected <= 2; expected++ {
		select {
		case event := <-events:
			if event.Sequence != expected {
				t.Fatalf("sequence=%d", event.Sequence)
			}
		default:
			t.Fatal("disk delayed live delivery")
		}
	}
	server := &Server{conversation: store}
	server.conversationOnce.Do(func() {})
	page := rawPage(t, server, "limit=50")
	if len(page.Messages) != 1 || page.Messages[0].Content != "first second" {
		t.Fatalf("snapshot=%+v", page)
	}
	if broadcaster.Cursor().Sequence != 2 {
		t.Fatal("disk blocked semantic cursor")
	}
}

func TestRawConversationRetriesWhenJournalAndCheckpointBothFail(t *testing.T) {
	path := filepath.Join(t.TempDir(), "messages.jsonl")
	failures := make(chan error, 32)
	store := newTestConversationStore(t, path, func(err error) {
		select {
		case failures <- err:
		default:
		}
	})
	store.observe(conversationEvent(stream.EventTextDelta, "A"))
	flushConversation(t, store)
	restore := blockConversationJournal(t, store)
	if err := os.WriteFile(path+".pending", []byte("block checkpoint directory"), 0600); err != nil {
		t.Fatal(err)
	}
	store.appendMessage(Message{Type: "assistant", RequestID: "run", Content: "AB"})
	waitConversationError(t, failures)
	store.persistence.disk.Lock()
	restore()
	if err := os.Remove(path + ".pending"); err != nil {
		t.Fatal(err)
	}
	store.appendMessage(Message{Type: "user", RequestID: "next", Content: "next input"})
	store.persistence.disk.Unlock()
	flushConversation(t, store)
	restored := newTestConversationStore(t, path, nil)
	if len(restored.messages) != 2 || restored.messages[0].Content != "AB" || restored.messages[0].Status != "" || restored.messages[1].Content != "next input" {
		t.Fatalf("pending final was lost: %+v", restored.messages)
	}
}

func TestRawConversationRecoversOrphanFinalsInTheirOriginalOrder(t *testing.T) {
	path := filepath.Join(t.TempDir(), "messages.jsonl")
	failures := make(chan error, 32)
	store := newConversationStore(path, func(err error) {
		select {
		case failures <- err:
		default:
		}
	})
	restore := blockConversationJournal(t, store)
	store.observe(conversationEvent(stream.EventTextDelta, "first draft"))
	second := conversationEvent(stream.EventTextDelta, "second draft")
	second.TurnID = "second"
	store.observe(second)
	ids := []string{store.messages[0].ID, store.messages[1].ID}
	store.appendMessage(Message{Type: "assistant", RequestID: "second", Content: "second final"})
	store.appendMessage(Message{Type: "assistant", RequestID: "run", Content: "first final"})
	waitConversationError(t, failures)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := store.persistence.close(ctx); err == nil {
		t.Fatal("failed initial journal writes were dropped")
	}
	restore()
	recovered := newTestConversationStore(t, path, nil)
	if len(recovered.messages) != 2 || recovered.messages[0].ID != ids[0] || recovered.messages[1].ID != ids[1] || recovered.messages[0].Content != "first final" || recovered.messages[1].Content != "second final" || recovered.messages[0].Status != "" {
		t.Fatalf("orphan recovery=%+v", recovered.messages)
	}
	again := newTestConversationStore(t, path, nil)
	if len(again.messages) != 2 || again.messages[0].Content != "first final" || again.messages[1].Content != "second final" {
		t.Fatal("orphan recovery was not repaired in journal order")
	}
}

func TestRawConversationRecoversCheckpointWhenTheInitialSessionAppendFails(t *testing.T) {
	path := filepath.Join(t.TempDir(), "messages.jsonl")
	if err := os.WriteFile(path, nil, 0400); err != nil {
		t.Fatal(err)
	}
	failures := make(chan error, 32)
	store := newConversationStore(path, func(err error) {
		select {
		case failures <- err:
		default:
		}
	})
	// The pinned test image runs this test as an unprivileged user. An empty
	// readable journal rejects both its session header and message appends, while
	// the parent still permits atomic fallback checkpoint writes.
	waitConversationError(t, failures)
	store.observe(conversationEvent(stream.EventTextDelta, "draft"))
	store.appendMessage(Message{Type: "assistant", RequestID: "run", Content: "complete answer"})
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := store.persistence.close(ctx); err == nil {
		t.Fatal("read-only journal accepted initial writes")
	}
	if err := os.Chmod(path, 0600); err != nil {
		t.Fatal(err)
	}
	recovered := newTestConversationStore(t, path, nil)
	if len(recovered.messages) != 1 || recovered.messages[0].Content != "complete answer" || recovered.messages[0].Status != "" {
		t.Fatalf("initial session failure lost checkpoint: %+v", recovered.messages)
	}
	again := newTestConversationStore(t, path, nil)
	if len(again.messages) != 1 || again.messages[0].ID != recovered.messages[0].ID || again.messages[0].Content != "complete answer" {
		t.Fatal("recovered session was not written back to journal")
	}
}

func TestRawConversationDoesNotGuessBetweenCheckpointSessionsWithoutAHeader(t *testing.T) {
	path := filepath.Join(t.TempDir(), "messages.jsonl")
	if err := os.Mkdir(path+".pending", 0700); err != nil {
		t.Fatal(err)
	}
	for _, session := range []string{"first-session", "other-session"} {
		record := conversationUpdate{SessionID: session, Revision: 1, FirstRevision: 1, Message: &ConversationMessage{ID: session, Revision: 1, Message: Message{Type: "assistant", Content: session}}}
		data, err := json.Marshal(record)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(path+".pending", session+".json"), data, 0600); err != nil {
			t.Fatal(err)
		}
	}
	var failures []error
	recovered := newTestConversationStore(t, path, func(err error) { failures = append(failures, err) })
	if len(failures) != 1 || len(recovered.messages) != 0 {
		t.Fatalf("ambiguous generation was guessed: %v %+v", failures, recovered.messages)
	}
}

func TestRawConversationShutdownBacksUpFinalQueuedDuringAnEarlierBackup(t *testing.T) {
	path := filepath.Join(t.TempDir(), "messages.jsonl")
	store := newConversationStore(path, nil)
	store.observe(conversationEvent(stream.EventTextDelta, "A"))
	flushConversation(t, store)
	restore := blockConversationJournal(t, store)
	entered, release := make(chan struct{}), make(chan struct{})
	blocked := false
	store.persistence.writeCheckpoint = func(record conversationUpdate) bool {
		if !blocked {
			blocked = true
			close(entered)
			<-release
		}
		return store.checkpoint(record)
	}
	store.appendMessage(Message{Type: "user", RequestID: "another", Content: "trigger failed append"})
	select {
	case <-entered:
	case <-time.After(3 * time.Second):
		t.Fatal("checkpoint write did not block")
	}
	store.appendMessage(Message{Type: "assistant", RequestID: "run", Content: "ABC"})
	closing := make(chan error, 1)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		closing <- store.persistence.close(ctx)
	}()
	deadline := time.Now().Add(time.Second)
	for {
		store.persistence.mu.Lock()
		stopping := store.persistence.stopping
		store.persistence.mu.Unlock()
		if stopping {
			break
		}
		if time.Now().After(deadline) {
			close(release)
			t.Fatal("shutdown did not start")
		}
		time.Sleep(time.Millisecond)
	}
	close(release)
	if err := <-closing; err == nil {
		t.Fatal("failed journal append was not reported")
	}
	restore()
	restored := newTestConversationStore(t, path, nil)
	if len(restored.messages) != 2 || restored.messages[0].Content != "ABC" || restored.messages[0].Status != "" {
		t.Fatalf("shutdown lost newly queued final: %+v", restored.messages)
	}
}
