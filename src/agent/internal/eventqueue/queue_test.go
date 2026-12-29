package eventqueue

import (
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"testing"
)

func TestQueueRecoversPendingAndDeduplicatesSettledEvents(t *testing.T) {
	path := filepath.Join(t.TempDir(), "events.json")
	open := func() *Queue {
		t.Helper()
		q, err := Open(path)
		if err != nil {
			t.Fatal(err)
		}
		return q
	}
	q := open()
	changed := q.Subscribe()
	normal := Event{ID: "a", Kind: "test", Version: 1, Payload: []byte(`{}`)}
	high := Event{ID: "b", Kind: "test", Version: 1, Priority: High, Payload: []byte(`{}`)}
	if err := q.Publish(normal, normal, high, high); err != nil {
		t.Fatal(err)
	}
	select {
	case <-changed:
	default:
		t.Fatal("publish did not notify subscriber")
	}
	q = open()
	pending := q.ListPending()
	if len(pending) != 2 || pending[0].ID != high.ID || pending[1].ID != normal.ID || pending[0].Sequence <= pending[1].Sequence {
		t.Fatalf("pending = %+v", pending)
	}
	if err := q.Ack(high.ID); err != nil {
		t.Fatal(err)
	}
	q = open()
	if err := q.Publish(high); err != nil {
		t.Fatal(err)
	}
	if pending := q.ListPending(); len(pending) != 1 || pending[0].ID != normal.ID {
		t.Fatalf("pending after ack and publish retry = %+v", pending)
	}
}

func TestLatestEventsShareOrderingButNotStorage(t *testing.T) {
	path := filepath.Join(t.TempDir(), "events.json")
	q, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	publish := func(key, id string) {
		t.Helper()
		changed := q.Subscribe()
		if err := q.PublishLatest(key, Event{ID: id, Kind: "update", Version: 1, Payload: []byte(`{}`)}); err != nil {
			t.Fatal(err)
		}
		select {
		case <-changed:
		default:
			t.Fatal("transient publish did not wake subscriber")
		}
	}
	publish("a", "first")
	publish("b", "other")
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("transient publish touched queue storage: %v", err)
	}
	if err := q.Publish(Event{ID: "result", Kind: "result", Version: 1, Payload: []byte(`{}`)}); err != nil {
		t.Fatal(err)
	}
	publish("a", "replacement")
	if err := q.Ack("first"); err != nil {
		t.Fatal(err)
	}
	if got := q.ListPending(); len(got) != 3 || got[0].ID != "other" || got[1].ID != "result" || got[2].ID != "replacement" {
		t.Fatalf("out of order or stale ack retired the replacement: %+v", got)
	}
	reopened, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if got := reopened.ListPending(); len(got) != 1 || got[0].ID != "result" {
		t.Fatalf("recovered events = %+v", got)
	}
	q.syncDirectory = func(*os.File) error { return errors.New("unexpected disk write") }
	if err := q.Ack("other"); err != nil {
		t.Fatal(err)
	}
	if err := q.Withdraw("replacement"); err != nil {
		t.Fatal(err)
	}
	if got := q.ListPending(); len(got) != 1 || got[0].ID != "result" {
		t.Fatalf("pending after settlement = %+v", got)
	}
}

