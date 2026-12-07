package agent

import (
	"context"
	"errors"
	"sync"
	"time"
)

type conversationWrite struct {
	record conversationUpdate
	final  bool
}

// The memory projection enqueues immutable revisions in order. Only this writer
// touches disk during normal operation, so slow storage never holds the store or
// semantic broadcaster lock. A failed head stays queued until durable; later
// records cannot overtake its first journal append.
type conversationPersistence struct {
	mu              sync.Mutex
	disk            sync.Mutex
	store           *conversationStore
	writeCheckpoint func(conversationUpdate) bool
	sessionID       string
	journaled       map[string]bool
	checkpointed    map[string]uint64
	pending         []conversationWrite
	running         bool
	stopping        bool
	idle            chan struct{}
	wake            chan struct{}
	enqueued        uint64
}

func newConversationPersistence(store *conversationStore) *conversationPersistence {
	p := &conversationPersistence{store: store, sessionID: store.sessionID, journaled: make(map[string]bool), checkpointed: make(map[string]uint64), wake: make(chan struct{}, 1)}
	p.writeCheckpoint = store.checkpoint
	for id := range store.indices {
		p.journaled[id] = true
	}
	return p
}

func (p *conversationPersistence) enqueue(record conversationUpdate, final bool) {
	p.mu.Lock()
	p.pending = append(p.pending, conversationWrite{record, final})
	p.enqueued++
	if !p.running {
		p.running = true
		p.idle = make(chan struct{})
		go p.run()
	}
	p.mu.Unlock()
	select {
	case p.wake <- struct{}{}:
	default:
	}
}

func (p *conversationPersistence) run() {
	for {
		p.mu.Lock()
		if len(p.pending) == 0 {
			p.running = false
			close(p.idle)
			p.mu.Unlock()
			return
		}
		job := p.pending[0]
		p.mu.Unlock()
		p.disk.Lock()
		success := job.record.SessionID != p.sessionID || p.write(job)
		var backedUp uint64
		if !success {
			backedUp = p.backupPending()
		}
		p.disk.Unlock()
		p.mu.Lock()
		// Clear may replace the queue while this worker waits for disk ownership.
		if success && len(p.pending) > 0 && p.pending[0].record.SessionID == job.record.SessionID && p.pending[0].record.Revision == job.record.Revision {
			p.pending[0] = conversationWrite{}
			p.pending = p.pending[1:]
		}
		stopping := p.stopping
		if !success && stopping && p.enqueued == backedUp {
			p.running = false
			close(p.idle)
			p.mu.Unlock()
			return
		}
		p.mu.Unlock()
		if !success && stopping {
			continue
		}
		if !success {
			timer := time.NewTimer(time.Second)
			select {
			case <-timer.C:
			case <-p.wake:
			}
			timer.Stop()
		}
	}
}

// disk is held. An in-memory row is not evidence of a successful journal write.
func (p *conversationPersistence) write(job conversationWrite) bool {
	id := job.record.Message.ID
	if job.final || !p.journaled[id] {
		if !p.store.persist(job.record) {
			return false
		}
		p.journaled[id] = true
		if job.final && p.checkpointed[id] <= job.record.Revision {
			p.store.removeCheckpoint(id)
			delete(p.checkpointed, id)
		}
		return true
	}
	return p.checkpoint(job.record)
}

func (p *conversationPersistence) checkpoint(record conversationUpdate) bool {
	id := record.Message.ID
	if p.checkpointed[id] >= record.Revision {
		return true
	}
	if !p.writeCheckpoint(record) {
		return false
	}
	p.checkpointed[id] = record.Revision
	return true
}

// Keep the latest revision, including new rows without a journal base. Their
// first revision lets recovery restore creation order after an append outage.
func (p *conversationPersistence) backupPending() uint64 {
	p.mu.Lock()
	version := p.enqueued
	latest := make(map[string]conversationUpdate)
	for _, job := range p.pending {
		if job.record.SessionID == p.sessionID && job.record.Message != nil {
			latest[job.record.Message.ID] = job.record
		}
	}
	p.mu.Unlock()
	for _, record := range latest {
		p.checkpoint(record)
	}
	return version
}

func (p *conversationPersistence) flush(ctx context.Context) error {
	for {
		p.mu.Lock()
		idle, running, pending := p.idle, p.running, len(p.pending)
		p.mu.Unlock()
		if !running {
			if pending > 0 {
				return errors.New("conversation journal writes remain pending")
			}
			return nil
		}
		select {
		case <-idle:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

// Shutdown makes one final attempt and checkpoints failed finals. Pending writes
// stay in memory on failure; new late callbacks may trigger one more attempt,
// but no retry timer survives server shutdown.
func (p *conversationPersistence) close(ctx context.Context) error {
	p.mu.Lock()
	p.stopping = true
	p.mu.Unlock()
	select {
	case p.wake <- struct{}{}:
	default:
	}
	return p.flush(ctx)
}
