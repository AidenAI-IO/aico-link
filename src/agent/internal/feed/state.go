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
	// LastDiscoveryAt is the last evaluation that published a discovery.
	LastDiscoveryAt time.Time `json:"last_discovery_at,omitzero"`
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
	return s.LastFullEvalAt.IsZero() || clockSetBack(s.LastFullEvalAt, now) || now.Sub(s.LastFullEvalAt) >= FullInterval
}

// DiscoveryOpen reports whether no discovery was published since the last
// finished full evaluation. A capped one is not finished, so its follow-up
// cannot add a second, even when the user deleted the first.
func (s RunState) DiscoveryOpen(now time.Time) bool {
	return !s.LastDiscoveryAt.After(s.LastFullEvalAt) || clockSetBack(s.LastDiscoveryAt, now)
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
