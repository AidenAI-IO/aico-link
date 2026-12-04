package useragent

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"
)

type DeliveryClass string

const (
	AgentNotice DeliveryClass = "AGENT_NOTICE"
	UserNotice  DeliveryClass = "USER_NOTICE"
	UserConfirm DeliveryClass = "USER_CONFIRM"
)

type DomainEvent[P any] struct {
	ID                string        `json:"event_id"`
	OccurredAt        time.Time     `json:"occurred_at"`
	Source            string        `json:"source"`
	Type              string        `json:"type"`
	Class             DeliveryClass `json:"delivery_class"`
	Payload           P             `json:"payload"`
	ContextCommitted  bool          `json:"context_committed"`
	Delivered         bool          `json:"delivered"`
	Resolved          bool          `json:"resolved"`
	ConfirmationToken string        `json:"confirmation_token,omitempty"`
	GoalRevision      uint64        `json:"goal_revision,omitempty"`
}

type Inbox[P any] struct {
	mu            sync.Mutex
	path          string
	events        map[string]DomainEvent[P]
	unsynced      bool
	syncDirectory func(string) error
}

func OpenInbox[P any](path string) (*Inbox[P], error) {
	i := &Inbox[P]{path: path, events: make(map[string]DomainEvent[P])}
	data, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return i, nil
	}
	if err != nil {
		return nil, err
	}
	var state struct {
		Version int                       `json:"version"`
		Events  map[string]DomainEvent[P] `json:"events"`
	}
	if err := json.Unmarshal(data, &state); err != nil {
		return nil, err
	}
	if state.Version != 1 {
		return nil, errors.New("unsupported User Agent inbox version")
	}
	if state.Events != nil {
		i.events = state.Events
	}
	return i, nil
}

func (i *Inbox[P]) persist(candidate map[string]DomainEvent[P]) error {
	data, err := json.Marshal(struct {
		Version int                       `json:"version"`
		Events  map[string]DomainEvent[P] `json:"events"`
	}{1, candidate})
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(i.path), 0700); err != nil {
		return err
	}
	f, err := os.CreateTemp(filepath.Dir(i.path), ".inbox-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if err = f.Chmod(0600); err == nil {
		_, err = f.Write(data)
	}
	if err == nil {
		err = f.Sync()
	}
	closeErr := f.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}
	if err = os.Rename(f.Name(), i.path); err != nil {
		return err
	}
	i.events = candidate
	i.unsynced = true
	return i.syncParent()
}

func (i *Inbox[P]) syncParent() error {
	if !i.unsynced {
		return nil
	}
	var err error
	if i.syncDirectory != nil {
		err = i.syncDirectory(filepath.Dir(i.path))
	} else {
		var dir *os.File
		dir, err = os.Open(filepath.Dir(i.path))
		if err == nil {
			err = dir.Sync()
			closeErr := dir.Close()
			if err == nil {
				err = closeErr
			}
		}
	}
	if err != nil {
		return fmt.Errorf("sync inbox directory after replacement: %w", err)
	}
	i.unsynced = false
	return nil
}

// Sync retries a post-rename directory failure even when a transition has
// already removed the last pending event from the installed snapshot.
func (i *Inbox[P]) Sync() error {
	i.mu.Lock()
	defer i.mu.Unlock()
	return i.syncParent()
}

func (i *Inbox[P]) update(id string, mutate func(*DomainEvent[P]) error) error {
	i.mu.Lock()
	defer i.mu.Unlock()
	event, ok := i.events[id]
	if !ok {
		return errors.New("unknown User Agent event")
	}
	if err := mutate(&event); err != nil {
		return err
	}
	candidate := make(map[string]DomainEvent[P], len(i.events))
	for key, value := range i.events {
		candidate[key] = value
	}
	candidate[id] = event
	return i.persist(candidate)
}

func (i *Inbox[P]) Publish(event DomainEvent[P]) error {
	return i.Replace(event, nil)
}

