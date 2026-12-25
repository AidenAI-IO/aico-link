package agent

import (
	"sync"

	"aico-agent/internal/stream"
)

// transcriptEventQueue keeps slow observers from blocking a provider's
// websocket reader. The channel stays readable after the queue is closed.
type transcriptEventQueue struct {
	ch     chan stream.TranscriptEvent
	mu     sync.Mutex
	closed bool
}

func newTranscriptEventQueue() transcriptEventQueue {
	return transcriptEventQueue{ch: make(chan stream.TranscriptEvent, 32)}
}

func (q *transcriptEventQueue) emit(event stream.TranscriptEvent) {
	if q.ch == nil || event.Validate() != nil {
		return
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.closed {
		return
	}
	select {
	case q.ch <- event:
		return
	default:
	}

	// Drop the oldest update unless the consumer already drained the queue.
	select {
	case <-q.ch:
	default:
	}
	select {
	case q.ch <- event:
	default:
	}
}

func (q *transcriptEventQueue) close() {
	q.mu.Lock()
	defer q.mu.Unlock()
	if !q.closed && q.ch != nil {
		q.closed = true
		close(q.ch)
	}
}
