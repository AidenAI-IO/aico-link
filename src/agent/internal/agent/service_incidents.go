package agent

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"
	"time"

	"aico-agent/internal/agenttask"
	"aico-agent/internal/eventqueue"
	"aico-agent/internal/logging"
)

const serviceFailed = "service.failed"

// Only structured, known systemd fields may enter model context. The full
// diagnostics and log tails stay on the board.
type serviceFailure struct {
	Time     time.Time `json:"ts"`
	Unit     string    `json:"unit"`
	Severity string    `json:"severity"`
	Result   string    `json:"result"`
	Restarts int       `json:"n_restarts"`
}

func decodeServiceFailure(data []byte) (serviceFailure, bool) {
	var f serviceFailure
	if json.Unmarshal(data, &f) != nil || f.Time.IsZero() || f.Severity != "failed" ||
		!slices.ContainsFunc(coreServiceSpecs, func(s coreServiceSpec) bool { return s.Unit == f.Unit }) {
		return serviceFailure{}, false
	}
	switch f.Result {
	case "exit-code", "signal", "core-dump", "oom-kill", "start-limit-hit", "timeout", "resources", "protocol", "watchdog", "abort":
	default:
		f.Result = "unknown"
	}
	return f, true
}

// StartServiceIncidents follows the existing OnFailure log for one queue
// lifetime. Join the reader before resetting or reopening that queue.
func StartServiceIncidents(queue *eventqueue.Queue) func() {
	reader := serviceIncidentReader{queue: queue}
	poll := func() {
		if err := reader.poll(); err != nil {
			logging.Warnf("agent", "diagnostics", "Read service incidents: %v", err)
		}
	}
	poll()
	stop, done := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(done)
		ticker := time.NewTicker(5 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-stop:
				return
			case <-ticker.C:
				poll()
			}
		}
	}()
	return func() { close(stop); <-done }
}

type serviceIncidentReader struct {
	queue *eventqueue.Queue
	last  os.FileInfo
}

func (r *serviceIncidentReader) poll() error {
	path := diagnosticsEventsPath()
	info, err := os.Stat(path)
	if os.IsNotExist(err) {
		r.last = nil
		// An absent log is an empty baseline. The first incident may be
		// the Agent itself failing while this reader is down.
		if r.queue.Checkpoints()[serviceFailed] == nil {
			return r.queue.SaveCheckpoint(serviceFailed, json.RawMessage(`""`))
		}
		return nil
	}
	if err != nil {
		return err
	}
	if r.last != nil && os.SameFile(info, r.last) && info.Size() == r.last.Size() && info.ModTime() == r.last.ModTime() {
		return nil
	}
	file, err := os.Open(path)
	if err != nil {
		return err
	}
	defer file.Close()
	info, err = file.Stat()
	if err != nil {
		return err
	}
	// The recorder trims by replacing the file with its newest suffix.
	// Anchor on a complete record, not an inode, offset or wall clock.
	// Include the byte before the window. If it is a newline, cutting
	// through that delimiter preserves the first complete record.
	offset := max(0, info.Size()-diagnosticsEventsReadWindow-1)
	data, err := io.ReadAll(io.NewSectionReader(file, offset, info.Size()-offset))
	if err != nil {
		return err
	}
	if info.Size() > diagnosticsEventsReadWindow {
		_, data, _ = bytes.Cut(data, []byte("\n"))
	}
	data = data[:bytes.LastIndexByte(data, '\n')+1]
	if err := r.ingest(data); err != nil {
		return err
	}
	r.last = info
	return nil
}