// Replace saves the new obligation and retires superseded facts in one atomic
// write. Failures before rename leave the previous events intact. A directory
// sync failure retains the installed snapshot and is retried on republication.
func (i *Inbox[P]) Replace(event DomainEvent[P], supersedes func(DomainEvent[P]) bool) error {
	if event.ID == "" || event.Source == "" || event.Type == "" || event.OccurredAt.IsZero() {
		return errors.New("incomplete User Agent event")
	}
	if event.Class != AgentNotice && event.Class != UserNotice && event.Class != UserConfirm {
		return errors.New("invalid event delivery class")
	}
	if event.Class == UserConfirm && event.ConfirmationToken == "" {
		return errors.New("confirmation token is required")
	}
	i.mu.Lock()
	defer i.mu.Unlock()
	if existing, ok := i.events[event.ID]; ok {
		oldPayload, oldErr := json.Marshal(existing.Payload)
		newPayload, newErr := json.Marshal(event.Payload)
		if oldErr != nil || newErr != nil || !bytes.Equal(oldPayload, newPayload) || existing.Class != event.Class {
			return errors.New("conflicting User Agent event ID")
		}
		return i.syncParent()
	}
	candidate := make(map[string]DomainEvent[P], len(i.events)+1)
	for key, value := range i.events {
		if supersedes != nil && supersedes(value) {
			value.Resolved = true
		}
		candidate[key] = value
	}
	candidate[event.ID] = event
	// Keep unresolved obligations, with a bounded tail of completed receipts.
	// Refuse new admission if unresolved work alone reaches the hard bound.
	for len(candidate) > 256 {
		oldest := ""
		for id, item := range candidate {
			if !item.Delivered && !item.Resolved {
				continue
			}
			if oldest == "" || item.OccurredAt.Before(candidate[oldest].OccurredAt) {
				oldest = id
			}
		}
		if oldest == "" {
			return errors.New("User Agent inbox is full")
		}
		delete(candidate, oldest)
	}
	return i.persist(candidate)
}

func (i *Inbox[P]) CommitContext(id string) error {
	return i.update(id, func(e *DomainEvent[P]) error {
		e.ContextCommitted = true
		if e.Class == AgentNotice {
			e.Delivered = true
		}
		return nil
	})
}

// A response finishing generation is insufficient proof of audio delivery.
func (i *Inbox[P]) Complete(id string, audio, drained bool) error {
	return i.update(id, func(e *DomainEvent[P]) error {
		if !e.ContextCommitted {
			return errors.New("event is not committed to context")
		}
		if e.Class == UserConfirm {
			return nil
		}
		if audio && !drained {
			return errors.New("event audio has not drained")
		}
		e.Delivered = true
		return nil
	})
}

func (i *Inbox[P]) Resolve(id, token string) error {
	return i.update(id, func(e *DomainEvent[P]) error {
		if e.Class != UserConfirm || token == "" || token != e.ConfirmationToken || e.Resolved {
			return errors.New("stale confirmation response")
		}
		e.Resolved = true
		e.Delivered = true
		return nil
	})
}

func (i *Inbox[P]) Dismiss(id string) error {
	return i.update(id, func(e *DomainEvent[P]) error { e.Resolved = true; return nil })
}

func (i *Inbox[P]) Pending() []DomainEvent[P] {
	i.mu.Lock()
	defer i.mu.Unlock()
	var events []DomainEvent[P]
	for _, event := range i.events {
		if !event.Delivered && !event.Resolved {
			events = append(events, event)
		}
	}
	return events
}

// ResetContext invalidates receipts for history that was explicitly cleared;
// it preserves unresolved external facts for the new conversation projection.
func (i *Inbox[P]) ResetContext() error {
	i.mu.Lock()
	defer i.mu.Unlock()
	candidate := make(map[string]DomainEvent[P], len(i.events))
	for id, event := range i.events {
		if !event.Delivered && !event.Resolved {
			event.ContextCommitted = false
		}
		candidate[id] = event
	}
	return i.persist(candidate)
}
