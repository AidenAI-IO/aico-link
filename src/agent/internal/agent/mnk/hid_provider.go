package mnk

import (
	"aico-agent/internal/agent/screen"
	"aico-agent/internal/logging"
	"context"
	"encoding/binary"
	"fmt"
	"math"
	"strings"
	"sync"
	"time"
)

// HIDProvider implements Provider interface for USB HID device control.
type HIDProvider struct {
	// pointerDev is the HID device for pointer (mouse/touchscreen)
	pointerDev Device

	// pointerState tracks current pointer position
	pointerState *PointerState

	// touchscreen means the pointer touches the screen directly (touchscreen
	// or touchpad): no cursor to settle, no hover, no wheel.
	touchscreen bool

	// touchpad selects the 12-byte digitizer touchpad report (iOS) instead of
	// the 6-byte touchscreen report; it implies touchscreen.
	touchpad bool
	// touchpadStart is the scan-time origin for touchpad reports.
	touchpadStart time.Time
	// touchpadTurn maps upright screenshot coordinates onto the touchpad's
	// panel coordinates; see TouchpadTurn.
	touchpadTurnMu sync.Mutex
	touchpadTurn   TouchpadTurn

	// keyboardDev is the HID device for standard boot keyboard
	keyboardDev Device

	// androidKeyboardDev is the Android extension keyboard device (Consumer Control)
	androidKeyboardDev Device

	// screenState provides coordinate resolution with active_area awareness
	screenState *screen.ScreenState

	// keyboardLayout for text input (qwerty/azerty/qwertz)
	keyboardLayout string

	// gate optionally wraps keyboard/pointer writes for iOS absolute isolation.
	gate ProfileGate

	// Live pointer state is protected by dragMu, like persistent drags.
	livePointerActive bool
	livePointerButton string
	livePointerDownAt time.Time
	livePointerX      int
	livePointerY      int
	livePinch         bool
	livePinchPoints   [2][2]int

	// dragMu protects the contact intentionally held across drag_start and
	// drag_release tool calls.
	dragMu     sync.Mutex
	dragActive bool
	dragButton string
	dragX      int
	dragY      int

	// Timing constants (internal, not exposed to callers)
	tapHoldMs              int // Default tap hold duration (60ms for iOS)
	swipeSteps             int // Interpolation steps (24)
	cursorSettleMs         int // Cursor settle delay for absolute mode (80ms)
	releaseRepeatCount     int // Touch release repetition (3)
	releaseRepeatDelayMs   int // Delay between release repeats (15ms)
	keyboardTapHoldMs      int // Default keyboard tap hold (50ms)
	keyboardModifierHoldMs int // Keyboard modifier hold (120ms)
}

// Default timing values based on iOS/Android HID requirements
const (
	defaultTapHoldMs                = 60               // iOS drops faster events
	defaultSwipeSteps               = 24               // Smooth interpolation
	defaultSwipeGestureHoldBeforeMs = 0                // Start moving immediately to avoid long-press recognition
	defaultCursorSettleMs           = 80               // iOS cursor animation
	defaultReleaseRepeatCount       = 3                // USB polling workaround
	defaultReleaseRepeatDelayMs     = 15               // Delay between releases
	defaultDoubleClickPauseMs       = 100              // Pause between double-click taps
	defaultKeyboardTapHoldMs        = 50               // Standard key hold
	defaultKeyboardModifierHoldMs   = 120              // Modifier chord hold
	screenDimensionsStaleAfter      = 30 * time.Second // Max age for cached screen dimensions
)

// AbsMouseMaxPos is the largest coordinate the absolute mouse and touchscreen
// HID reports carry on either axis.
const AbsMouseMaxPos = 32767

// NewHIDProvider creates a new HID-based MNK provider.
// Devices should be shared with any ProfileGate that closes FDs across USB profile switches.
func NewHIDProvider(pointerDev, keyboardDev, androidKeyboardDev Device, screenState *screen.ScreenState, touchscreen bool, keyboardLayout string, gate ProfileGate) *HIDProvider {
	if keyboardLayout == "" {
		keyboardLayout = DefaultKeyboardLayout
	}

	return newHIDProvider(pointerDev, keyboardDev, androidKeyboardDev, screenState, touchscreen, false, keyboardLayout, gate)
}

// NewTouchpadHIDProvider creates an HID provider whose pointer is the iOS
// digitizer touchpad (report id 5). iOS takes it as direct touch with Zoom on
// and AssistiveTouch off; its logical range covers the phone screen only.
func NewTouchpadHIDProvider(pointerDev, keyboardDev, androidKeyboardDev Device, screenState *screen.ScreenState, keyboardLayout string, gate ProfileGate) *HIDProvider {
	if keyboardLayout == "" {
		keyboardLayout = DefaultKeyboardLayout
	}
	return newHIDProvider(pointerDev, keyboardDev, androidKeyboardDev, screenState, true, true, keyboardLayout, gate)
}

func newHIDProvider(pointerDev, keyboardDev, androidKeyboardDev Device, screenState *screen.ScreenState, touchscreen, touchpad bool, keyboardLayout string, gate ProfileGate) *HIDProvider {
	return &HIDProvider{
		touchpad:               touchpad,
		touchpadStart:          time.Now(),
		pointerDev:             pointerDev,
		pointerState:           &PointerState{},
		touchscreen:            touchscreen,
		keyboardDev:            keyboardDev,
		androidKeyboardDev:     androidKeyboardDev,
		screenState:            screenState,
		keyboardLayout:         keyboardLayout,
		gate:                   gate,
		tapHoldMs:              defaultTapHoldMs,
		swipeSteps:             defaultSwipeSteps,
		cursorSettleMs:         defaultCursorSettleMs,
		releaseRepeatCount:     defaultReleaseRepeatCount,
		releaseRepeatDelayMs:   defaultReleaseRepeatDelayMs,
		keyboardTapHoldMs:      defaultKeyboardTapHoldMs,
		keyboardModifierHoldMs: defaultKeyboardModifierHoldMs,
	}
}

// Click performs a press-hold-release at the specified position.
func (p *HIDProvider) Click(ctx context.Context, x, y float64, button string, holdMs int) error {
	if err := p.rejectActiveDrag("click"); err != nil {
		return err
	}
	return runPointerGate(p.gate, ctx, func() error {
		return p.clickLocked(ctx, x, y, button, holdMs)
	})
}

func (p *HIDProvider) clickLocked(ctx context.Context, x, y float64, button string, holdMs int) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := p.validateCoordinate(x, y); err != nil {
		return err
	}

	absX, absY, err := p.normalizedToAbsoluteInContext(ctx, x, y)
	if err != nil {
		return err
	}

	buttonByte := p.mouseButtonByte(button)

	// Use caller-provided holdMs if specified, otherwise use default
	if holdMs <= 0 {
		holdMs = p.tapHoldMs
	}

	// Settle cursor if in absolute mouse mode (not needed for touchscreen)
	if !p.touchscreen {
		if err := p.settlePointer(absX, absY); err != nil {
			return err
		}
	}

	// Press
	if err := p.pressPointer(absX, absY, buttonByte); err != nil {
		return err
	}

	// Canceling a remote hold must still lift the contact before returning.
	holdErr := waitForContext(ctx, time.Duration(holdMs)*time.Millisecond)
	releaseErr := p.releasePointerRepeated(absX, absY)
	if holdErr != nil {
		return holdErr
	}
	return releaseErr
}