func TestQueueRetainsMostRecentSettlementsAcrossReopen(t *testing.T) {
	path := filepath.Join(t.TempDir(), "events.json")
	q, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	makeEvent := func(i int) Event {
		return Event{ID: strconv.Itoa(i), Kind: "test", Version: 1, Payload: []byte(`{}`)}
	}
	// Settle in reverse publish order so eviction depends on settlement order.
	for i := 0; i < 101; i++ {
		if err := q.Publish(makeEvent(i)); err != nil {
			t.Fatal(err)
		}
	}
	for i := 100; i >= 0; i-- {
		if err := q.Ack(makeEvent(i).ID); err != nil {
			t.Fatal(err)
		}
	}
	q, err = Open(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, i := range []int{0, 99, 100} {
		if err := q.Publish(makeEvent(i)); err != nil {
			t.Fatal(err)
		}
	}
	if pending := q.ListPending(); len(pending) != 1 || pending[0].ID != "100" {
		t.Fatalf("retained deduplication window gives pending %+v", pending)
	}
}

func TestQueueDirectorySyncFailurePreventsOverwriteFromOldSnapshot(t *testing.T) {
	path := filepath.Join(t.TempDir(), "events.json")
	q, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	a := Event{ID: "first", Kind: "test", Version: 1, Payload: []byte(`{}`)}
	b := Event{ID: "second", Kind: "test", Version: 1, Payload: []byte(`{}`)}
	fault := errors.New("injected directory sync failure")
	q.syncDirectory = func(*os.File) error { return fault }
	signal := q.Subscribe()
	if err := q.PublishWithCheckpoint(a, "producer", []byte(`true`)); !errors.Is(err, fault) {
		t.Fatalf("publish returned %v", err)
	}
	select {
	case <-signal:
		t.Fatal("failed commit signaled success")
	default:
	}
	q.syncDirectory = (*os.File).Sync
	if err := q.Publish(b); !errors.Is(err, fault) {
		t.Fatalf("write from stale snapshot returned %v", err)
	}
	q, err = Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := q.Publish(b); err != nil {
		t.Fatal(err)
	}
	if pending := q.ListPending(); len(pending) != 2 || pending[0].ID != a.ID || pending[1].ID != b.ID || string(q.Checkpoints()["producer"]) != "true" {
		t.Fatalf("reopen did not preserve installed transaction: %+v", pending)
	}
}

func TestQueueWithdrawBatchUsesOneCommit(t *testing.T) {
	path := filepath.Join(t.TempDir(), "events.json")
	q, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	a := Event{ID: "first", Kind: "test", Version: 1, Payload: []byte(`{}`)}
	b := a
	b.ID = "second"
	if err := q.Publish(a, b); err != nil {
		t.Fatal(err)
	}
	commits := 0
	q.syncDirectory = func(dir *os.File) error { commits++; return dir.Sync() }
	if err := q.Withdraw(a.ID, b.ID); err != nil {
		t.Fatal(err)
	}
	q, err = Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if commits != 1 || len(q.ListPending()) != 0 {
		t.Fatalf("commits=%d pending=%v", commits, q.ListPending())
	}
}

func TestWithdrawalSyncFailurePreservesHandoffOnReopen(t *testing.T) {
	path := filepath.Join(t.TempDir(), "events.json")
	q, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	wait := Event{ID: "wait", Kind: "test", Version: 1, Payload: []byte(`{}`)}
	if err := q.Publish(wait); err != nil {
		t.Fatal(err)
	}
	fault := errors.New("sync failed")
	q.syncDirectory = func(*os.File) error { return fault }
	if err := q.WithdrawWithCheckpoint("handoff", []byte(`"answer"`), wait.ID); !errors.Is(err, fault) {
		t.Fatal(err)
	}
	q.syncDirectory = (*os.File).Sync
	if err := q.Withdraw(wait.ID); !errors.Is(err, fault) {
		t.Fatalf("stale owner returned %v", err)
	}
	reopened, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(reopened.ListPending()) != 0 || string(reopened.Checkpoints()["handoff"]) != `"answer"` {
		t.Fatal("withdrawal and handoff did not survive together")
	}
}

func TestClaimWaitsForDirectorySyncBeforeDispatch(t *testing.T) {
	path := filepath.Join(t.TempDir(), "events.json")
	q, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := q.SaveCheckpoint("handoff", []byte(`"answer"`)); err != nil {
		t.Fatal(err)
	}
	stale := q.snapshotOwner
	signal := q.Subscribe()
	fault := errors.New("claim directory sync failed")
	q.syncDirectory = func(*os.File) error { return fault }
	for range 2 {
		if claimed, err := q.ClaimCheckpoint("handoff"); claimed || !errors.Is(err, fault) {
			t.Fatalf("unconfirmed claim: %t, %v", claimed, err)
		}
	}
	if err := q.SaveCheckpoint("another", []byte(`true`)); err == nil {
		t.Fatal("allowed another rename before confirming the claim")
	}
	if !errors.Is(stale.writeErr, fault) {
		t.Fatal("old owner was not frozen")
	}
	select {
	case <-signal:
	default:
		t.Fatal("claim did not wake subscribers")
	}
	q.syncDirectory = (*os.File).Sync
	if claimed, err := q.ClaimCheckpoint("handoff"); !claimed || err != nil {
		t.Fatalf("retry: %t, %v", claimed, err)
	}
	if claimed, err := q.ClaimCheckpoint("handoff"); claimed || err != nil {
		t.Fatalf("duplicate claim: %t, %v", claimed, err)
	}
	result := Event{ID: "finished", Kind: "task.finished", Version: 1, Payload: []byte(`{}`)}
	if err := q.Publish(result); err != nil {
		t.Fatal(err)
	}
	reopened, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if pending := reopened.ListPending(); len(pending) != 1 || pending[0].ID != result.ID || reopened.Checkpoints()["handoff"] != nil {
		t.Fatalf("unexpected recovered state: %+v", pending)
	}
}

func TestUnconfirmedClaimSurvivesRestart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "events.json")
	open := func() *Queue {
		t.Helper()
		q, err := Open(path)
		if err != nil {
			t.Fatal(err)
		}
		return q
	}
	q := open()
	if err := q.SaveCheckpoint("handoff", []byte(`"answer"`)); err != nil {
		t.Fatal(err)
	}
	fault := errors.New("sync failed")
	q.syncDirectory = func(*os.File) error { return fault }
	for range 2 {
		if claimed, err := q.ClaimCheckpoint("handoff"); claimed || !errors.Is(err, fault) {
			t.Fatalf("unconfirmed claim: %t, %v", claimed, err)
		}
		if string(open().Checkpoints()["handoff"]) != `"answer"` {
			t.Fatal("restart lost an answer that never ran")
		}
	}
	// The record can be claimed once by the restarted owner.
	q = open()
	if claimed, err := q.ClaimCheckpoint("handoff"); !claimed || err != nil {
		t.Fatalf("claim after restart: %t, %v", claimed, err)
	}
	if open().Checkpoints()["handoff"] != nil {
		t.Fatal("confirmed claim left a second dispatch behind")
	}
}

