package agent

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"sync"
	"time"
)

// companionFactsRecord is the saved form of CompanionFacts, so the connected
// apps and phone time zone are known after an Agent restart before the App
// reports again.
type companionFactsRecord struct {
	PhoneID       string   `json:"phone_id,omitempty"`
	Known         bool     `json:"known"`
	ConnectedApps []string `json:"connected_apps,omitempty"`
	TimeZone      string   `json:"time_zone,omitempty"`
}

// companionFactsRetryDelay is how long a failed write waits before it is
// tried again.
const companionFactsRetryDelay = 5 * time.Second

// companionFactsFile writes the latest facts outside the bridge lock. Each
// change gets a generation; an older generation never overwrites a newer one.
// A failed write is kept and retried until it succeeds or a newer change
// replaces it, so a failed clear does not leave earlier facts on disk.
type companionFactsFile struct {
	path    string
	mu      sync.Mutex
	written *sync.Cond
	// attempted is the newest generation written or tried; queued is the
	// newest generation handed out.
	attempted  uint64
	queued     uint64
	failed     *companionFactsChange
	retrying   bool
	retryDelay time.Duration
	logger     *Logger
}

// companionFactsChange is one generation's content; a nil record removes
// the file.
type companionFactsChange struct {
	generation uint64
	record     *companionFactsRecord
}

// UseCompanionFactsFile restores the facts saved at path and saves every
// later change there. An error means the saved facts could not be restored;
// later changes are still saved and replace the file.
func (pb *PhoneBridge) UseCompanionFactsFile(path string) error {
	if pb == nil || path == "" {
		return nil
	}
	store := &companionFactsFile{path: path, logger: pb.logger, retryDelay: companionFactsRetryDelay}
	store.written = sync.NewCond(&store.mu)
	record, err := readCompanionFacts(path)
	pb.mu.Lock()
	defer pb.mu.Unlock()
	pb.companionStore = store
	if record.Known && !pb.companionFacts.Known {
		pb.companionFacts = CompanionFacts{Known: true, ConnectedApps: record.ConnectedApps, TimeZone: record.TimeZone}
		pb.companionFactsPhone = record.PhoneID
	}
	return err
}

// readCompanionFacts returns an empty record when nothing was saved.
func readCompanionFacts(path string) (companionFactsRecord, error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return companionFactsRecord{}, nil
	}
	if err != nil {
		return companionFactsRecord{}, err
	}
	var record companionFactsRecord
	if err := json.Unmarshal(data, &record); err != nil {
		return companionFactsRecord{}, fmt.Errorf("decode companion facts: %w", err)
	}
	return record, nil
}

// setCompanionFactsLocked replaces the facts and saves them. Callers hold pb.mu.
func (pb *PhoneBridge) setCompanionFactsLocked(facts CompanionFacts, phoneID string) {
	pb.companionFacts = facts
	pb.companionFactsPhone = phoneID
	store := pb.companionStore
	if store == nil {
		return
	}
	record := companionFactsRecord{PhoneID: phoneID, Known: facts.Known, ConnectedApps: append([]string(nil), facts.ConnectedApps...), TimeZone: facts.TimeZone}
	store.mu.Lock()
	store.queued++
	generation := store.queued
	store.mu.Unlock()
	go func() { _ = store.apply(companionFactsChange{generation: generation, record: &record}) }()
}

// apply writes a change unless a newer one was already applied. A failure
// keeps the change for a retry.
func (s *companionFactsFile) apply(change companionFactsChange) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.applyLocked(change)
}

func (s *companionFactsFile) applyLocked(change companionFactsChange) error {
	defer s.written.Broadcast()
	if change.generation <= s.attempted {
		return nil
	}
	s.attempted = change.generation
	err := s.writeLocked(change)
	if err == nil {
		s.failed = nil
		return nil
	}
	s.failed = &change
	if s.logger != nil {
		s.logger.Warn("phone-bridge: save companion facts (will retry): %v", err)
	}
	s.scheduleRetryLocked()
	return err
}

func (s *companionFactsFile) writeLocked(change companionFactsChange) error {
	if change.record == nil {
		if err := os.Remove(s.path); err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("remove companion facts: %w", err)
		}
		return nil
	}
	data, err := json.Marshal(change.record)
	if err != nil {
		return err
	}
	return writeFileAtomic(s.path, data, 0o600)
}