// DoubleClick performs two clicks in rapid succession.
func (p *HIDProvider) DoubleClick(ctx context.Context, x, y float64, button string) error {
	if err := p.rejectActiveDrag("double_click"); err != nil {
		return err
	}
	return runPointerGate(p.gate, ctx, func() error {
		if err := p.clickLocked(ctx, x, y, button, 0); err != nil {
			return err
		}
		if err := waitForContext(ctx, time.Duration(defaultDoubleClickPauseMs)*time.Millisecond); err != nil {
			return err
		}
		return p.clickLocked(ctx, x, y, button, 0)
	})
}

// Swipe performs a short gesture without the pre-movement dwell used by Drag.
func (p *HIDProvider) Swipe(ctx context.Context, path [][2]float64, button string) error {
	return p.SwipeWithOptions(ctx, path, button, SwipeOptions{})
}

// SwipeWithDuration performs a swipe using the caller-selected motion time.
func (p *HIDProvider) SwipeWithDuration(ctx context.Context, path [][2]float64, button string, durationMs int) error {
	return p.SwipeWithOptions(ctx, path, button, SwipeOptions{DurationMs: durationMs})
}

// SwipeWithOptions performs a swipe with caller-selected timing and HID
// interpolation settings.
func (p *HIDProvider) SwipeWithOptions(ctx context.Context, path [][2]float64, button string, options SwipeOptions) error {
	if err := p.rejectActiveDrag("swipe"); err != nil {
		return err
	}
	options.flick = options.flick || flickRelease(ctx)
	return runPointerGate(p.gate, ctx, func() error {
		return p.swipeLockedWithOptions(ctx, path, button, options)
	})
}

// DragStart presses, holds for long-press recognition, performs a bounded
// 200-unit activation move at 500 normalized units/second, and deliberately
// leaves the contact down.
func (p *HIDProvider) DragStart(ctx context.Context, x, y float64, button string) error {
	p.dragMu.Lock()
	defer p.dragMu.Unlock()
	if p.livePointerActive {
		return InvalidArguments("a live pointer is down; release it in the preview before starting a drag")
	}
	if p.dragActive {
		return InvalidArguments("drag_start is already active; call drag_release before starting another drag")
	}
	if err := p.validateCoordinate(x, y); err != nil {
		return err
	}
	start := Point{X: x, Y: y}
	activation := dragActivationPoint(start)
	startX, startY, err := p.normalizedToAbsoluteInContext(ctx, start.X, start.Y)
	if err != nil {
		return err
	}
	activationX, activationY, err := p.normalizedToAbsoluteInContext(ctx, activation.X, activation.Y)
	if err != nil {
		return err
	}
	if button == "" {
		button = ButtonLeft
	}

	err = runPointerGate(p.gate, ctx, func() error {
		if !p.touchscreen {
			if settleErr := p.settlePointer(startX, startY); settleErr != nil {
				return settleErr
			}
		}
		buttonByte := p.mouseButtonByte(button)
		if pressErr := p.pressPointer(startX, startY, buttonByte); pressErr != nil {
			return pressErr
		}
		currentX, currentY := startX, startY
		fail := func(cause error) error {
			if releaseErr := p.releasePointerRepeated(currentX, currentY); releaseErr != nil {
				p.dragActive = true
				p.dragButton = button
				p.dragX = currentX
				p.dragY = currentY
				return fmt.Errorf("%w; drag_start cleanup release failed: %v", cause, releaseErr)
			}
			return cause
		}
		if waitErr := waitForContext(ctx, dragStartHoldMs*time.Millisecond); waitErr != nil {
			return fail(waitErr)
		}
		var moveErr error
		currentX, currentY, moveErr = p.movePointerInterpolated(ctx, startX, startY, activationX, activationY, buttonByte, dragStartMoveDurationMs)
		if moveErr != nil {
			return fail(moveErr)
		}
		p.dragActive = true
		p.dragButton = button
		p.dragX = activationX
		p.dragY = activationY
		return nil
	})
	if err != nil && p.dragActive {
		if releaseErr := p.releasePointerRepeated(p.dragX, p.dragY); releaseErr == nil {
			p.clearDragLocked()
		} else {
			err = fmt.Errorf("%w; drag_start cleanup release failed: %v", err, releaseErr)
		}
	}
	return err
}

// DragRelease completes the active drag with one direct move, a 200ms dwell,
// and a repeated HID release sequence.
func (p *HIDProvider) DragRelease(ctx context.Context, x, y float64) error {
	p.dragMu.Lock()
	defer p.dragMu.Unlock()
	if !p.dragActive {
		return InvalidArguments("drag_release requires an active drag_start")
	}
	if err := p.validateCoordinate(x, y); err != nil {
		return err
	}
	targetX, targetY, err := p.normalizedToAbsoluteInContext(ctx, x, y)
	if err != nil {
		return err
	}

	return runPointerGate(p.gate, ctx, func() error {
		buttonByte := p.mouseButtonByte(p.dragButton)
		if moveErr := p.movePointer(targetX, targetY, buttonByte); moveErr != nil {
			if releaseErr := p.releasePointerRepeated(p.dragX, p.dragY); releaseErr == nil {
				p.clearDragLocked()
			} else {
				return fmt.Errorf("%w; drag_release cleanup release failed: %v", moveErr, releaseErr)
			}
			return moveErr
		}
		p.dragX, p.dragY = targetX, targetY
		waitErr := waitForContext(ctx, dragReleaseHoldMs*time.Millisecond)
		releaseErr := p.releasePointerRepeated(targetX, targetY)
		if releaseErr == nil {
			p.clearDragLocked()
		}
		if waitErr != nil {
			if releaseErr != nil {
				return fmt.Errorf("%w; drag_release release failed: %v", waitErr, releaseErr)
			}
			return waitErr
		}
		return releaseErr
	})
}

// DragActive includes the outcome of cleanup even when the gesture returned an error.
func (p *HIDProvider) DragActive() bool {
	p.dragMu.Lock()
	defer p.dragMu.Unlock()
	return p.dragActive
}

func (p *HIDProvider) rejectActiveDrag(operation string) error {
	p.dragMu.Lock()
	defer p.dragMu.Unlock()
	if p.livePointerActive {
		return InvalidArgumentsf("a live pointer is down; release it in the preview before %s", operation)
	}
	if p.dragActive {
		return InvalidArgumentsf("drag_start is active; call drag_release before %s", operation)
	}
	return nil
}

func (p *HIDProvider) clearDragLocked() {
	p.dragActive = false
	p.dragButton = ""
	p.dragX = 0
	p.dragY = 0
}

