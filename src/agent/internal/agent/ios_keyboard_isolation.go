package agent

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"sync"
	"time"

	"aico-agent/internal/logging"
)

const (
	defaultIOSKeyboardIsolationControl  = "/usr/lib/aico/aico-dynamic-keyboard"
	iosKeyboardProfileSwitchTimeout     = 30 * time.Second
	iosKeyboardReenumerationWakeTimeout = 2 * time.Second
	iosKeyboardDetachRetryCooldown      = 5 * time.Second
)

type iosKeyboardIsolationCommand func(context.Context, string, ...string) ([]byte, error)

type iosKeyboardIsolationBatchContextKey struct{}

// A run or a direct composite tool owns one batch. Ordinary conversation
// does not take the HID gate until it starts operating the device.
type iosKeyboardIsolationBatch struct {
	controller *iosKeyboardIsolationController
	gateHeld   bool
	attached   bool
}

func iosKeyboardIsolationControllerFromContext(ctx context.Context) *iosKeyboardIsolationController {
	if ctx == nil {
		return nil
	}
	batch, _ := ctx.Value(iosKeyboardIsolationBatchContextKey{}).(*iosKeyboardIsolationBatch)
	if batch == nil {
		return nil
	}
	return batch.controller
}

// iosKeyboardIsolationController attaches the USB keyboard on demand for the
// iOS touchpad composite.
//
// iOS hides its software keyboard while a hardware keyboard is attached.
// Hold the HID gate from GUI entry through final detach, not between inputs.
type iosKeyboardIsolationController struct {
	controlPath         string
	keyboardDev         hidDeviceCloser
	pointerDev          hidDeviceCloser
	extraKeysDev        hidDeviceCloser
	run                 iosKeyboardIsolationCommand
	notifyReenumeration func(context.Context) error
	gateOnce            sync.Once
	gate                chan struct{}
	// needsDetach is set while the keyboard may still be attached outside any
	// run, after a failed detach; the next acquire retries it.
	needsDetach       bool
	lastDetachErr     error
	lastDetachFailure time.Time
}

// hidDeviceCloser is closed across USB profile switches so writers reopen FDs.
type hidDeviceCloser interface {
	Close()
}

func newIOSKeyboardIsolationController(cfg HIDConfig, keyboardDev, pointerDev, extraKeysDev hidDeviceCloser) *iosKeyboardIsolationController {
	if cfg.InputBackendADB() || cfg.PointerModeOrDefault() != "touchpad" {
		return nil
	}
	info, err := os.Stat(defaultIOSKeyboardIsolationControl)
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0o111 == 0 {
		return nil
	}
	return &iosKeyboardIsolationController{
		controlPath:  defaultIOSKeyboardIsolationControl,
		keyboardDev:  keyboardDev,
		pointerDev:   pointerDev,
		extraKeysDev: extraKeysDev,
		notifyReenumeration: func(ctx context.Context) error {
			return defaultBLEWake(ctx, "usb_reenumeration")
		},
		run: func(ctx context.Context, path string, args ...string) ([]byte, error) {
			return exec.CommandContext(ctx, path, args...).CombinedOutput()
		},
	}
}

func (c *iosKeyboardIsolationController) closeHIDDevices() {
	if c == nil {
		return
	}
	for _, dev := range []hidDeviceCloser{c.keyboardDev, c.pointerDev, c.extraKeysDev} {
		if dev != nil {
			dev.Close()
		}
	}
}

func (c *iosKeyboardIsolationController) acquire(ctx context.Context) error {
	if c == nil {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	c.gateOnce.Do(func() {
		c.gate = make(chan struct{}, 1)
		c.gate <- struct{}{}
	})
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-c.gate:
	}
	if err := ctx.Err(); err != nil {
		c.release()
		return err
	}
	return nil
}

func (c *iosKeyboardIsolationController) release() {
	c.gate <- struct{}{}
}

// switchProfile runs "attach" or "detach". The HID file descriptors are
// closed first, because the /dev/hidgN nodes are recreated by the switch.
func (c *iosKeyboardIsolationController) switchProfile(command string) error {
	c.closeHIDDevices()
	ctx, cancel := context.WithTimeout(context.Background(), iosKeyboardProfileSwitchTimeout)
	defer cancel()
	if c.notifyReenumeration != nil {
		// Best effort: the switch must still run when BLE is unavailable. The
		// App uses this notice to ignore the short, intentional ECM gap.
		notifyCtx, notifyCancel := context.WithTimeout(context.Background(), iosKeyboardReenumerationWakeTimeout)
		_ = c.notifyReenumeration(notifyCtx)
		notifyCancel()
	}
	started := time.Now()
	output, err := c.run(ctx, c.controlPath, command)
	logging.Infof("agent", "ios_keyboard", "keyboard %s ok=%t ms=%d", command, err == nil, time.Since(started).Milliseconds())
	if err == nil {
		return nil
	}
	detail := strings.TrimSpace(string(output))
	if detail == "" {
		return fmt.Errorf("switch iOS HID profile with %s failed: %w", command, err)
	}
	return fmt.Errorf("switch iOS HID profile with %s failed: %w: %s", command, err, detail)
}

