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

// Evaluation cadence. A regular check runs every TickInterval; the model may
// ask for an earlier one between MinRecheck and MaxRecheck away; at least one
// evaluation every FullInterval includes the daily sources and runs even
// without new material.
const (
	TickInterval = 4 * time.Hour
	FullInterval = 24 * time.Hour
	MinRecheck   = 30 * time.Minute
	MaxRecheck   = 4 * time.Hour
)

// RunState is the evaluator's progress, kept apart from the items.
type RunState struct {
	// Cursors maps each conversation folder to the timestamp of the last
	// message already evaluated.
	Cursors map[string]string `json:"cursors,omitempty"`
	// Records maps each memory record already evaluated to a fingerprint of
	// its revision, so a new or revised record is new material.
	Records map[string]string `json:"records,omitempty"`
	// Signatures fingerprint sources compared as a whole, such as the memory
	// documents and phone snapshots. Raw phone data is never stored.
	Signatures map[string]string `json:"signatures,omitempty"`
	// LastTickAt is the last scheduled check, whether or not it called the
	// model; the next regular check is a tick interval after it.
	LastTickAt time.Time `json:"last_tick_at,omitzero"`
	// LastEvalAt is the last evaluation that called the model and finished.
	LastEvalAt time.Time `json:"last_eval_at,omitzero"`
	// LastFullEvalAt is the last finished evaluation that included the daily
	// sources.
	LastFullEvalAt time.Time `json:"last_full_eval_at,omitzero"`
	// RecheckAt is an earlier evaluation the model asked for.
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

// NextEvalAt is when the next check is due: a tick interval after the last
// one, or an earlier requested recheck. A state that never ticked is due now.
func (s RunState) NextEvalAt(now time.Time) time.Time {
	if s.LastTickAt.IsZero() {
		return now
	}
	next := s.LastTickAt.Add(TickInterval)
	if !s.RecheckAt.IsZero() && s.RecheckAt.Before(next) {
		next = s.RecheckAt
	}
	return next
}

// FullEvalDue reports whether the next evaluation must include the daily
// sources and run without new material.
func (s RunState) FullEvalDue(now time.Time) bool {
	return s.LastFullEvalAt.IsZero() || now.Sub(s.LastFullEvalAt) >= FullInterval
}

// RecheckDue reports whether a recheck the model asked for has come.
func (s RunState) RecheckDue(now time.Time) bool {
	return !s.RecheckAt.IsZero() && !now.Before(s.RecheckAt)
}

// ClampRecheck keeps a requested recheck between MinRecheck and MaxRecheck
// from now.
func ClampRecheck(at, now time.Time) time.Time {
	if earliest := now.Add(MinRecheck); at.Before(earliest) {
		return earliest
	}
	if latest := now.Add(MaxRecheck); at.After(latest) {
		return latest
	}
	return at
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

// ClearState forgets all progress, as after a history clear.
func ClearState(dir string) error {
	err := os.Remove(filepath.Join(dir, stateFile))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}
