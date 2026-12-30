// Package routines persists Agent schedules and multiplexes the MCU's single
// countdown timer. Host timers only retry/reconcile; execution is admitted by
// an MCU wake event or a confirmed expired MCU timer.
package routines

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"aico-agent/internal/agenttask"
	"aico-agent/internal/mcu"
	"github.com/google/uuid"
)

const maxDelay = 604800

type MCU interface {
	GetState(context.Context) (*mcu.State, error)
	GetWakeupTimer(context.Context) (*mcu.Timer, error)
	SetWakeupTimer(context.Context, int64, string, string) (*mcu.Timer, error)
	CancelWakeupTimer(context.Context, string, string) (*mcu.Timer, error)
	EventsSince(context.Context, string, string, int, int) (*mcu.EventPage, error)
}

type Routine struct {
	ID string `json:"id"`
	// Owner is empty for a user routine created with the schedule tool. A
	// system owner keeps one hidden deadline that only wakes the controller:
	// it is never listed, updated or cancelled through user operations, and
	// its due occurrence calls the owner's handler instead of the Runner.
	Owner     string         `json:"owner,omitempty"`
	Kind      agenttask.Kind `json:"kind,omitempty"`
	Task      string         `json:"task"`
	SessionID string         `json:"session_id"`
	RunAt     time.Time      `json:"run_at"`
	IntervalS int64          `json:"interval_s"`
	Status    string         `json:"status"`
	LastRunAt time.Time      `json:"last_run_at,omitempty"`
	Result    string         `json:"result,omitempty"`
	Error     string         `json:"error,omitempty"`
}

type State struct {
	Version    int       `json:"version"`
	Routines   []Routine `json:"routines"`
	Generation string    `json:"generation,omitempty"`
	Cursor     string    `json:"cursor,omitempty"`
	OwnsTimer  bool      `json:"owns_timer"`
	TimerDue   time.Time `json:"timer_due,omitempty"`
}

type Runner func(context.Context, Routine) (string, error)

type Manager struct {
	mu         sync.Mutex
	state      State
	path       string
	mcu        MCU
	run        Runner
	now        func() time.Time
	timerErr   string
	changed    chan struct{}
	work       chan struct{}
	ctx        context.Context
	cancel     context.CancelFunc
	wg         sync.WaitGroup
	activeID   string
	activeStop context.CancelFunc
	lastEnd    time.Time
	// runStopped marks the active run as stopped by StopRun, so a repeating
	// routine keeps its schedule instead of failing.
	runStopped bool
	systemMu   sync.Mutex
	handlers   map[string]func(Routine)
}

func Open(path string, client MCU, run Runner) (*Manager, error) {
	if path == "" || client == nil || run == nil {
		return nil, errors.New("routines require persistent storage, MCU and runner")
	}
	m := &Manager{path: path, mcu: client, run: run, now: time.Now, changed: make(chan struct{}, 1), work: make(chan struct{}, 1)}
	m.state = State{Version: 1, Routines: []Routine{}}
	data, err := os.ReadFile(path)
	if err == nil {
		if err = json.Unmarshal(data, &m.state); err != nil {
			return nil, fmt.Errorf("load routines: %w", err)
		}
		if m.state.Version != 1 {
			return nil, errors.New("unsupported routines version")
		}
		// Never replay a run whose side effects may have happened before a crash.
		var changed bool
		m.state.Routines, changed = restoreSystemOwners(m.state.Routines)
		for i := range m.state.Routines {
			r := &m.state.Routines[i]
			// Existing schedules had full device access. Keep that behavior
			// without requiring a write just to open an old state file.
			if r.Owner == "" && r.Kind == "" {
				r.Kind = agenttask.KindGUI
			}
			if r.Status == "running" {
				r.Status, r.Error = "interrupted", "Agent restarted during execution; inspect the session before rescheduling"
				changed = true
			}
		}
		if changed {
			if err = m.commit(m.state); err != nil {
				return nil, err
			}
		}
	} else if !os.IsNotExist(err) {
		return nil, err
	}
	m.ctx, m.cancel = context.WithCancel(context.Background())
	return m, nil
}

