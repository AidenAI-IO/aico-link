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
	for _, event := range []Event{normal, high, high} {
		if err := q.Publish(event); err != nil {
			t.Fatal(err)
		}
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
