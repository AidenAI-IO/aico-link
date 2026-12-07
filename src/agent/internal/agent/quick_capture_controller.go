package agent

import (
	"context"
	"errors"
	"sync"
	"time"
)

const quickCaptureTimeout = 60 * time.Second

var (
	ErrQuickCaptureBusy        = errors.New("quick capture already in progress")
	ErrQuickCaptureUnavailable = errors.New("quick capture is not configured")
)

type quickCapturer interface {
	Capture(ctx context.Context) (string, error)
}

type QuickCaptureController struct {
	capturer quickCapturer
	logger   *Logger

	mu     sync.Mutex
	pauses int
	done   chan struct{}
	cancel context.CancelFunc
	spawn  func(func())
}

func NewQuickCaptureController(capturer quickCapturer, logger *Logger) *QuickCaptureController {
	return &QuickCaptureController{
		capturer: capturer,
		logger:   logger,
		spawn:    func(run func()) { go run() },
	}
}

// Trigger starts one asynchronous capture. A second trigger is rejected until
// the current vision call and memory write finish.
func (c *QuickCaptureController) Trigger() error {
	if c == nil || c.capturer == nil {
		return ErrQuickCaptureUnavailable
	}

	c.mu.Lock()
	if c.pauses != 0 {
		c.mu.Unlock()
		return ErrQuickCaptureUnavailable
	}
	if c.done != nil {
		c.mu.Unlock()
		return ErrQuickCaptureBusy
	}
	ctx, cancel := context.WithTimeout(context.Background(), quickCaptureTimeout)
	c.cancel = cancel
	c.done = make(chan struct{})
	spawn := c.spawn
	if spawn == nil {
		spawn = func(run func()) { go run() }
	}
	c.mu.Unlock()

	spawn(func() { c.runCapture(ctx) })
	return nil
}

// withCapturePaused cancels the current capture and holds off new triggers
// until the operation has completed. A timeout leaves the operation unstarted.
func (c *QuickCaptureController) withCapturePaused(ctx context.Context, operation func(context.Context) error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if c == nil {
		return operation(ctx)
	}
	c.mu.Lock()
	c.pauses++
	done := c.done
	if c.cancel != nil {
		c.cancel()
	}
	c.mu.Unlock()
	defer func() {
		c.mu.Lock()
		c.pauses--
		c.mu.Unlock()
	}()
	if done != nil {
		select {
		case <-done:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return operation(ctx)
}

func (c *QuickCaptureController) runCapture(ctx context.Context) {
	defer func() {
		c.mu.Lock()
		c.cancel()
		close(c.done)
		c.cancel, c.done = nil, nil
		c.mu.Unlock()
	}()
	memoryID, err := c.capturer.Capture(ctx)

	if c.logger == nil {
		return
	}
	if err != nil {
		c.logger.Warn("[quick_capture] capture failed: %v", err)
		return
	}
	c.logger.Info("[quick_capture] screen memory saved: memory_id=%s", memoryID)
}