// systemTaskPrefix names a system routine's task, followed by its owner.
const systemTaskPrefix = "system:"

// restoreSystemOwners repairs system routines written back by a firmware that
// does not know them: it ran them as user routines and dropped their owner.
// A user routine always has an originating session, so a routine without one
// whose task is a system task belongs to that owner. Each owner keeps one
// deadline, preferring a scheduled one, then the latest.
func restoreSystemOwners(items []Routine) ([]Routine, bool) {
	changed := false
	keep := map[string]int{}
	for i := range items {
		r := &items[i]
		if r.Owner == "" && r.SessionID == "" {
			if owner, ok := strings.CutPrefix(r.Task, systemTaskPrefix); ok && strings.TrimSpace(owner) != "" {
				r.Owner, changed = strings.TrimSpace(owner), true
			}
		}
		if r.Owner == "" {
			continue
		}
		best, seen := keep[r.Owner]
		if !seen || preferSystemRoutine(*r, items[best]) {
			keep[r.Owner] = i
		}
	}
	out := make([]Routine, 0, len(items))
	for i, r := range items {
		if r.Owner != "" && keep[r.Owner] != i {
			changed = true
			continue
		}
		out = append(out, r)
	}
	return out, changed
}

func preferSystemRoutine(a, b Routine) bool {
	if (a.Status == "scheduled") != (b.Status == "scheduled") {
		return a.Status == "scheduled"
	}
	return a.RunAt.After(b.RunAt)
}

// Start is called once after tools and runtime dependencies have been installed.
func (m *Manager) Start() {
	m.wg.Add(2)
	go m.watch()
	go m.worker()
	m.signal(m.work)
}

func (m *Manager) Close() {
	m.cancel()
	m.wg.Wait()
}

// AllowsSleep covers scheduled Workers (which bypass the task manager) and
// hidden system deadlines. Never sleep on an unconfirmed wake timer.
func (m *Manager) AllowsSleep(since, until time.Time) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.ctx.Err() != nil || m.timerErr != "" || m.activeID != "" || !m.lastEnd.Before(since) {
		return false
	}
	now := m.now()
	for _, r := range m.state.Routines {
		switch r.Status {
		case "queued", "running":
			return false
		case "scheduled":
			if !r.RunAt.After(until) || !m.state.OwnsTimer || !m.state.TimerDue.After(now) {
				return false
			}
		}
	}
	return true
}

// WakeTimerReady confirms the countdown before handing off to aico-power.
// The MCU may have reset since the last reconciliation. Only the scheduler
// repairs a missing countdown; an idle check must never move it.
func (m *Manager) WakeTimerReady(ctx context.Context) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	if !m.state.OwnsTimer {
		return true
	}
	timer, err := m.mcu.GetWakeupTimer(ctx)
	return err == nil && timer != nil && timerMatches(timer, m.state.TimerDue, m.now())
}

// List returns the user routines. System routines are internal deadlines.
func (m *Manager) List() ([]Routine, string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]Routine, 0, len(m.state.Routines))
	for _, r := range m.state.Routines {
		if r.Owner == "" {
			out = append(out, r)
		}
	}
	return out, m.timerErr
}

// HandleSystem registers the callback for an owner's due deadline. The
// routine is already settled when the callback runs, so the callback may call
// SaveSystem for the next deadline; it must return promptly. A deadline that
// falls due without a handler only wakes the controller.
func (m *Manager) HandleSystem(owner string, handler func(Routine)) {
	m.systemMu.Lock()
	defer m.systemMu.Unlock()
	if m.handlers == nil {
		m.handlers = make(map[string]func(Routine))
	}
	m.handlers[owner] = handler
}

