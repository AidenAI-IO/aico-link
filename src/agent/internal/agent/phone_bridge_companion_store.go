package agent

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"sync"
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

// companionFactsFile writes the latest facts outside the bridge lock. Each
// change gets a generation; an older generation never overwrites a newer one.
type companionFactsFile struct {
	path    string
	mu      sync.Mutex
	written *sync.Cond
	saved   uint64
	queued  uint64
	logger  *Logger
}

// UseCompanionFactsFile restores the facts saved at path and saves every
// later change there.
func (pb *PhoneBridge) UseCompanionFactsFile(path string) error {
	if pb == nil || path == "" {
		return nil
	}
	store := &companionFactsFile{path: path, logger: pb.logger}
	store.written = sync.NewCond(&store.mu)
	var record companionFactsRecord
	data, err := os.ReadFile(path)
	switch {
	case errors.Is(err, os.ErrNotExist):
	case err != nil:
		return err
	default:
		if err := json.Unmarshal(data, &record); err != nil {
			return fmt.Errorf("decode companion facts: %w", err)
		}
	}
	pb.mu.Lock()
	defer pb.mu.Unlock()
	pb.companionStore = store
	if record.Known && !pb.companionFacts.Known {
		pb.companionFacts = CompanionFacts{Known: true, ConnectedApps: record.ConnectedApps, TimeZone: record.TimeZone}
		pb.companionFactsPhone = record.PhoneID
	}
	return nil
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
	go store.save(generation, record)
}

func (s *companionFactsFile) save(generation uint64, record companionFactsRecord) {
	s.mu.Lock()
	defer s.mu.Unlock()
	defer s.written.Broadcast()
	if generation <= s.saved {
		return
	}
	s.saved = generation
	data, err := json.Marshal(record)
	if err == nil {
		err = writeFileAtomic(s.path, data, 0o600)
	}
	if err != nil && s.logger != nil {
		s.logger.Warn("phone-bridge: save companion facts: %v", err)
	}
}

// ForgetCompanionFacts drops the reported facts and their saved file, as on a
// handoff reset. A save still pending from an earlier report is superseded,
// so it cannot write the previous phone's facts back.
func (pb *PhoneBridge) ForgetCompanionFacts() error {
	if pb == nil {
		return nil
	}
	pb.mu.Lock()
	pb.companionFacts, pb.companionFactsPhone = CompanionFacts{}, ""
	store := pb.companionStore
	var generation uint64
	if store != nil {
		store.mu.Lock()
		store.queued++
		generation = store.queued
		store.mu.Unlock()
	}
	pb.mu.Unlock()
	if store == nil {
		return nil
	}
	return store.remove(generation)
}

// remove deletes the file as change generation. It waits for a save in
// progress, and older saves that have not started are skipped.
func (s *companionFactsFile) remove(generation uint64) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	defer s.written.Broadcast()
	if generation <= s.saved {
		return nil
	}
	s.saved = generation
	if err := os.Remove(s.path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("remove companion facts: %w", err)
	}
	return nil
}

// WaitCompanionFactsSaved returns once every change made so far is on disk.
func (pb *PhoneBridge) WaitCompanionFactsSaved() {
	pb.mu.Lock()
	store := pb.companionStore
	pb.mu.Unlock()
	if store == nil {
		return
	}
	store.mu.Lock()
	defer store.mu.Unlock()
	for store.saved < store.queued {
		store.written.Wait()
	}
}

// OnAvailabilityChange registers a callback for when the App connects or its
// foreground state changes, the moments a deferred notification may become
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