// TouchActions executes a sequence of low-level pointer primitives without
// releasing the contact between actions. This is the primitive path used by
// the atomic touch_gesture syntax; callers control movement and dwell timing
// explicitly with touch_down, move_to, wait, and touch_up actions.
func (p *HIDProvider) TouchActions(ctx context.Context, actions []TouchAction) error {
	if err := p.rejectActiveDrag("atomic touch actions"); err != nil {
		return err
	}
	if err := validateTouchActionLimits(actions); err != nil {
		return err
	}
	actions = profileTouchActions(ctx, actions)
	if err := validateTouchActionLimits(actions); err != nil {
		return InvalidArgumentsf("profiled touch program exceeds limits: %v", err)
	}
	return runPointerGate(p.gate, ctx, func() error {
		active := false
		activeButton := ButtonLeft
		currentX, currentY := p.getCurrentPosition()
		releaseOnError := func(err error) error {
			if active {
				_ = p.releasePointerRepeated(currentX, currentY)
				active = false
			}
			return err
		}
		for index, action := range actions {
			if err := ctx.Err(); err != nil {
				return releaseOnError(err)
			}
			actionType := strings.ToLower(strings.TrimSpace(action.Type))
			button := action.Button
			if button == "" {
				button = activeButton
			}

			switch actionType {
			case "wait":
				if err := waitForContext(ctx, time.Duration(action.DurationMs)*time.Millisecond); err != nil {
					return releaseOnError(err)
				}

			case "move_to":
				if action.Point == nil {
					return releaseOnError(InvalidArgumentsf("touch action %d move_to requires point", index))
				}
				absX, absY, err := p.normalizedToAbsoluteInContext(ctx, action.Point.X, action.Point.Y)
				if err != nil {
					return releaseOnError(InvalidArgumentsf("touch action %d: %v", index, err))
				}
				buttons := uint8(0)
				if active {
					buttons = p.mouseButtonByte(activeButton)
				}
				var moveErr error
				// Atomic programs that keep a contact down are still continuous
				// finger gestures. Apply the same controlled acceleration and
				// braking as the standard swipe path when they specify a duration.
				smooth := active && action.DurationMs > 0 && !action.releaseTail && !action.linear
				currentX, currentY, moveErr = p.movePointerInterpolatedWithProfile(ctx, currentX, currentY, absX, absY, buttons, action.DurationMs, smooth)
				if moveErr != nil {
					return releaseOnError(moveErr)
				}

			case "touch_down":
				if active {
					return releaseOnError(InvalidArgumentsf("touch action %d touch_down while a contact is already active", index))
				}
				absX, absY := currentX, currentY
				if action.Point != nil {
					var err error
					absX, absY, err = p.normalizedToAbsoluteInContext(ctx, action.Point.X, action.Point.Y)
					if err != nil {
						return releaseOnError(InvalidArgumentsf("touch action %d: %v", index, err))
					}
				}
				if !p.touchscreen {
					if err := p.settlePointer(absX, absY); err != nil {
						return releaseOnError(err)
					}
				}
				if err := p.pressPointer(absX, absY, p.mouseButtonByte(button)); err != nil {
					return releaseOnError(err)
				}
				currentX, currentY = absX, absY
				activeButton = button
				active = true

			case "touch_up":
				if !active {
					return releaseOnError(InvalidArgumentsf("touch action %d touch_up without an active contact", index))
				}
				if action.Point != nil {
					absX, absY, err := p.normalizedToAbsoluteInContext(ctx, action.Point.X, action.Point.Y)
					if err != nil {
						return releaseOnError(InvalidArgumentsf("touch action %d: %v", index, err))
					}
					if err := p.movePointer(absX, absY, p.mouseButtonByte(activeButton)); err != nil {
						return releaseOnError(err)
					}
					currentX, currentY = absX, absY
				}
				if err := p.releasePointerRepeated(currentX, currentY); err != nil {
					return releaseOnError(err)
				}
				active = false

			default:
				return releaseOnError(InvalidArgumentsf("touch action %d has unsupported action %q", index, action.Type))
			}
		}

		if active {
			return releaseOnError(InvalidArguments("touch action sequence ended with an active contact; add touch_up"))
		}
		return nil
	})
}

func (p *HIDProvider) movePointerInterpolated(ctx context.Context, fromX, fromY, toX, toY int, buttons uint8, durationMs int) (int, int, error) {
	return p.movePointerInterpolatedWithProfile(ctx, fromX, fromY, toX, toY, buttons, durationMs, false)
}

func (p *HIDProvider) movePointerInterpolatedWithProfile(ctx context.Context, fromX, fromY, toX, toY int, buttons uint8, durationMs int, smooth bool) (int, int, error) {
	lastX, lastY := fromX, fromY
	if durationMs <= 0 || (fromX == toX && fromY == toY) {
		if err := p.movePointer(toX, toY, buttons); err != nil {
			return lastX, lastY, err
		}
		return toX, toY, nil
	}
	steps := p.swipeSteps
	if steps < 1 {
		steps = 1
	}
	distance := math.Sqrt(float64((toX-fromX)*(toX-fromX) + (toY-fromY)*(toY-fromY)))
	if distance < float64(steps) {
		steps = int(math.Max(1, math.Round(distance)))
	}
	if smooth {
		return p.moveAlongPathWithSteps(ctx, [][2]int{{fromX, fromY}, {toX, toY}}, buttons, durationMs, steps, true)
	}
	// Emit the first move immediately, then span the full requested duration
	// across the remaining interpolation reports.
	intervals := steps - 1
	if intervals < 1 {
		intervals = 1
	}
	stepDelay := time.Duration(durationMs) * time.Millisecond / time.Duration(intervals)
	for step := 1; step <= steps; step++ {
		if err := ctx.Err(); err != nil {
			return lastX, lastY, err
		}
		if (step > 1 || steps == 1) && stepDelay > 0 {
			if err := waitForContext(ctx, stepDelay); err != nil {
				return lastX, lastY, err
			}
		}
		progress := float64(step) / float64(steps)
		x := int(math.Round(float64(fromX) + float64(toX-fromX)*progress))
		y := int(math.Round(float64(fromY) + float64(toY-fromY)*progress))
		if err := p.movePointer(x, y, buttons); err != nil {
			return lastX, lastY, err
		}
		lastX, lastY = x, y
	}
	return lastX, lastY, nil
}

