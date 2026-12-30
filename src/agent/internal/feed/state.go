package feed

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"
)

const stateFile = "run-state.json"

// The board schedules regular and daily reviews. A failed or incomplete
// review can also require a follow-up before the next regular check.
const (
	TickInterval  = 4 * time.Hour
	FullInterval  = 24 * time.Hour
	FollowUpDelay = 30 * time.Minute
)

// maxClockSkew is how far ahead of the clock a recorded time may be before it
// means the clock was set back. Such a time no longer paces anything, or the
// feed would stall until the clock caught up with it.
const maxClockSkew = 5 * time.Minute

func clockSetBack(recorded, now time.Time) bool {
	return recorded.After(now.Add(maxClockSkew))
}

// Progress is the material already evaluated.
type Progress struct {
	// Cursors maps each conversation folder to the timestamp of the last
	// message already evaluated.
	Cursors map[string]string `json:"cursors,omitempty"`
	// Records maps each memory record already evaluated to a fingerprint of
	// its revision, so a new or revised record is new material.
	Records map[string]string `json:"records,omitempty"`
	// Signatures fingerprint sources compared as a whole, such as the memory
	// documents and phone snapshots. Raw phone data is never stored.
	Signatures map[string]string `json:"signatures,omitempty"`
	// DocumentLines fingerprints entries across both memory documents so
	// moving a line between them does not make it a new interest.
	DocumentLines map[string]bool `json:"document_lines,omitempty"`
}

// RunState is the evaluator's state, kept apart from the items.
type RunState struct {
	Progress
	// LastTickAt is the last scheduled check, whether or not it called the
	// model; the next regular check is a tick interval after it.
	LastTickAt time.Time `json:"last_tick_at,omitzero"`
	// LastEvalAt is the last evaluation that called the model and finished.
	LastEvalAt time.Time `json:"last_eval_at,omitzero"`
	// LastFullEvalAt is the last finished evaluation that included the daily
	// sources.
	LastFullEvalAt time.Time `json:"last_full_eval_at,omitzero"`
	// FullRequested marks a full evaluation requested before its daily
	// deadline. Until one finishes, retries and follow-ups stay full, as
	// they do for a scheduled full evaluation.
	FullRequested bool `json:"full_requested,omitempty"`
	// LastDiscoveryAt detects clock rollback independently of the local day.
	LastDiscoveryAt time.Time      `json:"last_discovery_at,omitzero"`
	Discovery       DiscoveryUsage `json:"discovery,omitzero"`
	// RecheckAt is the next automatic retry or follow-up for excess material.
	RecheckAt time.Time `json:"recheck_at,omitzero"`
	// Failures counts consecutive definitive failures of the material named
	// by FailedMaterial. Different material starts a new count.
	Failures       int    `json:"failures,omitempty"`
	FailedMaterial string `json:"failed_material,omitempty"`
	// CappedMaterial names material whose evaluation hit the item cap and
	// was kept for a follow-up. A second capped run on it commits it.
	CappedMaterial string      `json:"capped_material,omitempty"`
	Delivery       DeliveryLog `json:"delivery,omitzero"`
}

// NextEvalAt is the earliest of the regular tick, recheck and daily review.
// A state that never ticked is due now, and so is one whose last tick lies
// ahead because the clock was set back.
func (s RunState) NextEvalAt(now time.Time) time.Time {
	if s.LastTickAt.IsZero() || clockSetBack(s.LastTickAt, now) {
		return now
	}
	next := s.LastTickAt.Add(TickInterval)
	if !s.RecheckAt.IsZero() && s.RecheckAt.Before(next) {
		next = s.RecheckAt
	}
	// A tick at or after the daily deadline already attempted the full
	// review. If it failed or hit the cap, respect its normal retry time.
	if daily := s.LastFullEvalAt.Add(FullInterval); daily.After(s.LastTickAt) && daily.Before(next) {
		next = daily
	}
	return next
}

// FullEvalDue reports whether the next evaluation must include the daily
// sources and run without new material.
func (s RunState) FullEvalDue(now time.Time) bool {
	return s.FullRequested || s.LastFullEvalAt.IsZero() || clockSetBack(s.LastFullEvalAt, now) || now.Sub(s.LastFullEvalAt) >= FullInterval
}

// DiscoveryUsage counts new items and notification reservations for one local
// notification day. Removing an item does not return either reservation.
type DiscoveryUsage struct {
	Day           string `json:"day"`
	Published     int    `json:"published"`
	Notifications int    `json:"notifications"`
}

func discoveryDay(now time.Time, loc *time.Location) string {
	if loc == nil {
		loc = time.Local
	}
	at := DiscoveryTime(now, loc)
	if at.IsZero() {
		at = now
	}
	return localDay(at, loc)
}

func (s RunState) discoveryUsage(now time.Time, loc *time.Location) DiscoveryUsage {
	day := discoveryDay(now, loc)
	if !clockSetBack(s.LastDiscoveryAt, now) {
		if s.Discovery.Day == day {
			return s.Discovery
		}
		// Older files tracked only the last discovery, which also reserved a notification.
		if s.Discovery.Day == "" && !s.LastDiscoveryAt.IsZero() && discoveryDay(s.LastDiscoveryAt, loc) == day {
			return DiscoveryUsage{Day: day, Published: 1, Notifications: 1}
		}
	}
	return DiscoveryUsage{Day: day}
}

// DiscoveryQuota returns the remaining new items and notifications.
func (s RunState) DiscoveryQuota(now time.Time, loc *time.Location, less bool) (items, notify int) {
	limit := 3
	if less {
		limit = 1
	}
	usage := s.discoveryUsage(now, loc)
	return max(0, limit-usage.Published), max(0, 1-usage.Notifications)
}

// RecordDiscovery accounts for a successful publication at evaluation commit.
func (s *RunState) RecordDiscovery(now time.Time, loc *time.Location, notify bool) {
	usage := s.discoveryUsage(now, loc)
	usage.Published++
	if notify {
		usage.Notifications++
	}
	s.LastDiscoveryAt, s.Discovery = now, usage
}

// RecheckDue reports whether an automatic retry or follow-up is due.
func (s RunState) RecheckDue(now time.Time) bool {
	return !s.RecheckAt.IsZero() && !now.Before(s.RecheckAt)
}

func LoadState(dir string) (RunState, error) {
	data, err := os.ReadFile(filepath.Join(dir, stateFile))
	if errors.Is(err, os.ErrNotExist) {
		return RunState{}, nil
	}
	if err != nil {
		return RunState{}, err
	}
	var state RunState
	if err := json.Unmarshal(data, &state); err != nil {
		return RunState{}, fmt.Errorf("decode feed run state: %w", err)
	}
	return state, nil
}

func SaveState(dir string, state RunState) error {
	return writeJSONAtomic(filepath.Join(dir, stateFile), state)
}