// SaveSystem schedules the one deadline an owner keeps, replacing its
// previous deadline. A deadline that has already passed is due in a second.
func (m *Manager) SaveSystem(ctx context.Context, owner string, runAt time.Time) (Routine, error) {
	owner = strings.TrimSpace(owner)
	if owner == "" {
		return Routine{}, errors.New("system routine owner is required")
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := m.ctx.Err(); err != nil {
		return Routine{}, err
	}
	if earliest := m.now().Add(time.Second); runAt.Before(earliest) {
		runAt = earliest
	}
	r := Routine{Owner: owner, Task: systemTaskPrefix + owner, RunAt: runAt}
	index := m.systemIndex(m.state.Routines, owner)
	if index >= 0 {
		r.ID = m.state.Routines[index].ID
	}
	return m.saveLocked(ctx, r, index)
}

// CancelSystem stops an owner's deadline. An absent owner is not an error.
func (m *Manager) CancelSystem(ctx context.Context, owner string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := m.ctx.Err(); err != nil {
		return err
	}
	next := m.snapshot()
	i := m.systemIndex(next.Routines, owner)
	if i < 0 || next.Routines[i].Status == "cancelled" {
		return nil
	}
	next.Routines[i].Status = "cancelled"
	if err := m.commit(next); err != nil {
		return err
	}
	m.reconcileLocked(ctx)
	m.signal(m.changed)
	return nil
}

func (m *Manager) systemIndex(items []Routine, owner string) int {
	if owner == "" {
		return -1
	}
	return slices.IndexFunc(items, func(r Routine) bool { return r.Owner == owner })
}

// userIndex finds a user routine; system routines are invisible to the
// schedule tool's update and cancel.
func userIndex(items []Routine, id string) int {
	return slices.IndexFunc(items, func(r Routine) bool { return r.ID == id && r.Owner == "" })
}

func (m *Manager) OwnsTimer() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.state.OwnsTimer
}

// WithExternalTimer serializes the HTTP timer API with scheduler ownership.
// Direct UDS clients must also respect the shared timer's single-owner contract.
func (m *Manager) WithExternalTimer(action func() error) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.state.OwnsTimer {
		return &mcu.APIError{Status: "CONFLICT", Message: "scheduled routines own the MCU timer; manage them with the schedule tool"}
	}
	return action()
}

// Save requires an explicit Worker kind for new routines. Updates preserve
// the originating session and, unless explicitly replaced, the Worker kind.
func (m *Manager) Save(ctx context.Context, r Routine) (Routine, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := m.ctx.Err(); err != nil {
		return Routine{}, err
	}
	r.Owner = ""
	r.Task, r.SessionID = strings.TrimSpace(r.Task), strings.TrimSpace(r.SessionID)
	if r.Task == "" || len(r.Task) > 16000 || r.SessionID == "" || !r.RunAt.After(m.now()) || r.IntervalS < 0 || r.IntervalS > maxDelay {
		return Routine{}, errors.New("task, originating session and future run_at are required; interval_s must be 0..604800")
	}
	index := -1
	if r.ID != "" {
		index = userIndex(m.state.Routines, r.ID)
		if index < 0 {
			return Routine{}, errors.New("routine not found")
		}
		r.SessionID = m.state.Routines[index].SessionID
		if r.Kind == "" {
			r.Kind = m.state.Routines[index].Kind
		}
	}
	if r.Kind != agenttask.KindGUI && r.Kind != agenttask.KindBackground {
		return Routine{}, errors.New("schedule requires kind: use background for device-free work or gui for device operations")
	}
	return m.saveLocked(ctx, r, index)
}

