// Package eventqueue stores events until the foreground settles them.
package eventqueue

import (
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

// settledIDs stores IDs from least to most recently settled.
type settledIDs []string

func (ids *settledIDs) UnmarshalJSON(data []byte) error {
	var ordered []string
	if err := json.Unmarshal(data, &ordered); err != nil {
		// Earlier snapshots stored a map without timestamps. Preserve as many
		// IDs as possible in a deterministic order when migrating that format.
		var legacy map[string]bool
		if legacyErr := json.Unmarshal(data, &legacy); legacyErr != nil {
			return err
		}
		for id, settled := range legacy {
			if settled {
				ordered = append(ordered, id)
			}
		}
		slices.Sort(ordered)
	}
	*ids = slices.Clone(ordered[max(0, len(ordered)-settledLimit):])
	return nil
}

type state struct {
	Sequence    uint64                     `json:"sequence"`
	Pending     []Pending                  `json:"pending"`
	Settled     settledIDs                 `json:"settled"`
	Checkpoints map[string]json.RawMessage `json:"checkpoints,omitempty"`
}

// Queue has one process owner. Subscribers observe changes and the foreground
// owns delivery scheduling. An empty path creates a volatile queue for tests.
type Queue struct {
	mu            sync.Mutex
	path          string
	state         state
	changed       chan struct{}
	syncDirectory func(*os.File) error
	writeErr      error
}

func Open(path string) (*Queue, error) {
	q := &Queue{path: path, changed: make(chan struct{}), syncDirectory: (*os.File).Sync}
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
	for i := range out {
		out[i].Payload = slices.Clone(out[i].Payload)
	}
	slices.SortStableFunc(out, func(a, b Pending) int { return int(b.Priority) - int(a.Priority) })
	return out
}

func (q *Queue) Publish(event Event) error {
	return q.PublishWithCheckpoint(event, "", nil)
}

// PublishWithCheckpoint commits a producer checkpoint in the same transaction.
func (q *Queue) PublishWithCheckpoint(event Event, key string, value json.RawMessage) error {
	if event.ID == "" || event.Kind == "" || event.Version == 0 || event.Priority > High || !json.Valid(event.Payload) {
		return errors.New("invalid event")
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.writeErr != nil {
		return q.writeErr
	}
	if slices.Contains(q.state.Settled, event.ID) || q.index(event.ID) >= 0 {
		return nil
	}
	next := q.state
	next.Sequence++
	event.Payload = slices.Clone(event.Payload)
	next.Pending = append(slices.Clone(next.Pending), Pending{Sequence: next.Sequence, Event: event})
	if key != "" {
		next.setCheckpoint(key, value)
	}
	return q.commit(next)
}

func (q *Queue) Ack(id string) error { return q.settle(id) }

// Withdraw retires an obsolete event without reporting it as delivered.
func (q *Queue) Withdraw(id string) error { return q.settle(id) }

func (q *Queue) settle(id string) error {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.writeErr != nil {
		return q.writeErr
	}
	i := q.index(id)
	if i < 0 {
		return nil
	}
	next := q.state
	next.Pending = slices.Delete(slices.Clone(next.Pending), i, i+1)
	start := max(0, len(next.Settled)-(settledLimit-1))
	next.Settled = append(slices.Clone(next.Settled[start:]), id)
	return q.commit(next)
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
	close(q.changed)
	q.changed = make(chan struct{})
	return nil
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