func (c *iosKeyboardIsolationController) detachLocked() error {
	err := c.switchProfile("detach")
	c.needsDetach = err != nil
	c.lastDetachErr = err
	if err != nil {
		c.lastDetachFailure = time.Now()
	} else {
		c.lastDetachFailure = time.Time{}
	}
	return err
}

// ensureDetachedLocked retries a detach that failed outside a run, so the
// software keyboard comes back even if the end of a run could not detach.
func (c *iosKeyboardIsolationController) ensureDetachedLocked() error {
	if !c.needsDetach {
		return nil
	}
	if c.lastDetachErr != nil && time.Since(c.lastDetachFailure) < iosKeyboardDetachRetryCooldown {
		return c.lastDetachErr
	}
	return c.detachLocked()
}

func (c *iosKeyboardIsolationController) batchFromContext(ctx context.Context) *iosKeyboardIsolationBatch {
	if c == nil || ctx == nil {
		return nil
	}
	batch, _ := ctx.Value(iosKeyboardIsolationBatchContextKey{}).(*iosKeyboardIsolationBatch)
	if batch == nil || batch.controller != c {
		return nil
	}
	return batch
}

// Reserve exclusive HID access without changing the USB profile.
func (b *iosKeyboardIsolationBatch) reserve(ctx context.Context) error {
	if b.gateHeld || ctx.Err() != nil {
		return ctx.Err()
	}
	c := b.controller
	if err := c.acquire(ctx); err != nil {
		return err
	}
	if err := c.ensureDetachedLocked(); err != nil {
		c.release()
		return err
	}
	b.gateHeld = true
	return nil
}

// beginGUI is idempotent for nested tools. The caller owns the gate until
// batch cleanup, even if cancellation arrives during USB re-enumeration.
func (b *iosKeyboardIsolationBatch) beginGUI(ctx context.Context) error {
	if b.attached {
		return ctx.Err()
	}
	if err := b.reserve(ctx); err != nil {
		return err
	}
	c := b.controller
	if err := c.switchProfile("attach"); err != nil {
		// A half-done switch may have left the keyboard linked.
		b.gateHeld = false
		defer c.release()
		return errors.Join(err, c.detachLocked())
	}
	b.attached = true
	return ctx.Err()
}

func (c *iosKeyboardIsolationController) withBatch(ctx context.Context, action func(context.Context) error) (err error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if c == nil {
		return action(ctx)
	}
	if c.batchFromContext(ctx) != nil {
		return action(ctx)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	batch := &iosKeyboardIsolationBatch{controller: c}
	batchCtx := context.WithValue(ctx, iosKeyboardIsolationBatchContextKey{}, batch)
	defer func() {
		if batch.gateHeld {
			defer c.release()
		}
		if batch.attached {
			err = errors.Join(err, c.detachLocked())
		}
	}()
	return action(batchCtx)
}

func withIOSKeyboardIsolationBatchCall(
	ctx context.Context,
	controller *iosKeyboardIsolationController,
	action func(context.Context) (string, error),
) (string, error) {
	if controller == nil {
		return action(ctx)
	}
	var output string
	err := controller.withBatch(ctx, func(batchCtx context.Context) error {
		var callErr error
		output, callErr = action(batchCtx)
		return callErr
	})
	return output, err
}

// Standalone keyboard input needs its own GUI scope. Key modifiers do not
// affect the profile on the iOS touchpad.
func (c *iosKeyboardIsolationController) withKeyboard(ctx context.Context, _ bool, action func() error) error {
	return c.withBatch(ctx, func(batchCtx context.Context) error {
		return c.withDevices(batchCtx, action)
	})
}

func (c *iosKeyboardIsolationController) withPointerCall(ctx context.Context, action func(context.Context) (string, error)) (string, error) {
	var output string
	err := c.withPointerAction(ctx, func(callCtx context.Context) error {
		var callErr error
		output, callErr = action(callCtx)
		return callErr
	})
	return output, err
}

// Standalone pointer streams can span multiple calls; never reset USB between samples.
func (c *iosKeyboardIsolationController) withPointerAction(ctx context.Context, action func(context.Context) error) error {
	// The detached touchpad profile already supports pointer input.
	if batch := c.batchFromContext(ctx); batch != nil && batch.gateHeld {
		if err := ctx.Err(); err != nil {
			return err
		}
		return action(ctx)
	}
	return c.withDevices(ctx, func() error { return action(ctx) })
}

func (c *iosKeyboardIsolationController) withExtraKeys(ctx context.Context, action func() error) error {
	return c.withDevices(ctx, action)
}

func (c *iosKeyboardIsolationController) withDevices(ctx context.Context, action func() error) error {
	if c == nil {
		return action()
	}
	if batch := c.batchFromContext(ctx); batch != nil {
		if err := batch.beginGUI(ctx); err != nil {
			return err
		}
		return action()
	}
	if err := c.acquire(ctx); err != nil {
		return err
	}
	defer c.release()
	if err := c.ensureDetachedLocked(); err != nil {
		return err
	}
	return action()
}