// saveLocked stores a new routine (index < 0) or replaces the routine at
// index, then arms the shared countdown.
func (m *Manager) saveLocked(ctx context.Context, r Routine, index int) (Routine, error) {
	// An empty state that still owns the timer was persisted by reset or
	// Clear. Confirm the previous timer is inactive before scheduling again.
	if m.state.OwnsTimer && len(m.state.Routines) == 0 {
		if err := m.reconcile(ctx); err != nil {
			return Routine{}, fmt.Errorf("clear previous MCU timer: %w", err)
		}
	}
	next := m.snapshot()
	if index >= 0 {
		if next.Routines[index].Status == "running" || m.activeID == next.Routines[index].ID {
			return Routine{}, errors.New("wait for the running routine to stop before updating it")
		}
	} else {
		if len(next.Routines) >= 1000 {
			return Routine{}, errors.New("routine storage is full")
		}
		r.ID = "routine_" + uuid.NewString()
	}
	// Refuse to steal an independently programmed MCU timer on first use.
	if !next.OwnsTimer {
		timer, err := m.mcu.GetWakeupTimer(ctx)
		if err != nil {
			return Routine{}, err
		}
		if timer == nil || timer.Active {
			return Routine{}, errors.New("MCU timer is unavailable or already in use")
		}
	}
	r.RunAt, r.Status = r.RunAt.UTC(), "scheduled"
	next.OwnsTimer = true
	if index < 0 {
		next.Routines = append(next.Routines, r)
	} else {
		next.Routines[index] = r
	}
	if err := m.commit(next); err != nil {
		return Routine{}, err
	}
	// Persistence precedes arming. A failed/uncertain MCU response leaves the
	// routine visible for reconciliation, with a separate timer_error in List.
	m.reconcileLocked(ctx)
	m.signal(m.changed)
	return r, nil
}

func (m *Manager) Cancel(ctx context.Context, id string) (Routine, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := m.ctx.Err(); err != nil {
		return Routine{}, err
	}
	next := m.snapshot()
	i := userIndex(next.Routines, id)
	if i < 0 {
		return Routine{}, errors.New("routine not found")
	}
	next.Routines[i].Status = "cancelled"
	if err := m.commit(next); err != nil {
		return Routine{}, err
	}
	if m.activeID == id && m.activeStop != nil {
		m.activeStop()
	}
	m.reconcileLocked(ctx)
	m.signal(m.changed)
	return m.state.Routines[i], nil
}

// Pause keeps a routine without running it until Resume. A running occurrence
// has to finish or be stopped first.
func (m *Manager) Pause(ctx context.Context, id string) (Routine, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := m.ctx.Err(); err != nil {
		return Routine{}, err
	}
	next := m.snapshot()
	i := userIndex(next.Routines, id)
	if i < 0 {
		return Routine{}, errors.New("routine not found")
	}
	switch next.Routines[i].Status {
	case "paused":
		return next.Routines[i], nil
	case "scheduled", "queued":
	case "running":
		return Routine{}, errors.New("wait for the running routine to stop before pausing it")
	default:
		return Routine{}, errors.New("only a scheduled routine can be paused")
	}
	next.Routines[i].Status = "paused"
	if err := m.commit(next); err != nil {
		return Routine{}, err
	}
	m.reconcileLocked(ctx)
	m.signal(m.changed)
	return m.state.Routines[i], nil
}

// Resume arms a paused routine again. A repeating routine continues at its
// next occurrence, skipping those missed while paused. A one-off routine whose
// time has passed is refused: running it late needs a new time.
func (m *Manager) Resume(ctx context.Context, id string) (Routine, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := m.ctx.Err(); err != nil {
		return Routine{}, err
	}
	i := userIndex(m.state.Routines, id)
	if i < 0 {
		return Routine{}, errors.New("routine not found")
	}
	r := m.state.Routines[i]
	if r.Status != "paused" {
		return Routine{}, errors.New("only a paused routine can be resumed")
	}
	if !r.RunAt.After(m.now()) {
		if r.IntervalS == 0 {
			return Routine{}, errors.New("the routine's time passed while it was paused; update it with a new time")
		}
		r.RunAt = nextOccurrence(r, m.now())
	}
	return m.saveLocked(ctx, r, i)
}

// StopRun cancels the running occurrence only. A repeating routine stays
// scheduled for its next occurrence; a one-off routine ends as cancelled.
func (m *Manager) StopRun(id string) (Routine, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := m.ctx.Err(); err != nil {
		return Routine{}, err
	}
	i := userIndex(m.state.Routines, id)
	if i < 0 {
		return Routine{}, errors.New("routine not found")
	}
	if m.activeID != id || m.activeStop == nil || m.state.Routines[i].Status != "running" {
		return Routine{}, errors.New("the routine is not running")
	}
	m.runStopped = true
	m.activeStop()
	return m.state.Routines[i], nil
}

