// Package eventqueue stores events until the foreground settles them.
package eventqueue

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"time"
)

type Priority uint8

const (
	Normal Priority = iota
	High
)

type Event struct {
	ID         string          `json:"id"`
	Kind       string          `json:"kind"`
	Version    uint16          `json:"version"`
	OccurredAt time.Time       `json:"occurred_at"`
	Priority   Priority        `json:"priority"`
	Payload    json.RawMessage `json:"payload"`
}

type Pending struct {
	Sequence uint64 `json:"sequence"`
	Event
}

const settledLimit = 100

type state struct {
	Sequence uint64    `json:"sequence"`
	Pending  []Pending `json:"pending"`
	// Settled lists IDs from least to most recently settled.
	Settled     []string                   `json:"settled"`
	Checkpoints map[string]json.RawMessage `json:"checkpoints,omitempty"`
}

// Queue has one process owner. Subscribers observe changes and the foreground
// owns delivery scheduling. An empty path creates a volatile queue for tests.
type Queue struct {
	mu sync.Mutex
	*snapshotOwner
	project       func(Event)
	latest        map[string]Pending // Replaceable events never enter the durable snapshot.
	changed       chan struct{}
	syncDirectory func(*os.File) error
	pendingClaim  string // Installed removal awaiting directory sync.
}

// Keep the queue handle stable for subscribers and producers when replacing
// a frozen snapshot owner. Access is serialized by Queue.mu.
type snapshotOwner struct {
	path     string
	state    state
	writeErr error
}

func Open(path string) (*Queue, error) {
	q := &Queue{snapshotOwner: &snapshotOwner{path: path}, changed: make(chan struct{}), syncDirectory: (*os.File).Sync}
	if path == "" {
		return q, nil
	}
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return q, nil
	}
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(data, &q.state); err != nil {
		return nil, fmt.Errorf("decode event queue: %w", err)
	}
	return q, nil
}

// SetProjector replays pending events and observes subsequent publications
// under the same lock, before foreground delivery can settle them. The
// projector must not call back into the queue or its producers.
func (q *Queue) SetProjector(project func(Event)) {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.project = project
	for _, pending := range q.state.Pending {
		q.projectLocked(pending.Event)
	}
	for _, pending := range q.latest {
		q.projectLocked(pending.Event)
	}
}

func (q *Queue) projectLocked(event Event) {
	if q.project != nil {
		event.Payload = slices.Clone(event.Payload)
		q.project(event)
	}
}

