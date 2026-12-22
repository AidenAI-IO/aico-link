package agent

import (
	"context"
	"errors"
	"sync"
)

// errForegroundActive is the cancellation cause of background work that a
// foreground run or live voice session preempted. Preemption is not a
// failure: the work waits for the foreground to end and starts again.
var errForegroundActive = errors.New("foreground work started")

// foregroundGate tracks foreground activity (runs and live voice sessions)
// for background work that must not compete with the user. The zero value is
// ready to use.
type foregroundGate struct {
	mu      sync.Mutex
	active  int
	idle    chan struct{}
	holders map[int]context.CancelCauseFunc
	nextID  int
}

func (g *foregroundGate) begin() {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.active++
	for _, cancel := range g.holders {
		cancel(errForegroundActive)
	}
}

func (g *foregroundGate) end() {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.active > 0 {
		g.active--
	}
	if g.active == 0 && g.idle != nil {
		close(g.idle)
		g.idle = nil
	}
}

// background waits until no foreground work is active and returns a context
// that is cancelled with errForegroundActive when foreground work begins.
// Call release when the background work ends.
func (g *foregroundGate) background(parent context.Context) (context.Context, func(), error) {
	for {
		g.mu.Lock()
		if g.active == 0 {
			ctx, cancel := context.WithCancelCause(parent)
			if g.holders == nil {
				g.holders = make(map[int]context.CancelCauseFunc)
			}
			id := g.nextID
			g.nextID++
			g.holders[id] = cancel
			g.mu.Unlock()
			release := func() {
				g.mu.Lock()
				delete(g.holders, id)
				g.mu.Unlock()
				cancel(context.Canceled)
			}
			return ctx, release, nil
		}
		if g.idle == nil {
			g.idle = make(chan struct{})
		}
		idle := g.idle
		g.mu.Unlock()
		select {
		case <-idle:
		case <-parent.Done():
			return nil, nil, parent.Err()
		}
	}
}

// foregroundPreempted reports whether ctx ended because foreground work began.
func foregroundPreempted(ctx context.Context) bool {
	return errors.Is(context.Cause(ctx), errForegroundActive)
}