func waitForContext(ctx context.Context, duration time.Duration) error {
	if duration <= 0 {
		return ctx.Err()
	}
	timer := time.NewTimer(duration)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func (p *HIDProvider) swipeLockedWithOptions(ctx context.Context, path [][2]float64, button string, options SwipeOptions) error {
	if len(path) < 2 {
		return InvalidArgumentsf("swipe path must contain at least 2 points, got %d", len(path))
	}
	if options.DurationMs <= 0 {
		options.DurationMs = defaultSwipeGestureDurationMs
	}
	if options.HoldBeforeMs == 0 {
		options.HoldBeforeMs = defaultSwipeGestureHoldBeforeMs
	}
	if options.HoldBeforeMs < 0 {
		options.HoldBeforeMs = 0
	}
	if options.HoldAfterMs < 0 {
		options.HoldAfterMs = 0
	}
	if options.Steps <= 0 {
		options.Steps = p.swipeSteps
	}
	if options.Steps <= 0 {
		options.Steps = defaultSwipeSteps
	}

	// Validate all points first
	for i, point := range path {
		if err := p.validateCoordinate(point[0], point[1]); err != nil {
			return InvalidArgumentsf("invalid point %d in path: %v", i, err)
		}
	}

	// Convert path to absolute coordinates
	absPath := make([][2]int, len(path))
	for i, point := range path {
		absX, absY, err := p.normalizedToAbsoluteInContext(ctx, point[0], point[1])
		if err != nil {
			return InvalidArgumentsf("failed to convert point %d: %v", i, err)
		}
		absPath[i] = [2]int{absX, absY}
	}
	if pathLength(absPath) == 0 {
		return InvalidArguments("swipe requires distinct start and end points")
	}

	buttonByte := p.mouseButtonByte(button)

	// Settle cursor at start position
	if !p.touchscreen {
		if err := p.settlePointer(absPath[0][0], absPath[0][1]); err != nil {
			return err
		}
	}

	// Press at start
	if err := p.pressPointer(absPath[0][0], absPath[0][1], buttonByte); err != nil {
		return err
	}

	// iOS AssistiveTouch retains fling velocity through an unchanged-coordinate
	// hold. Reserve a tiny part of the path for real low-speed motion instead.
	// Use the same trajectory for mouse and touchscreen reports; preserve
	// explicit end holds and edge gestures.
	start := path[0]
	controlledRelease := options.controlledRelease(Point{start[0], start[1]})
	endpoint := absPath[len(absPath)-1]
	if controlledRelease {
		// Skip duplicate trailing points when locating the final moving segment.
		last := len(path) - 1
		previous := last - 1
		for previous > 0 && path[previous] == path[last] {
			previous--
		}
		tailStart := releaseTailStart(Point{path[previous][0], path[previous][1]}, Point{path[last][0], path[last][1]})
		x, y, convertErr := p.normalizedToAbsoluteInContext(ctx, tailStart.X, tailStart.Y)
		if convertErr != nil {
			_ = p.releasePointerRepeated(absPath[0][0], absPath[0][1])
			return convertErr
		}
		absPath = absPath[:previous+2]
		absPath[len(absPath)-1] = [2]int{x, y}
	}
	if err := waitForContext(ctx, time.Duration(options.HoldBeforeMs)*time.Millisecond); err != nil {
		_ = p.releasePointerRepeated(absPath[0][0], absPath[0][1])
		return err
	}
	motionDurationMs := options.DurationMs
	if controlledRelease && motionDurationMs < defaultSwipeSmoothMotionMinMs {
		motionDurationMs = defaultSwipeSmoothMotionMinMs
	}
	motionStarted := time.Now()
	x, y, err := p.moveAlongPathWithSteps(ctx, absPath, buttonByte, motionDurationMs, options.Steps, controlledRelease)
	if err != nil {
		_ = p.releasePointerRepeated(x, y)
		return err
	}
	motionFinished := time.Now()
	if controlledRelease {
		x, y, err = p.movePointerInterpolated(ctx, x, y, endpoint[0], endpoint[1], buttonByte, defaultSwipeReleaseTailMs)
	} else {
		err = waitForContext(ctx, time.Duration(options.HoldAfterMs)*time.Millisecond)
	}
	releaseStarted := time.Now()
	// Cancellation/write failure must release at the last successful position.
	releaseErr := p.releasePointerRepeated(x, y)
	logging.Infof("agent", "mnk", "swipe_release controlled=%t touchscreen=%t start_norm=(%.1f,%.1f) end_norm=(%.1f,%.1f) requested_motion_ms=%d motion_ms=%.1f tail_or_hold_ms=%.1f tail_error=%v release_error=%v",
		controlledRelease, p.touchscreen, start[0], start[1], path[len(path)-1][0], path[len(path)-1][1], options.DurationMs,
		float64(motionFinished.Sub(motionStarted))/float64(time.Millisecond), float64(releaseStarted.Sub(motionFinished))/float64(time.Millisecond), err, releaseErr)
	if err != nil {
		return err
	}
	return releaseErr
}

func (p *HIDProvider) moveAlongPathWithSteps(ctx context.Context, absPath [][2]int, buttonByte uint8, durationMs, steps int, smoothRelease bool) (int, int, error) {
	lastX, lastY := absPath[0][0], absPath[0][1]
	// Calculate total path length for timing distribution
	totalLength := pathLength(absPath)
	if totalLength == 0 {
		return lastX, lastY, ctx.Err()
	}
	motionStarted := time.Now()
	motionDuration := time.Duration(durationMs) * time.Millisecond
	completedLength := 0.0

	// Distribute steps proportionally across segments
	for i := 1; i < len(absPath); i++ {
		start := absPath[i-1]
		end := absPath[i]

		dx := float64(end[0] - start[0])
		dy := float64(end[1] - start[1])
		segmentLength := math.Sqrt(dx*dx + dy*dy)

		// Proportional step count and duration for this segment
		segmentSteps := int(math.Round(float64(steps) * segmentLength / totalLength))
		if segmentSteps < 1 {
			segmentSteps = 1
		}
		segmentDurationMs := int(math.Round(float64(durationMs) * segmentLength / totalLength))

		// Interpolate along this segment
		stepDelayMs := 0
		if segmentSteps > 0 {
			stepDelayMs = segmentDurationMs / segmentSteps
		}

		for step := 1; step <= segmentSteps; step++ {
			if err := ctx.Err(); err != nil {
				return lastX, lastY, err
			}
			progress := float64(step) / float64(segmentSteps)
			if smoothRelease {
				// Schedule every movement interval against one clock, including
				// the first step and segment boundaries, without rounding to ms.
				fraction := (completedLength + segmentLength*progress) / totalLength
				due := time.Duration(float64(motionDuration) * fraction)
				if i == len(absPath)-1 && step == segmentSteps {
					due = motionDuration
				}
				if err := waitForContext(ctx, time.Until(motionStarted.Add(due))); err != nil {
					return lastX, lastY, err
				}
			}
			if smoothRelease && i == len(absPath)-1 {
				// Quintic smoothstep: gently accelerate and brake; zero velocity
				// and acceleration at the ends of the main movement.
				progress = quinticSmoothStep(progress)
			}
			x := start[0] + int(math.Round(dx*progress))
			y := start[1] + int(math.Round(dy*progress))

			if err := p.movePointer(x, y, buttonByte); err != nil {
				return lastX, lastY, err
			}
			lastX, lastY = x, y

			if !smoothRelease && step < segmentSteps && stepDelayMs > 0 {
				if err := waitForContext(ctx, time.Duration(stepDelayMs)*time.Millisecond); err != nil {
					return lastX, lastY, err
				}
			}
		}
		completedLength += segmentLength
	}

	return lastX, lastY, nil
}

func pathLength(path [][2]int) float64 {
	total := 0.0
	for i := 1; i < len(path); i++ {
		dx := float64(path[i][0] - path[i-1][0])
		dy := float64(path[i][1] - path[i-1][1])
		total += math.Sqrt(dx*dx + dy*dy)
	}
	return total
}

// Keypress sends one or more keys simultaneously.
func (p *HIDProvider) Keypress(ctx context.Context, keys []string) error {
	if len(keys) == 0 {
		return InvalidArguments("keypress requires at least one key")
	}

	// Resolve keys into modifiers and key codes
	resolved, err := p.resolveKeys(keys)
	if err != nil {
		return err
	}

	// Check if this is an Android extension key
	if resolved.androidExtensionKey != "" {
		return runExtraKeysGate(p.gate, ctx, func() error {
			return p.tapAndroidExtension(resolved.androidExtensionKey, resolved.androidUsage)
		})
	}

	isolate := resolved.modifier != 0
	return runKeyboardGate(p.gate, ctx, isolate, func() error {
		return p.tapKeyboardChord(resolved.modifier, resolved.keys)
	})
}

// Move positions the pointer without pressing any button.
func (p *HIDProvider) Move(ctx context.Context, x, y float64) error {
	if err := p.rejectActiveDrag("mouse_move"); err != nil {
		return err
	}
	return runPointerGate(p.gate, ctx, func() error {
		if err := p.validateCoordinate(x, y); err != nil {
			return err
		}

		if p.touchscreen {
			return InvalidArguments("move is unsupported in direct-touch mode (touchscreen or touchpad have no hover); use touch_gesture")
		}

		absX, absY, err := p.normalizedToAbsoluteInContext(ctx, x, y)
		if err != nil {
			return err
		}

		return p.movePointer(absX, absY, 0)
	})
}

// PointerDown presses a mouse button at the event's current screen position.
func (p *HIDProvider) PointerDown(ctx context.Context, x, y float64, button string) error {
	if err := p.validateCoordinate(x, y); err != nil {
		return err
	}
	button = strings.ToLower(strings.TrimSpace(button))
	if err := validatePointerButton(button); err != nil {
		return err
	}
	if (p.touchscreen || p.touchpad) && button == ButtonMiddle {
		return InvalidArguments("middle button is unavailable in direct-touch mode")
	}
	p.dragMu.Lock()
	defer p.dragMu.Unlock()
	if p.livePointerActive || p.dragActive {
		return InvalidArguments("a remote pointer button is already down")
	}
	absX, absY, err := p.normalizedToAbsoluteInContext(ctx, x, y)
	if err != nil {
		return err
	}
	err = runPointerGate(p.gate, ctx, func() error {
		// Position the absolute cursor first so pressing at the same coordinate
		// does not turn the initial move into an unintended drag.
		if !p.touchscreen && !p.touchpad {
			if err := p.movePointer(absX, absY, 0); err != nil {
				return err
			}
		}
		// Mark before writing: even a partial/failed press needs cleanup.
		p.livePointerActive = true
		p.livePointerButton = button
		p.livePointerX, p.livePointerY = absX, absY
		if err := p.pressPointer(absX, absY, p.mouseButtonByte(button)); err != nil {
			return err
		}
		p.livePointerDownAt = time.Now()
		return nil
	})
	if err != nil && p.livePointerActive {
		cleanup, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = runPointerGate(p.gate, cleanup, func() error {
			if releaseErr := p.releasePointerRepeated(absX, absY); releaseErr != nil {
				return releaseErr
			}
			p.clearLivePointerLocked()
			return nil
		})
	}
	return err
}

// PointerMove forwards a native movement while retaining the active button.
func (p *HIDProvider) PointerMove(ctx context.Context, x, y float64) error {
	if err := p.validateCoordinate(x, y); err != nil {
		return err
	}
	p.dragMu.Lock()
	defer p.dragMu.Unlock()
	if !p.livePointerActive || p.livePinch {
		return InvalidArguments("remote pointer move requires a button to be down")
	}
	absX, absY, err := p.normalizedToAbsoluteInContext(ctx, x, y)
	if err != nil {
		return err
	}
	if err := runPointerGate(p.gate, ctx, func() error {
		return p.movePointer(absX, absY, p.mouseButtonByte(p.livePointerButton))
	}); err != nil {
		return err
	}
	p.livePointerX, p.livePointerY = absX, absY
	return nil
}

// PointerUp releases the currently pressed button at its final coordinate.
func (p *HIDProvider) PointerUp(ctx context.Context, x, y float64) error {
	if err := p.validateCoordinate(x, y); err != nil {
		return err
	}
	p.dragMu.Lock()
	defer p.dragMu.Unlock()
	if !p.livePointerActive || p.livePinch {
		return InvalidArguments("remote pointer up requires a button to be down")
	}
	absX, absY, err := p.normalizedToAbsoluteInContext(ctx, x, y)
	if err != nil {
		return err
	}
	// A digitizer has no secondary button. Its conventional context action is
	// a long press; absolute mouse profiles keep the real right-button bit.
	minimumHold := time.Duration(p.tapHoldMs) * time.Millisecond
	if (p.touchscreen || p.touchpad) && p.livePointerButton == ButtonRight {
		minimumHold = 600 * time.Millisecond
	}
	if err := runPointerGate(p.gate, ctx, func() error {
		// A BLE touchscreen has no USB polling interval. Keep the last
		// real movement velocity and send one release on the live path.
		// PointerCancel still performs recovery if the release fails.
		dev, _ := p.pointerDev.(*HIDDevice)
		liveBLE := p.touchscreen && !p.touchpad && dev != nil && dev.reportWriter != nil
		var moveErr error
		if !liveBLE || absX != p.livePointerX || absY != p.livePointerY {
			moveErr = p.movePointer(absX, absY, p.mouseButtonByte(p.livePointerButton))
			if moveErr == nil {
				p.livePointerX, p.livePointerY = absX, absY
			}
		}
		holdErr := waitForContext(ctx, time.Until(p.livePointerDownAt.Add(minimumHold)))
		var releaseErr error
		if liveBLE {
			releaseErr = p.movePointer(p.livePointerX, p.livePointerY, 0)
		} else {
			releaseErr = p.releasePointerRepeated(p.livePointerX, p.livePointerY)
		}
		if releaseErr == nil {
			p.clearLivePointerLocked()
		}
		if moveErr != nil {
			return moveErr
		}
		if holdErr != nil {
			return holdErr
		}
		return releaseErr
	}); err != nil {
		return err
	}
	p.clearLivePointerLocked()
	return nil
}

// PointerCancel releases at the last accepted position, including when the
// browser connection or page disappears while a button is held.
func (p *HIDProvider) PointerCancel(ctx context.Context) error {
	p.dragMu.Lock()
	defer p.dragMu.Unlock()
	if !p.livePointerActive {
		return nil
	}
	if p.livePinch {
		return p.releasePinchLocked(ctx)
	}
	if err := runPointerGate(p.gate, ctx, func() error {
		return p.releasePointerRepeated(p.livePointerX, p.livePointerY)
	}); err != nil {
		return err
	}
	p.clearLivePointerLocked()
	return nil
}

func (p *HIDProvider) clearLivePointerLocked() {
	p.livePointerActive = false
	p.livePointerButton = ""
	p.livePointerX, p.livePointerY = 0, 0
	p.livePinch = false
}

// Scroll sends wheel/scroll input.
func (p *HIDProvider) Scroll(ctx context.Context, scrollX, scrollY int) error {
	if err := p.rejectActiveDrag("mouse_scroll"); err != nil {
		return err
	}
	if scrollX != 0 {
		return InvalidArguments("horizontal scroll is unsupported by the absolute mouse HID descriptor; use scroll_y")
	}
	if p.touchscreen {
		return InvalidArguments("mouse_scroll is unsupported in direct-touch mode (touchscreen or touchpad); swipe with touch_gesture instead")
	}

	return runPointerGate(p.gate, ctx, func() error {
		// Absolute mouse mode: send wheel events
		if scrollY != 0 {
			if err := p.scrollPointer(scrollY); err != nil {
				return err
			}
		}

		return nil
	})
}

// ============================================================================
// Coordinate conversion and validation
// ============================================================================

func (p *HIDProvider) validateCoordinate(x, y float64) error {
	if math.IsNaN(x) || math.IsInf(x, 0) || math.IsNaN(y) || math.IsInf(y, 0) {
		return InvalidArguments("coordinates must be finite")
	}
	if x < 0 || x > 1000 || y < 0 || y > 1000 {
		return InvalidArgumentsf("coordinates must use the normalized 0-1000 scale, got x=%.2f y=%.2f", x, y)
	}
	return nil
}

func (p *HIDProvider) normalizedToAbsolute(x, y float64) (int, int, error) {
	return p.normalizedToAbsoluteInContext(context.Background(), x, y)
}

func (p *HIDProvider) normalizedToAbsoluteInContext(ctx context.Context, x, y float64) (int, int, error) {
	// Handles active_area for de-blackbarring and touchscreen vs absolute mode
	if math.IsNaN(x) || math.IsInf(x, 0) || math.IsNaN(y) || math.IsInf(y, 0) {
		return 0, 0, InvalidArguments("coordinates must be finite")
	}
	if x < 0 || x > 1000 || y < 0 || y > 1000 {
		return 0, 0, InvalidArgumentsf("coordinates must use the normalized 0-1000 scale, got x=%.2f y=%.2f", x, y)
	}

	// The touchpad's logical range covers the phone screen itself, not the
	// HDMI frame, so black bars around the mirrored phone do not matter.
	mapping, pinned := ctx.Value(coordinateMappingKey{}).(CoordinateMapping)
	if p.touchpad {
		turn := p.TouchpadTurn()
		if pinned && mapping.TouchpadTurn != nil {
			turn = *mapping.TouchpadTurn
		}
		px, py := turn.ToPanel(x, y)
		return TouchpadPoint(px, py)
	}

	// A remote gesture uses its displayed frame throughout, even if a
	// concurrent screenshot replaces the shared calibration during a hold.
	width, height, active := mapping.Width, mapping.Height, mapping.Active
	if !pinned && p.screenState != nil {
		var age time.Duration
		var ok bool
		width, height, active, age, ok = p.screenState.ActiveAreaWithAge()
		if !ok || age >= screenDimensionsStaleAfter {
			active.Valid = false
		}
	}
	if active.Valid && width > 0 && height > 0 {
		activePixelX := (clampFloat(x, 0, 1000) / 1000.0) * float64(active.Width-1)
		activePixelY := (clampFloat(y, 0, 1000) / 1000.0) * float64(active.Height-1)

		if p.touchscreen {
			// Touchscreen mode: project to active_area, then scale against full frame
			fullFramePixelX := float64(active.X) + activePixelX
			fullFramePixelY := float64(active.Y) + activePixelY
			absX := scalePixelToAbsolute(fullFramePixelX, width)
			absY := scalePixelToAbsolute(fullFramePixelY, height)
			return absX, absY, nil
		}

		// Absolute mouse mode: scale within active_area coordinate system
		absX := activeLocalAxisToAbsolute(activePixelX, active.X, active.Width, width)
		absY := activeLocalAxisToAbsolute(activePixelY, active.Y, active.Height, height)
		return absX, absY, nil
	}

	// Fallback: simple linear mapping
	absX, absY := NormalizedToAbsolutePoint(x, y)
	return absX, absY, nil
}

// NormalizedToAbsolutePoint maps a normalized 0-1000 point linearly onto the
// whole HID absolute surface, ignoring active_area. HIDProvider uses it when no
// fresh active_area is known.
func NormalizedToAbsolutePoint(x, y float64) (int, int) {
	absX := int(math.Round(clampFloat(x, 0, 1000) / 1000.0 * AbsMouseMaxPos))
	absY := int(math.Round(clampFloat(y, 0, 1000) / 1000.0 * AbsMouseMaxPos))
	return absX, absY
}

const nearlyFullSourceAxisRatio = 0.9

func activeLocalAxisToAbsolute(local float64, activeStart, activeSize, sourceSize int) int {
	if activeSize <= 0 || sourceSize <= 0 {
		return 0
	}
	// If active area covers nearly the whole source, preserve offset to cancel jitter
	if float64(activeSize)/float64(sourceSize) >= nearlyFullSourceAxisRatio {
		return scalePixelToAbsolute(float64(activeStart)+local, sourceSize)
	}
	return scalePixelToAbsolute(local, activeSize)
}

func scalePixelToAbsolute(value float64, size int) int {
	if size <= 1 {
		return 0
	}
	maxPixel := float64(size - 1)
	clamped := clampFloat(value, 0, maxPixel)
	return int(math.Round((clamped / maxPixel) * AbsMouseMaxPos))
}

func clampFloat(value, min, max float64) float64 {
	if value < min {
		return min
	}
	if value > max {
		return max
	}
	return value
}

func (p *HIDProvider) mouseButtonByte(button string) uint8 {
	normalized := strings.ToLower(strings.TrimSpace(button))
	switch normalized {
	case "right":
		return 0x02
	case "middle":
		return 0x04
	default:
		return 0x01 // left
	}
}

// ============================================================================
// Pointer operations (touchscreen and absolute mouse)
// ============================================================================

func (p *HIDProvider) settlePointer(x, y int) error {
	// Move cursor and wait for animation to complete (absolute mouse mode only)
	if err := p.movePointer(x, y, 0); err != nil {
		return err
	}
	time.Sleep(time.Duration(p.cursorSettleMs) * time.Millisecond)
	return nil
}

func (p *HIDProvider) pressPointer(x, y int, button uint8) error {
	return p.movePointer(x, y, button)
}

func (p *HIDProvider) releasePointerRepeated(x, y int) error {
	// Repeat release multiple times for touchscreen USB polling workaround
	var firstErr error
	released := false
	for i := 0; i < p.releaseRepeatCount; i++ {
		if err := p.movePointer(x, y, 0); err != nil {
			if firstErr == nil {
				firstErr = err
			}
		} else {
			released = true
		}
		if i < p.releaseRepeatCount-1 {
			time.Sleep(time.Duration(p.releaseRepeatDelayMs) * time.Millisecond)
		}
	}
	if released {
		return nil
	}
	return firstErr
}

func (p *HIDProvider) movePointer(x, y int, buttons uint8) error {
	if p.touchpad {
		return p.writeTouchpadReport(x, y, buttons != 0)
	}
	if p.touchscreen {
		return p.writeTouchscreenReport(x, y, buttons != 0)
	}
	return p.writeAbsMouseReport(x, y, buttons, 0)
}

func (p *HIDProvider) scrollPointer(delta int) error {
	if p.touchscreen {
		return nil // Scroll not supported in touchscreen mode
	}
	if delta == 0 {
		return nil
	}
	if delta < -127 {
		delta = -127
	} else if delta > 127 {
		delta = 127
	}

	// Get current position
	x, y := p.getCurrentPosition()
	return p.writeAbsMouseReport(x, y, 0, int8(delta))
}

func (p *HIDProvider) getCurrentPosition() (int, int) {
	if p.pointerState != nil {
		if x, y, ok := p.pointerState.Current(); ok {
			return x, y
		}
	}
	if p.touchpad {
		return TouchpadMaxX / 2, TouchpadMaxY / 2
	}
	return AbsMouseMaxPos / 2, AbsMouseMaxPos / 2
}

// ============================================================================
// HID report writing
// ============================================================================

func writeDevice(dev Device, report []byte) error {
	if dev == nil {
		return ModuleUnavailable("hid device is not configured")
	}
	return dev.Write(report)
}

// AbsMouseReport encodes a 6-byte absolute mouse report
// [buttons, x_lo, x_hi, y_lo, y_hi, wheel] and returns the clamped position
// the report moves the pointer to.
func AbsMouseReport(x, y int, buttons uint8, wheel int8) (report []byte, absX, absY int) {
	clampedX := clampUint16(x, AbsMouseMaxPos)
	clampedY := clampUint16(y, AbsMouseMaxPos)

	report = make([]byte, 6)
	report[0] = buttons
	binary.LittleEndian.PutUint16(report[1:3], clampedX)
	binary.LittleEndian.PutUint16(report[3:5], clampedY)
	report[5] = uint8(wheel)
	return report, int(clampedX), int(clampedY)
}

// TouchpadTurn says how the phone's panel is turned against the upright
// mirrored picture. iOS reads the touchpad in panel coordinates, like a finger
// on the glass, so in landscape a point chosen on the upright screenshot must
// be turned back before it is sent. Measured on an iPhone with Zoom on: one
// landscape direction lands a sent (x, y) at (1000-y, x), the other at
// (y, 1000-x); portrait is the identity.
type TouchpadTurn int

const (
	// TouchpadUpright sends coordinates unchanged (portrait).
	TouchpadUpright TouchpadTurn = iota
	// TouchpadTurnedLeft is the landscape direction where a sent (x, y)
	// lands at (1000-y, x).
	TouchpadTurnedLeft
	// TouchpadTurnedRight is the landscape direction where a sent (x, y)
	// lands at (y, 1000-x).
	TouchpadTurnedRight
)

func (t TouchpadTurn) String() string {
	switch t {
	case TouchpadTurnedLeft:
		return "turned_left"
	case TouchpadTurnedRight:
		return "turned_right"
	default:
		return "upright"
	}
}

// ToPanel returns the point to send so that it lands at (x, y) on the
// upright picture.
func (t TouchpadTurn) ToPanel(x, y float64) (float64, float64) {
	switch t {
	case TouchpadTurnedLeft:
		return y, 1000 - x
	case TouchpadTurnedRight:
		return 1000 - y, x
	default:
		return x, y
	}
}

// SetTouchpadTurn sets how later touchpad input is turned.
func (p *HIDProvider) SetTouchpadTurn(turn TouchpadTurn) {
	p.touchpadTurnMu.Lock()
	p.touchpadTurn = turn
	p.touchpadTurnMu.Unlock()
}

// TouchpadTurn reports how touchpad input is currently turned.
func (p *HIDProvider) TouchpadTurn() TouchpadTurn {
	p.touchpadTurnMu.Lock()
	defer p.touchpadTurnMu.Unlock()
	return p.touchpadTurn
}

// IsTouchpad reports whether this HID provider uses the iOS touchpad profile.
// Ordinary mouse/touchscreen providers also expose the direction methods.
func (p *HIDProvider) IsTouchpad() bool { return p.touchpad }

// TouchpadTurnProvider is implemented by providers whose pointer is the iOS
// touchpad.
type TouchpadTurnProvider interface {
	SetTouchpadTurn(TouchpadTurn)
	TouchpadTurn() TouchpadTurn
	// HoldTouch presses at a normalized point, runs during while the contact
	// is down, then releases. It is a tap with a caller-controlled hold.
	HoldTouch(ctx context.Context, x, y float64, during func() error) error
}

// HoldTouch presses at (x, y), runs during with the contact held, and always
// releases afterwards.
func (p *HIDProvider) HoldTouch(ctx context.Context, x, y float64, during func() error) error {
	if err := p.rejectActiveDrag("hold touch"); err != nil {
		return err
	}
	if err := p.validateCoordinate(x, y); err != nil {
		return err
	}
	absX, absY, err := p.normalizedToAbsoluteInContext(ctx, x, y)
	if err != nil {
		return err
	}
	return runPointerGate(p.gate, ctx, func() error {
		if err := p.pressPointer(absX, absY, p.mouseButtonByte(ButtonLeft)); err != nil {
			return err
		}
		duringErr := during()
		if releaseErr := p.releasePointerRepeated(absX, absY); releaseErr != nil && duringErr == nil {
			return releaseErr
		}
		return duringErr
	})
}

// TouchpadMaxX and TouchpadMaxY are the touchpad's logical maxima. iOS maps
// them onto the phone screen in its current orientation.
const (
	TouchpadMaxX = 1919
	TouchpadMaxY = 1079
)

// TouchpadPoint maps a normalized 0-1000 point onto the touchpad surface.
func TouchpadPoint(x, y float64) (int, int, error) {
	absX := int(math.Round(clampFloat(x, 0, 1000) / 1000.0 * TouchpadMaxX))
	absY := int(math.Round(clampFloat(y, 0, 1000) / 1000.0 * TouchpadMaxY))
	return absX, absY, nil
}

// TouchpadReport encodes a 12-byte digitizer touchpad report:
// [0x05, scan_lo, scan_hi, buttons, finger1(4), finger2(4)]. Each finger is
// [tip|confidence<<1|contact_id<<2, then X (12 bits) | Y (12 bits) << 12,
// little endian]. Only finger 1 is used; finger 2 stays lifted. scan is the
// scan time in 100 microsecond units.
func TouchpadReport(x, y int, touching bool, scan uint16) (report []byte, absX, absY int) {
	clampedX := int(clampUint16(x, TouchpadMaxX))
	clampedY := int(clampUint16(y, TouchpadMaxY))
	report = make([]byte, 12)
	report[0] = 0x05
	binary.LittleEndian.PutUint16(report[1:3], scan)
	if touching {
		report[4] = 0x03 // tip switch + confidence, contact id 0
	}
	packed := uint32(clampedX) | uint32(clampedY)<<12
	report[5] = byte(packed)
	report[6] = byte(packed >> 8)
	report[7] = byte(packed >> 16)
	report[8] = 1 << 2 // finger 2: contact id 1, lifted
	return report, clampedX, clampedY
}

// TouchscreenReport encodes a 6-byte single-contact touch report
// [flags, contact_id, x_lo, x_hi, y_lo, y_hi] and returns the clamped contact
// position. flags: bit0=tip switch (touching), bit1=in range.
func TouchscreenReport(x, y int, touching bool) (report []byte, absX, absY int) {
	clampedX := clampUint16(x, AbsMouseMaxPos)
	clampedY := clampUint16(y, AbsMouseMaxPos)

	report = make([]byte, 6)
	if touching {
		report[0] = 0x03 // tip switch + in range
	}
	report[1] = 0x01 // contact_id
	binary.LittleEndian.PutUint16(report[2:4], clampedX)
	binary.LittleEndian.PutUint16(report[4:6], clampedY)
	return report, int(clampedX), int(clampedY)
}

func (p *HIDProvider) writeAbsMouseReport(x, y int, buttons uint8, wheel int8) error {
	report, absX, absY := AbsMouseReport(x, y, buttons, wheel)

	// Update state after successful write
	if err := writeDevice(p.pointerDev, report); err != nil {
		return err
	}

	if p.pointerState != nil {
		p.pointerState.Update(absX, absY)
	}
	return nil
}

func (p *HIDProvider) writeTouchpadReport(x, y int, touching bool) error {
	scan := uint16(time.Since(p.touchpadStart) / (100 * time.Microsecond))
	report, absX, absY := TouchpadReport(x, y, touching, scan)
	if err := writeDevice(p.pointerDev, report); err != nil {
		return err
	}
	if p.pointerState != nil {
		p.pointerState.Update(absX, absY)
	}
	return nil
}

func (p *HIDProvider) writeTouchscreenReport(x, y int, touching bool) error {
	report, absX, absY := TouchscreenReport(x, y, touching)

	// Update state after successful write
	if err := writeDevice(p.pointerDev, report); err != nil {
		return err
	}

	if p.pointerState != nil {
		p.pointerState.Update(absX, absY)
	}
	return nil
}

func clampUint16(val, max int) uint16 {
	if val < 0 {
		return 0
	}
	if val > max {
		return uint16(max)
	}
	return uint16(val)
}

// ============================================================================
// Keyboard operations
// ============================================================================

type resolvedKeys struct {
	modifier            uint8
	keys                []uint8
	androidExtensionKey string
	androidUsage        uint16
}

// ResolveKeypressKeys validates and expands keyboard_tap / Keypress key names
// (including Android KEYCODE_* aliases) without requiring a configured device.
// layout selects physical HID usages for letter/symbol taps (qwerty/azerty/qwertz).
func ResolveKeypressKeys(keys []string, layout string) (*resolvedKeys, error) {
	resolved := &resolvedKeys{keys: make([]uint8, 0, 6)}
	androidKeys := make([]string, 0, 1)

	for _, key := range keys {
		normalized := strings.ToLower(strings.TrimSpace(key))
		if normalized == "" {
			continue
		}

		if alias, ok := androidKeyboardTapAliases[normalized]; ok {
			if alias.UnsupportedReason != "" {
				return nil, InvalidArgumentsf("android-only key %q (keycode %d) is not supported by keyboard_tap: %s", normalized, alias.Keycode, alias.UnsupportedReason)
			}
			normalized = alias.Replacement
		}

		if usage, ok := androidExtensionUsageMap[normalized]; ok {
			androidKeys = append(androidKeys, normalized)
			resolved.androidUsage = usage
			continue
		}

		if mod, ok := hidModifierMap[normalized]; ok {
			resolved.modifier |= mod
			continue
		}

		if stroke, ok := keyboardLayoutTapKeyStroke(layout, normalized); ok {
			resolved.modifier |= stroke.Modifier
			resolved.keys = append(resolved.keys, stroke.Usage)
			continue
		}

		return nil, InvalidArgumentsf("unknown key: %q", normalized)
	}

	if len(androidKeys) > 1 {
		return nil, InvalidArgumentsf("keypress supports one Android extension key at a time, got %v", androidKeys)
	}
	if len(androidKeys) == 1 {
		if len(resolved.keys) > 0 || resolved.modifier != 0 {
			return nil, InvalidArgumentsf("Android extension key %q cannot be combined with standard keyboard keys or modifiers", androidKeys[0])
		}
		resolved.androidExtensionKey = androidKeys[0]
		return resolved, nil
	}

	if len(resolved.keys) == 0 && resolved.modifier == 0 {
		return nil, InvalidArguments("at least one key or modifier is required")
	}
	if len(resolved.keys) > 6 {
		return nil, InvalidArguments("keypress supports at most 6 simultaneous keys")
	}

	return resolved, nil
}

func (p *HIDProvider) resolveKeys(keys []string) (*resolvedKeys, error) {
	layout := ""
	if p != nil {
		layout = p.keyboardLayout
	}
	return ResolveKeypressKeys(keys, layout)
}

func (p *HIDProvider) androidExtensionPressReport(key string, usage uint16) ([]byte, error) {
	// Touchscreen gadgets accept standard Consumer Control usage LE reports.
	if p != nil && p.touchscreen && !p.touchpad {
		return []byte{byte(usage), byte(usage >> 8)}, nil
	}
	// Absolute pointer-mode hid.usb2 uses a packed bitfield report and only
	// exposes a media/volume/brightness/screenshot subset.
	report, ok := absolutePointerModeExtensionReports[key]
	if !ok {
		return nil, InvalidArgumentsf("android extension key is unavailable in the configured pointer mode: %q requires hid.pointer_mode=\"touchscreen\"; the iOS touchpad and absolute pointer modes only expose these hid.usb2 keys: %s", key, AbsolutePointerModeExtensionKeyList)
	}
	return []byte{byte(report), byte(report >> 8)}, nil
}

func (p *HIDProvider) tapAndroidExtension(key string, usage uint16) error {
	if p.androidKeyboardDev == nil {
		return ModuleUnavailablef("android extension keyboard device is not configured; ensure hid.android_keyboard_device exists to use %s", key)
	}

	report, err := p.androidExtensionPressReport(key, usage)
	if err != nil {
		return err
	}

	if err := writeDevice(p.androidKeyboardDev, report); err != nil {
		return err
	}

	holdMs := p.keyboardTapHoldMs
	time.Sleep(time.Duration(holdMs) * time.Millisecond)

	return writeDevice(p.androidKeyboardDev, []byte{0x00, 0x00})
}

func (p *HIDProvider) tapKeyboardChord(modifier uint8, keys []uint8) error {
	// 8-byte HID boot keyboard report: [modifier, reserved, key1..key6]
	report := make([]byte, 8)
	report[0] = modifier
	for i := 0; i < len(keys) && i < 6; i++ {
		report[2+i] = keys[i]
	}

	// Press
	if err := writeDevice(p.keyboardDev, report); err != nil {
		return err
	}

	// Hold (longer for modifier chords)
	holdMs := p.keyboardTapHoldMs
	if modifier != 0 {
		holdMs = p.keyboardModifierHoldMs
	}
	time.Sleep(time.Duration(holdMs) * time.Millisecond)

	// Release (all zeros)
	return writeDevice(p.keyboardDev, make([]byte, 8))
}

// Close releases cached file descriptors after the owning tool generation drains.
func (p *HIDProvider) Close() {
	for _, device := range []Device{p.pointerDev, p.keyboardDev, p.androidKeyboardDev} {
		if closer, ok := device.(interface{ Close() }); ok {
			closer.Close()
		}
	}
}

// A drag may intentionally span HTTP requests. Keep its device generation
// alive until the user completes it instead of abandoning a pressed contact.
func (p *HIDProvider) CheckConfigReload() error {
	p.dragMu.Lock()
	defer p.dragMu.Unlock()
	if p.livePointerActive {
		return fmt.Errorf("wait for live pointer release recovery before applying input configuration")
	}
	if p.dragActive {
		return fmt.Errorf("finish drag_release before applying input configuration")
	}
	return nil
}

// PointerRightClickMode describes the secondary-button behavior of this profile.
func (p *HIDProvider) PointerRightClickMode() string {
	if p.touchscreen || p.touchpad {
		return "long_press"
	}
	return "native"
}