// PublishLocal projects a transient event without waking foreground consumers,
// creating a pending delivery or requiring an acknowledgement.
func (q *Queue) PublishLocal(event Event) error {
	if !event.valid() {
		return errors.New("invalid local event")
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	q.projectLocked(event)
	return nil
}

// Subscribe returns the current change signal. Take a new signal before each
// ListPending call. All waiters on a signal are notified after a commit.
func (q *Queue) Subscribe() <-chan struct{} {
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.changed
}

func (q *Queue) ListPending() []Pending {
	q.mu.Lock()
	defer q.mu.Unlock()
	out := slices.Clone(q.state.Pending)
	for _, pending := range q.latest {
		out = append(out, pending)
	}
	for i := range out {
		out[i].Payload = slices.Clone(out[i].Payload)
	}
	slices.SortFunc(out, func(a, b Pending) int {
		if order := cmp.Compare(b.Priority, a.Priority); order != 0 {
			return order
		}
		return cmp.Compare(a.Sequence, b.Sequence)
	})
	return out
}

func (e Event) valid() bool {
	return e.ID != "" && e.Kind != "" && e.Version != 0 && e.Priority <= High && json.Valid(e.Payload)
}

// PublishLatest replaces the in-memory event for key. Each update needs a
// fresh ID so a late Ack of its predecessor cannot settle the replacement.
// Unlike durable events, these IDs are not retained after settlement.
func (q *Queue) PublishLatest(key string, event Event) error {
	if key == "" || !event.valid() {
		return errors.New("invalid replaceable event")
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.known(event.ID) {
		return nil
	}
	if q.latest == nil {
		q.latest = make(map[string]Pending)
	}
	q.state.Sequence++
	event.Payload = slices.Clone(event.Payload)
	q.latest[key] = Pending{Sequence: q.state.Sequence, Event: event}
	q.projectLocked(event)
	q.notify()
	return nil
}

// Publish commits related events together, so no reader or restart sees only
// some of them. Events already known are skipped.
func (q *Queue) Publish(events ...Event) error {
	return q.publish(events, "", nil)
}

// PublishWithCheckpoint commits a producer checkpoint in the same transaction.
func (q *Queue) PublishWithCheckpoint(event Event, key string, value json.RawMessage) error {
	return q.publish([]Event{event}, key, value)
}

func (q *Queue) publish(events []Event, key string, value json.RawMessage) error {
	for _, event := range events {
		if !event.valid() {
			return errors.New("invalid event")
		}
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.writeErr != nil {
		return q.writeErr
	}
	next := q.state
	next.Pending = slices.Clone(next.Pending)
	added := make(map[string]bool, len(events))
	for _, event := range events {
		if added[event.ID] || q.known(event.ID) {
			continue
		}
		added[event.ID] = true
		next.Sequence++
		event.Payload = slices.Clone(event.Payload)
		next.Pending = append(next.Pending, Pending{Sequence: next.Sequence, Event: event})
	}
	if len(added) == 0 {
		return nil
	}
	if key != "" {
		next.setCheckpoint(key, value)
	}
	newEvents := next.Pending[len(q.state.Pending):]
	if err := q.commit(next); err != nil {
		return err
	}
	for _, pending := range newEvents {
		q.projectLocked(pending.Event)
	}
	return nil
}

func (q *Queue) Ack(id string) error { return q.Withdraw(id) }

// Withdraw retires obsolete events in one commit without reporting delivery.
func (q *Queue) Withdraw(ids ...string) error { return q.WithdrawWithCheckpoint("", nil, ids...) }

// WithdrawWithCheckpoint records the replacement work in the same snapshot as the withdrawal.
func (q *Queue) WithdrawWithCheckpoint(key string, value json.RawMessage, ids ...string) error {
	q.mu.Lock()
	defer q.mu.Unlock()
	if key != "" && (q.pendingClaim == key || q.state.Checkpoints[key] != nil) {
		return errors.New("checkpoint already pending")
	}
	next := q.state
	var latest []string
	for _, id := range ids {
		if key := q.latestKey(id); key != "" {
			latest = append(latest, key)
			continue
		}
		if q.writeErr != nil {
			return q.writeErr
		}
		i := slices.IndexFunc(next.Pending, func(e Pending) bool { return e.ID == id })
		if i < 0 {
			continue
		}
		if len(next.Pending) == len(q.state.Pending) {
			next.Pending = slices.Clone(next.Pending)
			next.Settled = slices.Clone(next.Settled)
		}
		next.Pending = slices.Delete(next.Pending, i, i+1)
		next.Settled = append(next.Settled, id)
	}
	if len(next.Pending) != len(q.state.Pending) {
		if key != "" {
			next.setCheckpoint(key, value)
		}
		next.Settled = next.Settled[max(0, len(next.Settled)-settledLimit):]
		if err := q.commit(next); err != nil {
			return err
		}
	}
	for _, key := range latest {
		delete(q.latest, key)
	}
	if len(latest) > 0 {
		q.notify()
	}
	return nil
}

// Checkpoints returns producer state independently of event acknowledgement.
func (q *Queue) Checkpoints() map[string]json.RawMessage {
	q.mu.Lock()
	defer q.mu.Unlock()
	out := make(map[string]json.RawMessage, len(q.state.Checkpoints))
	for key, value := range q.state.Checkpoints {
		out[key] = slices.Clone(value)
	}
	return out
}

// ClaimCheckpoint removes a handoff before starting its work. Never dispatch
// a claim unless the queue can accept the eventual result.
func (q *Queue) ClaimCheckpoint(key string) (bool, error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.writeErr != nil {
		return false, q.writeErr
	}
	if key != "" && q.pendingClaim == key {
		// The removal is visible but not yet crash-safe. Retry only the sync;
		// never replay a write from the frozen owner.
		dir, err := os.Open(filepath.Dir(q.path))
		if err != nil {
			return false, err
		}
		defer dir.Close()
		if err := q.syncDirectory(dir); err != nil {
			return false, err
		}
		q.pendingClaim = ""
		return true, nil
	}
	if _, ok := q.state.Checkpoints[key]; !ok {
		return false, nil
	}
	next := q.state
	next.setCheckpoint(key, nil)
	if err := q.commit(next); err != nil {
		if q.writeErr == nil {
			return false, err
		}
		// Rename installed the claim and removed the only recovery record.
		// Under the single-writer lock, next is exactly the installed snapshot.
		// Adopt it with a fresh owner rather than risk losing the claim to a
		// second I/O failure reading it back. The stale owner stays frozen.
		q.snapshotOwner = &snapshotOwner{path: q.path, state: next}
		q.pendingClaim = key
		q.notify()
		return false, err
	}
	return true, nil
}

func (q *Queue) SaveCheckpoint(key string, value json.RawMessage) error {
	q.mu.Lock()
	defer q.mu.Unlock()
	next := q.state
	next.setCheckpoint(key, value)
	return q.commit(next)
}

func (s *state) setCheckpoint(key string, value json.RawMessage) {
	s.Checkpoints = maps.Clone(s.Checkpoints)
	if value == nil {
		delete(s.Checkpoints, key)
		return
	}
	if s.Checkpoints == nil {
		s.Checkpoints = make(map[string]json.RawMessage)
	}
	s.Checkpoints[key] = slices.Clone(value)
}

func (q *Queue) index(id string) int {
	return slices.IndexFunc(q.state.Pending, func(e Pending) bool { return e.ID == id })
}

func (q *Queue) latestKey(id string) string {
	for key, pending := range q.latest {
		if pending.ID == id {
			return key
		}
	}
	return ""
}

func (q *Queue) known(id string) bool {
	return q.latestKey(id) != "" || slices.Contains(q.state.Settled, id) || q.index(id) >= 0
}

// ResetFile clears a queue after its owner has stopped. A corrupt snapshot
// can also be reset because its contents are not needed.
func ResetFile(path string) error {
	_, err := writeState(path, state{}, (*os.File).Sync)
	return err
}

func (q *Queue) commit(next state) error {
	if q.writeErr != nil {
		return q.writeErr
	}
	// A second rename under the same sync fault would freeze the fresh
	// owner and prevent the pending claim from ever completing.
	if q.pendingClaim != "" {
		return errors.New("event queue claim awaiting directory sync")
	}
	if q.path != "" {
		installed, err := writeState(q.path, next, q.syncDirectory)
		if err != nil {
			if installed {
				// The installed snapshot may survive a crash even though the
				// caller did not get a durable success. Freeze this owner so
				// it cannot overwrite that snapshot from stale memory.
				q.writeErr = fmt.Errorf("event queue directory sync failed after rename, reopen required: %w", err)
				return q.writeErr
			}
			return err
		}
	}
	q.state = next
	q.notify()
	return nil
}

func (q *Queue) notify() {
	close(q.changed)
	q.changed = make(chan struct{})
}

// writeState reports whether the new snapshot replaced the previous file.
func writeState(path string, next state, syncDirectory func(*os.File) error) (installed bool, err error) {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return false, err
	}
	dirFile, err := os.Open(dir)
	if err != nil {
		return false, err
	}
	defer dirFile.Close()
	f, err := os.CreateTemp(dir, ".eventqueue-*")
	if err != nil {
		return false, err
	}
	defer os.Remove(f.Name())
	err = json.NewEncoder(f).Encode(next)
	if err == nil {
		err = f.Sync()
	}
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return false, err
	}
	if err := os.Rename(f.Name(), path); err != nil {
		return false, err
	}
	return true, syncDirectory(dirFile)
}