// nextOccurrence is the first repetition after now, on the original cadence.
func nextOccurrence(r Routine, now time.Time) time.Time {
	interval := time.Duration(r.IntervalS) * time.Second
	steps := now.Sub(r.RunAt)/interval + 1
	return r.RunAt.Add(max(steps, 1) * interval)
}

// Clear removes every routine, releases the MCU wakeup timer when owned, and
// persists an empty routine list. Cursor and generation are kept so wake-event
// reconciliation does not replay old MCU events after a handoff reset.
func (m *Manager) Clear(ctx context.Context) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := m.ctx.Err(); err != nil {
		return err
	}
	if m.activeStop != nil {
		m.activeStop()
	}
	owned := m.state.OwnsTimer
	next := m.snapshot()
	next.Routines = nil
	// Keep OwnsTimer so reconcile can cancel an active MCU timer before the
	// durable empty state drops ownership.
	if err := m.commit(next); err != nil {
		return err
	}
	if owned {
		m.reconcileLocked(ctx)
		if m.timerErr != "" {
			return fmt.Errorf("clear routines: %s", m.timerErr)
		}
	}
	if len(m.state.Routines) > 0 || m.state.OwnsTimer || !m.state.TimerDue.IsZero() {
		cleared := m.snapshot()
		cleared.Routines = nil
		cleared.OwnsTimer = false
		cleared.TimerDue = time.Time{}
		if err := m.commit(cleared); err != nil {
			return err
		}
	}
	m.signal(m.changed)
	return nil
}

func (m *Manager) snapshot() State {
	s := m.state
	s.Routines = slices.Clone(s.Routines)
	return s
}

// commit replaces memory only after the complete state is on disk.
func (m *Manager) commit(s State) error {
	data, err := json.MarshalIndent(s, "", "  ")
	if err != nil {
		return err
	}
	if err = os.MkdirAll(filepath.Dir(m.path), 0700); err != nil {
		return err
	}
	f, err := os.CreateTemp(filepath.Dir(m.path), ".routines-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if _, err = f.Write(data); err == nil {
		err = f.Sync()
	}
	err = errors.Join(err, f.Close())
	if err != nil {
		return err
	}
	if err = os.Rename(f.Name(), m.path); err != nil {
		return err
	}
	m.state = s
	return nil
}

func (m *Manager) signal(ch chan struct{}) {
	select {
	case ch <- struct{}{}:
	default:
	}
}

func (m *Manager) reconcileLocked(ctx context.Context) {
	err := m.reconcile(ctx)
	m.timerErr = ""
	if err != nil {
		m.timerErr = err.Error()
	}
}

func (m *Manager) reconcile(ctx context.Context) error {
	if !m.state.OwnsTimer {
		return nil
	}
	state, err := m.mcu.GetState(ctx)
	if err != nil {
		return err
	}
	if state == nil || state.Generation == "" {
		return errors.New("MCU state unavailable")
	}
	timer, err := m.mcu.GetWakeupTimer(ctx)
	if err != nil {
		return err
	}
	if timer == nil {
		return errors.New("MCU timer unavailable")
	}
	// A lost UART event or daemon restart can erase the wake event. Confirmed
	// inactivity permits one catch-up run, never a burst of missed repetitions.
	if !timer.Active && !m.state.TimerDue.IsZero() && !m.state.TimerDue.After(m.now()) {
		if err := m.enqueueDue(m.snapshot()); err != nil {
			return err
		}
	}
	var earliest time.Time
	for _, r := range m.state.Routines {
		if r.Status == "scheduled" && (earliest.IsZero() || r.RunAt.Before(earliest)) {
			earliest = r.RunAt
		}
	}
	if earliest.IsZero() {
		if timer.Active {
			confirmed, err := m.mcu.CancelWakeupTimer(ctx, state.Generation, uuid.NewString())
			if err != nil {
				return err
			}
			if confirmed == nil || confirmed.Active {
				return errors.New("MCU did not confirm an inactive timer")
			}
		}
		next := m.snapshot()
		next.OwnsTimer = slices.ContainsFunc(next.Routines, func(r Routine) bool { return r.Status == "queued" || r.Status == "running" })
		next.TimerDue = time.Time{}
		if next.OwnsTimer == m.state.OwnsTimer && m.state.TimerDue.IsZero() {
			return nil
		}
		return m.commit(next)
	}
	now := m.now()
	distance := min(earliest.Sub(now), time.Duration(maxDelay)*time.Second)
	seconds := int64(1)
	if distance > 0 {
		seconds = int64((distance + time.Second - 1) / time.Second)
	}
	delay := max(int64(1), min(seconds, int64(maxDelay)))
	target := now.Add(time.Duration(delay) * time.Second)
	// Confirm the actual timer every pass. Do not extend an already-correct
	// countdown, including when Agent restarted or a SET response was lost.
	remaining := time.Duration(timer.RemainingS) * time.Second
	if !m.state.TimerDue.After(earliest.Add(time.Second)) && timerMatches(timer, m.state.TimerDue, now) {
		return nil
	}
	if timerMatches(timer, target, now) {
		next := m.snapshot()
		next.TimerDue = now.Add(remaining)
		return m.commit(next)
	}
	confirmed, err := m.mcu.SetWakeupTimer(ctx, delay, state.Generation, uuid.NewString())
	if err != nil {
		return err
	}
	if confirmed == nil || !confirmed.Active {
		return errors.New("MCU did not confirm an active timer")
	}
	next := m.snapshot()
	next.TimerDue = target
	return m.commit(next)
}