func (s *companionFactsFile) scheduleRetryLocked() {
	if s.retrying {
		return
	}
	s.retrying = true
	time.AfterFunc(s.retryDelay, s.retry)
}

// retry writes the failed change again, unless a newer change has replaced it.
func (s *companionFactsFile) retry() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.retrying = false
	if s.failed == nil || s.failed.generation != s.attempted {
		return
	}
	if err := s.writeLocked(*s.failed); err != nil {
		if s.logger != nil {
			s.logger.Warn("phone-bridge: save companion facts (will retry): %v", err)
		}
		s.scheduleRetryLocked()
		return
	}
	s.failed = nil
}

// ResetCompanionFacts drops the reported facts and removes dir, the
// directory of their saved file, as on a handoff reset. The reset is one
// step for reports: one handled before it is cleared from memory and its
// write is skipped or waited for; one handled after it queues its write
// behind the removal, so memory and disk end up holding the same facts.
func (pb *PhoneBridge) ResetCompanionFacts(dir string) error {
	if pb == nil {
		return removeCompanionFactsDir(dir)
	}
	pb.mu.Lock()
	pb.companionFacts, pb.companionFactsPhone = CompanionFacts{}, ""
	store := pb.companionStore
	if store == nil {
		pb.mu.Unlock()
		return removeCompanionFactsDir(dir)
	}
	// Same order as setCompanionFactsLocked: bridge, then store. Taking the
	// store before the bridge is released makes the clear and the removal
	// one step; a write in progress finishes first.
	store.mu.Lock()
	pb.mu.Unlock()
	defer store.mu.Unlock()
	store.queued++
	// Always supersede older reports with a retryable file removal, even
	// when the directory cleanup failed. A newer report supersedes the retry.
	dirErr := removeCompanionFactsDir(dir)
	return errors.Join(dirErr, store.applyLocked(companionFactsChange{generation: store.queued}))
}

func removeCompanionFactsDir(dir string) error {
	if err := os.RemoveAll(dir); err != nil {
		return fmt.Errorf("remove handoff path %q: %w", dir, err)
	}
	return nil
}

// WaitCompanionFactsSaved returns once every change made so far has been
// written or tried; a failed write keeps retrying in the background.
func (pb *PhoneBridge) WaitCompanionFactsSaved() {
	pb.mu.Lock()
	store := pb.companionStore
	pb.mu.Unlock()
	if store == nil {
		return
	}
	store.mu.Lock()
	defer store.mu.Unlock()
	for store.attempted < store.queued {
		store.written.Wait()
	}
}

// OnAvailabilityChange registers a callback for when the App connects or first
// reports what the user shares on a connection, or its
// foreground state or background route changes, the moments a deferred notification may become
// deliverable. The callback runs on its own goroutine.
func (pb *PhoneBridge) OnAvailabilityChange(fn func()) {
	if pb == nil {
		return
	}
	pb.mu.Lock()
	pb.availabilityHook = fn
	pb.mu.Unlock()
}

// notifyAvailabilityChangeLocked runs the hook without holding pb.mu.
// Callers hold pb.mu.
func (pb *PhoneBridge) notifyAvailabilityChangeLocked() {
	if hook := pb.availabilityHook; hook != nil {
		go hook()
	}
}

// setPipBridgeLocked records whether the App can take commands through
// Picture in Picture while in the background. Callers hold pb.mu.
func (pb *PhoneBridge) setPipBridgeLocked(enabled bool) {
	if pb.pipBridgeEnabled != enabled {
		pb.notifyAvailabilityChangeLocked()
	}
	pb.pipBridgeEnabled, pb.pipBridgeSeen = enabled, true
}

// setFgsBridgeLocked records whether the App's Android foreground service
// takes commands in the background. Callers hold pb.mu.
func (pb *PhoneBridge) setFgsBridgeLocked(enabled bool, now time.Time) {
	// A poll after the last one expired restores the route even when the
	// service stayed enabled throughout the disconnect.
	if pb.fgsBridgeEnabled != enabled || (enabled && now.Sub(pb.fgsBridgeAt) > phoneBridgeBackgroundStateMaxAge) {
		pb.notifyAvailabilityChangeLocked()
	}
	pb.fgsBridgeEnabled, pb.fgsBridgeSeen, pb.fgsBridgeAt = enabled, true, now
}
