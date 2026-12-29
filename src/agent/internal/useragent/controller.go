// Package useragent owns foreground admission independently of model providers,
// audio routes, and the background task scheduler.
package useragent

import (
	"context"
	"errors"
	"sync"
)

type Mode string

const (
	Classic  Mode = "classic"
	Realtime Mode = "realtime"
	Skydive  Mode = "skydive"
)

var (
	ErrBusy        = errors.New("User Agent is busy")
	ErrClosed      = errors.New("User Agent is closed")
	ErrUnavailable = errors.New("conversation engine is unavailable")
)

// ConversationEngine adapts an engine's normalized input and output. Media
// pipelines use the same owner while retaining their negotiated binary path.
type ConversationEngine[I, O any] interface {
	Run(context.Context, I) (O, error)
}

type EngineFunc[I, O any] func(context.Context, I) (O, error)

func (f EngineFunc[I, O]) Run(ctx context.Context, input I) (O, error) { return f(ctx, input) }

// Controller remains alive when its engine or media session is replaced.
// Cancellation retains admission until the engine actually returns.
type Controller[I, O any] struct {
	mu      sync.Mutex
	gate    chan struct{}
	engines map[Mode]ConversationEngine[I, O]
	mode    Mode
	epoch   uint64
	cancel  context.CancelFunc
	closed  bool
}

func New[I, O any](mode Mode) *Controller[I, O] {
	c := &Controller[I, O]{gate: make(chan struct{}, 1), engines: make(map[Mode]ConversationEngine[I, O]), mode: mode, epoch: 1}
	c.gate <- struct{}{}
	return c
}

func (c *Controller[I, O]) Bind(mode Mode, engine ConversationEngine[I, O]) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.engines[mode] = engine
}

func (c *Controller[I, O]) Submit(ctx context.Context, input I, wait bool) (out O, err error) {
	return c.submit(ctx, input, wait, "", 0)
}

func (c *Controller[I, O]) SubmitExpected(ctx context.Context, input I, mode Mode, epoch uint64) (O, error) {
	return c.submit(ctx, input, false, mode, epoch)
}

func (c *Controller[I, O]) submit(ctx context.Context, input I, wait bool, expectedMode Mode, expectedEpoch uint64) (out O, err error) {
	if wait {
		select {
		case <-ctx.Done():
			return out, ctx.Err()
		case <-c.gate:
		}
	} else {
		select {
		case <-ctx.Done():
			return out, ctx.Err()
		case <-c.gate:
		default:
			return out, ErrBusy
		}
	}
	defer func() { c.gate <- struct{}{} }()
	if err := ctx.Err(); err != nil {
		return out, err
	}
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return out, ErrClosed
	}
	if expectedMode != "" && (c.mode != expectedMode || c.epoch != expectedEpoch) {
		c.mu.Unlock()
		return out, ErrUnavailable
	}
	engine := c.engines[c.mode]
	if engine == nil {
		c.mu.Unlock()
		return out, ErrUnavailable
	}
	runCtx, cancel := context.WithCancel(ctx)
	c.cancel = cancel
	c.mu.Unlock()
	defer func() { cancel(); c.mu.Lock(); c.cancel = nil; c.mu.Unlock() }()
	return engine.Run(runCtx, input)
}

// SetMode waits for the active foreground request, never for Worker tasks.
// A deadline leaves the current mode/epoch intact.
func (c *Controller[I, O]) SetMode(ctx context.Context, mode Mode) error {
	finish, err := c.PrepareMode(ctx, mode)
	if err != nil {
		return err
	}
	finish(true)
	return nil
}

// PrepareMode gates new admission until configuration commits or rolls back.
// A candidate mode is never visible through Snapshot before commit.
func (c *Controller[I, O]) PrepareMode(ctx context.Context, mode Mode) (func(bool), error) {
	if mode != Classic && mode != Realtime && mode != Skydive {
		return nil, errors.New("unsupported User Agent mode")
	}
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-c.gate:
	}
	if err := ctx.Err(); err != nil {
		c.gate <- struct{}{}
		return nil, err
	}
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		c.gate <- struct{}{}
		return nil, ErrClosed
	}
	c.mu.Unlock()
	var once sync.Once
	return func(commit bool) {
		once.Do(func() {
			c.mu.Lock()
			if commit && c.mode != mode {
				c.mode = mode
				c.epoch++
			}
			c.mu.Unlock()
			c.gate <- struct{}{}
		})
	}, nil
}

func (c *Controller[I, O]) Snapshot() (Mode, uint64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.mode, c.epoch
}

func (c *Controller[I, O]) Interrupt() {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.cancel != nil {
		c.cancel()
	}
}

func (c *Controller[I, O]) Close() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.closed = true
	if c.cancel != nil {
		c.cancel()
	}
}