func timerMatches(timer *mcu.Timer, due, now time.Time) bool {
	return timer.Active && !due.IsZero() &&
		absDuration(time.Duration(timer.RemainingS)*time.Second-due.Sub(now)) <= 2*time.Second
}

func absDuration(d time.Duration) time.Duration {
	if d < 0 {
		return -d
	}
	return d
}

func (m *Manager) enqueueDue(next State) error {
	changed := false
	for i := range next.Routines {
		r := &next.Routines[i]
		if r.Status == "scheduled" && !r.RunAt.After(m.now()) {
			r.Status = "queued"
			changed = true
		}
	}
	// The event cursor and due work are committed together before dispatch.
	if changed || next.Cursor != m.state.Cursor || next.Generation != m.state.Generation {
		if err := m.commit(next); err != nil {
			return err
		}
	}
	if changed {
		m.signal(m.work)
	}
	return nil
}

func (m *Manager) consume(page *mcu.EventPage) error {
	if page == nil || page.Generation == "" {
		return errors.New("invalid MCU event page")
	}
	next := m.snapshot()
	if page.ResetRequired {
		next.Generation, next.Cursor = page.Generation, "0"
		return m.commit(next)
	}
	next.Generation, next.Cursor = page.Generation, page.NextID
	for _, event := range page.Events {
		if event.Type == "wakeup" && event.SourceCode == 4 && event.Source == "rtc_timer" {
			at, err := time.Parse(time.RFC3339Nano, event.ReceivedAt)
			if err != nil || at.After(m.now().Add(time.Second)) {
				continue
			}
			for i := range next.Routines {
				r := &next.Routines[i]
				if r.Status == "scheduled" && !r.RunAt.After(at) && !r.RunAt.After(m.now()) {
					r.Status = "queued"
				}
			}
		}
	}
	if next.Cursor != m.state.Cursor || next.Generation != m.state.Generation {
		if err := m.commit(next); err != nil {
			return err
		}
		m.signal(m.work)
	}
	return nil
}

func (m *Manager) watch() {
	defer m.wg.Done()
	for m.ctx.Err() == nil {
		m.mu.Lock()
		m.reconcileLocked(m.ctx)
		// Also retry durable queued work after a transient state-write failure.
		m.signal(m.work)
		cursor, generation := m.state.Cursor, m.state.Generation
		m.mu.Unlock()
		// Changes wake a pending long poll so a newly created earlier deadline
		// does not wait for its timeout. Each consumer owns its independent cursor.
		pollCtx, stop := context.WithCancel(m.ctx)
		done := make(chan struct{})
		go func() {
			select {
			case <-m.changed:
				stop()
			case <-done:
			case <-pollCtx.Done():
			}
		}()
		page, err := m.mcu.EventsSince(pollCtx, cursor, generation, 100, 25000)
		close(done)
		stop()
		if err == nil {
			m.mu.Lock()
			err = m.consume(page)
			if err != nil {
				m.timerErr = err.Error()
			}
			m.mu.Unlock()
		}
		if err != nil && !errors.Is(err, context.Canceled) {
			timer := time.NewTimer(time.Second)
			select {
			case <-timer.C:
			case <-m.changed:
			case <-m.ctx.Done():
			}
			timer.Stop()
		}
	}
}

