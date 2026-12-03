package eventqueue

import (
	"path/filepath"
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
