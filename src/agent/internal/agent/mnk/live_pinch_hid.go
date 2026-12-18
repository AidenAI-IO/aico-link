package mnk

import (
	"context"
	"encoding/binary"
	"time"
)

func (p *HIDProvider) SupportsLivePinch() bool {
	if p.touchpad {
		return true
	}
	device, ok := p.pointerDev.(interface{ SupportsTwoTouch() bool })
	return p.touchscreen && ok && device.SupportsTwoTouch()
}

// TouchscreenPairReport puts both contacts and their count in one USB frame.
// IDs stay 1 and 2 through the gesture; UP preserves the final coordinates.
func TouchscreenPairReport(points [2][2]int, count int) []byte {
	report := make([]byte, 13)
	for index, point := range points {
		offset := index * 6
		if index < count {
			report[offset] = 3
		}
		report[offset+1] = byte(index + 1)
		binary.LittleEndian.PutUint16(report[offset+2:], clampUint16(point[0], AbsMouseMaxPos))
		binary.LittleEndian.PutUint16(report[offset+4:], clampUint16(point[1], AbsMouseMaxPos))
	}
	report[12] = byte(count)
	return report
}

func touchpadPairReport(points [2][2]int, touching bool, scan uint16) []byte {
	report, _, _ := TouchpadReport(points[0][0], points[0][1], touching, scan)
	if touching {
		report[8] |= 3
	}
	x := uint32(clampUint16(points[1][0], TouchpadMaxX))
	y := uint32(clampUint16(points[1][1], TouchpadMaxY))
	packed := x | y<<12
	report[9], report[10], report[11] = byte(packed), byte(packed>>8), byte(packed>>16)
	return report
}

func (p *HIDProvider) pinchCoordinates(ctx context.Context, points [2]Point) (result [2][2]int, err error) {
	if err = validatePinchPoints(points); err != nil {
		return result, err
	}
	for index, point := range points {
		result[index][0], result[index][1], err = p.normalizedToAbsoluteInContext(ctx, point.X, point.Y)
		if err != nil {
			return result, err
		}
	}
	return result, nil
}

func (p *HIDProvider) writePinchLocked(points [2][2]int, touching bool) error {
	count := 0
	if touching {
		count = 2
	}
	report := TouchscreenPairReport(points, count)
	if p.touchpad {
		report = touchpadPairReport(points, touching, uint16(time.Since(p.touchpadStart)/(100*time.Microsecond)))
	}
	return writeDevice(p.pointerDev, report)
}

func (p *HIDProvider) PinchDown(ctx context.Context, points [2]Point) error {
	if !p.SupportsLivePinch() {
		return ModuleUnavailable("two-finger input requires a two-contact HID descriptor")
	}
	positions, err := p.pinchCoordinates(ctx, points)
	if err != nil {
		return err
	}
	p.dragMu.Lock()
	defer p.dragMu.Unlock()
	if p.livePointerActive || p.dragActive {
		return InvalidArguments("another pointer contact is already active")
	}
	return runPointerGate(p.gate, ctx, func() error {
		// Ownership precedes the write so a partial failure still releases both.
		p.livePointerActive, p.livePinch = true, true
		p.livePointerDownAt = time.Now()
		p.livePinchPoints = positions
		return p.writePinchLocked(positions, true)
	})
}

func (p *HIDProvider) PinchMove(ctx context.Context, points [2]Point) error {
	positions, err := p.pinchCoordinates(ctx, points)
	if err != nil {
		return err
	}
	p.dragMu.Lock()
	defer p.dragMu.Unlock()
	if !p.livePointerActive || !p.livePinch {
		return InvalidArguments("two-finger move requires an active pinch")
	}
	// Retain the attempted position even after a partial write for cleanup.
	p.livePinchPoints = positions
	return runPointerGate(p.gate, ctx, func() error { return p.writePinchLocked(positions, true) })
}

func (p *HIDProvider) PinchUp(ctx context.Context, points [2]Point) error {
	if err := p.PinchMove(ctx, points); err != nil {
		return err
	}
	p.dragMu.Lock()
	defer p.dragMu.Unlock()
	return p.releasePinchLocked(ctx)
}

// Caller holds dragMu. A failed release retains ownership for runtime recovery.
func (p *HIDProvider) releasePinchLocked(ctx context.Context) error {
	err := runPointerGate(p.gate, ctx, func() error {
		var first error
		released := false
		for i := 0; i < p.releaseRepeatCount; i++ {
			if err := p.writePinchLocked(p.livePinchPoints, false); err != nil {
				if first == nil {
					first = err
				}
			} else {
				released = true
			}
			if i+1 < p.releaseRepeatCount {
				if err := waitForContext(ctx, time.Duration(p.releaseRepeatDelayMs)*time.Millisecond); err != nil && !released {
					return err
				}
			}
		}
		if released {
			return nil
		}
		return first
	})
	if err == nil {
		p.clearLivePointerLocked()
	}
	return err
}