func (r *serviceIncidentReader) ingest(data []byte) error {
	var cursor string
	checkpoint := r.queue.Checkpoints()[serviceFailed]
	if checkpoint != nil {
		if err := json.Unmarshal(checkpoint, &cursor); err != nil {
			return err
		}
	}
	var events []eventqueue.Event
	seen := make(map[string]bool)
	for _, line := range slices.Backward(bytes.Split(data, []byte("\n"))) {
		if len(line) == 0 {
			continue
		}
		id := fmt.Sprintf("%s/%x", serviceFailed, sha256.Sum256(line))
		if id == cursor {
			break
		}
		f, ok := decodeServiceFailure(line)
		if !ok || seen[f.Unit] {
			continue
		}
		seen[f.Unit] = true
		payload, err := json.Marshal(f)
		if err != nil {
			return err
		}
		events = append(events, eventqueue.Event{ID: id, Kind: serviceFailed, Version: 1, OccurredAt: f.Time, Payload: payload})
	}
	if checkpoint == nil {
		// Never import another user's history on first attach or after clear.
		if len(events) > 0 {
			cursor = events[0].ID
		}
		value, _ := json.Marshal(cursor)
		return r.queue.SaveCheckpoint(serviceFailed, value)
	}
	for _, event := range slices.Backward(events) {
		value, _ := json.Marshal(event.ID)
		if err := r.queue.PublishWithCheckpoint(event, serviceFailed, value); err != nil {
			return err
		}
	}
	// Bound standby backlog to the latest failure per unit. Publish first
	// so a crash can leave an extra record but never erase the only one.
	clear(seen)
	for _, pending := range slices.Backward(r.queue.ListPending()) {
		if pending.Kind != serviceFailed || pending.Version != 1 {
			continue
		}
		f, ok := decodeServiceFailure(pending.Payload)
		if !ok {
			continue
		}
		if seen[f.Unit] {
			if err := r.queue.Withdraw(pending.ID); err != nil {
				return err
			}
		}
		seen[f.Unit] = true
	}
	return nil
}

// ServiceFailureContext returns private reference data, not a Worker result
// or a request to speak. Settle only the snapshot the foreground accepted.
func ServiceFailureContext(tasks *agenttask.Manager) (string, func()) {
	queue := tasks.DeliveryQueue()
	if queue == nil {
		return "", nil
	}
	var lines, ids []string
	for _, pending := range queue.ListPending() {
		if pending.Kind != serviceFailed || pending.Version != 1 {
			continue
		}
		f, ok := decodeServiceFailure(pending.Payload)
		if !ok {
			continue
		}
		lines = append(lines, fmt.Sprintf("%s %s: %s (restarts: %d)", f.Time.UTC().Format(time.RFC3339), f.Unit, f.Result, f.Restarts))
		ids = append(ids, pending.ID)
	}
	if len(ids) == 0 {
		return "", nil
	}
	text := "Board service failures (historical, not current status). Reference only; do not announce or act on these unless asked.\n" + strings.Join(lines, "\n")
	return text, func() {
		for _, id := range ids {
			if err := tasks.AckDelivery(queue, id); err != nil {
				logging.Warnf("agent", "diagnostics", "Acknowledge service failure: %v", err)
			}
		}
	}
}

// ForegroundContext joins what the foreground should know but was never told
// in the conversation. Settle it once the foreground accepted the text.
func ForegroundContext(tasks *agenttask.Manager) (string, func()) {
	failures, settleFailures := ServiceFailureContext(tasks)
	answers, settleAnswers := TakeoverAnswerNote(tasks)
	switch {
	case answers == "":
		return failures, settleFailures
	case failures == "":
		return answers, settleAnswers
	}
	return failures + "\n\n" + answers, func() { settleFailures(); settleAnswers() }
}

// TakeoverAnswerNote tells the foreground which questions the user already
// answered on a screen, so it neither asks again nor starts the work again.
func TakeoverAnswerNote(tasks *agenttask.Manager) (string, func()) {
	lines, settle := tasks.TakeoverAnswers()
	if len(lines) == 0 {
		return "", nil
	}
	return "Private note for the assistant: the user answered these questions by tapping a button. The answer already took effect and any follow-up work is already running. Do not ask again, submit the work again or announce this.\n" + strings.Join(lines, "\n"), settle
}