func TestRetiredCheckpointStaysRemovedWithoutSync(t *testing.T) {
	for _, claimFirst := range []bool{false, true} {
		path := filepath.Join(t.TempDir(), "events.json")
		q, err := Open(path)
		if err != nil {
			t.Fatal(err)
		}
		if err := q.SaveCheckpoint("handoff", []byte(`"answer"`)); err != nil {
			t.Fatal(err)
		}
		fault := errors.New("sync failed")
		q.syncDirectory = func(*os.File) error { return fault }
		if claimFirst {
			if _, err := q.ClaimCheckpoint("handoff"); !errors.Is(err, fault) {
				t.Fatal(err)
			}
		}
		for range 2 {
			if err := q.RetireCheckpoint("handoff"); !errors.Is(err, fault) {
				t.Fatalf("claimed=%t: unconfirmed retirement returned %v", claimFirst, err)
			}
			reopened, err := Open(path)
			if err != nil {
				t.Fatal(err)
			}
			if reopened.Checkpoints()["handoff"] != nil {
				t.Fatalf("claimed=%t: restart recovered cancelled work", claimFirst)
			}
		}
		q.syncDirectory = (*os.File).Sync
		if err := q.RetireCheckpoint("handoff"); err != nil {
			t.Fatal(err)
		}
		if err := q.Publish(Event{ID: "finished", Kind: "test", Version: 1, Payload: []byte(`{}`)}); err != nil {
			t.Fatal(err)
		}
	}
}