func (m *Manager) worker() {
	defer m.wg.Done()
	for {
		select {
		case <-m.ctx.Done():
			return
		case <-m.work:
		}
		for m.ctx.Err() == nil {
			m.mu.Lock()
			next := m.snapshot()
			i := -1
			for index, candidate := range next.Routines {
				if candidate.Status == "queued" && (i < 0 || candidate.RunAt.Before(next.Routines[i].RunAt)) {
					i = index
				}
			}
			if i < 0 {
				m.mu.Unlock()
				break
			}
			if next.Routines[i].Owner != "" {
				// A system deadline only wakes its owner. Settle it before the
				// callback so the owner can schedule its next deadline at once.
				next.Routines[i].Status = "completed"
				next.Routines[i].LastRunAt = m.now().UTC()
				if err := m.commit(next); err != nil {
					m.timerErr = err.Error()
					m.mu.Unlock()
					break
				}
				r := next.Routines[i]
				m.mu.Unlock()
				m.systemMu.Lock()
				handler := m.handlers[r.Owner]
				m.systemMu.Unlock()
				if handler != nil {
					handler(r)
				}
				m.signal(m.changed)
				continue
			}
			next.Routines[i].Status = "running"
			next.Routines[i].LastRunAt = m.now().UTC()
			if err := m.commit(next); err != nil {
				m.timerErr = err.Error()
				m.mu.Unlock()
				break
			}
			r := next.Routines[i]
			ctx, stop := context.WithCancel(m.ctx)
			m.activeID, m.activeStop, m.runStopped = r.ID, stop, false
			m.mu.Unlock()
			result, err := m.run(ctx, r)
			shutdown := m.ctx.Err() != nil
			stop()
			for {
				if saveErr := m.finish(r.ID, result, err, shutdown); saveErr == nil {
					break
				}
				// Keep the result in memory while retrying a transient disk error.
				// Never invoke the runner again just because its result was not saved.
				retry := time.NewTimer(time.Second)
				select {
				case <-m.ctx.Done():
					retry.Stop()
					return
				case <-retry.C:
				}
			}
			m.signal(m.changed)
		}
	}
}

func (m *Manager) finish(id string, result string, runErr error, shutdown bool) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.lastEnd = m.now()
	m.activeID, m.activeStop = "", nil
	next := m.snapshot()
	i := slices.IndexFunc(next.Routines, func(r Routine) bool { return r.ID == id })
	if i < 0 {
		return nil
	}
	current := &next.Routines[i]
	if current.Status != "running" {
		return nil
	}
	current.Result, current.Error, current.Status = limitText(result), "", "completed"
	// A late stop request must not overwrite a successful result.
	stopped := m.runStopped && errors.Is(runErr, context.Canceled)
	if shutdown {
		current.Error, current.Status = "Agent stopped during execution; inspect the session before rescheduling", "interrupted"
	} else if stopped && current.IntervalS == 0 {
		current.Status = "cancelled"
	} else if runErr != nil && !stopped {
		current.Error, current.Status = runErr.Error(), "failed"
	} else if current.IntervalS > 0 {
		current.RunAt = nextOccurrence(*current, m.now())
		current.Status = "scheduled"
		next.OwnsTimer = true
	}
	if err := m.commit(next); err != nil {
		m.timerErr = err.Error()
		return err
	}
	return nil
}

func limitText(s string) string {
	runes := []rune(s)
	if len(runes) > 8000 {
		return string(runes[:8000]) + "…"
	}
	return s
}
