package mnk

import (
	"context"
	"errors"
	"strings"
	"time"
)

// ADB pinch requires a writable Protocol B device with at least two slots.
// Android's shell input motionevent fallback cannot create two real contacts.
func (p *ADBProvider) SupportsLivePinch() bool { return true }

func appendADBPinch(script *strings.Builder, device adbTouchDevice, points [2]Point, phase string, tracking int) {
	if phase == "down" && device.hasBtnTouch {
		appendADBEvent(script, device.path, adbEventKey, adbBtnTouch, 1)
	}
	for index, point := range points {
		appendADBEvent(script, device.path, adbEventAbs, adbAbsMtSlot, device.slotMin+index)
		if phase == "up" {
			appendADBEvent(script, device.path, adbEventAbs, adbAbsMtTrackingID, -1)
			continue
		}
		if phase == "down" {
			appendADBEvent(script, device.path, adbEventAbs, adbAbsMtTrackingID, tracking+index)
			if device.hasToolType {
				appendADBEvent(script, device.path, adbEventAbs, adbAbsMtToolType, 0)
			}
			if device.hasTouchMajor {
				appendADBEvent(script, device.path, adbEventAbs, adbAbsMtTouchMajor, 1)
			}
			if device.hasPressure {
				appendADBEvent(script, device.path, adbEventAbs, adbAbsMtPressure, 1)
			}
		}
		x, y := adbTouchPointToDevice(device, point)
		appendADBEvent(script, device.path, adbEventAbs, adbAbsMtPositionX, x)
		appendADBEvent(script, device.path, adbEventAbs, adbAbsMtPositionY, y)
	}
	if phase == "up" && device.hasBtnTouch {
		appendADBEvent(script, device.path, adbEventKey, adbBtnTouch, 0)
	}
	appendADBEvent(script, device.path, adbEventSyn, adbSynReport, 0)
}

func (p *ADBProvider) PinchDown(ctx context.Context, points [2]Point) error {
	if err := validatePinchPoints(points); err != nil {
		return err
	}
	p.touchMu.Lock()
	defer p.touchMu.Unlock()
	if p.dragActive || p.livePointerActive {
		return InvalidArguments("another pointer contact is already active")
	}
	if time.Now().Before(p.rawTouchBlockedTil) {
		return ModuleUnavailable("two-finger input requires writable Android multitouch events")
	}
	device, instance, err := p.adbLiveTouchDevice(ctx)
	if err != nil {
		return err
	}
	if instance == "" || !device.protocolB || device.slotMax-device.slotMin < 1 {
		return ModuleUnavailable("two-finger input requires an Android Protocol B touchscreen with two slots")
	}
	p.nextTrackingID += 2
	if p.nextTrackingID < 2 || p.nextTrackingID > 65534 {
		p.nextTrackingID = 2
	}
	p.livePointerActive, p.livePointerRaw, p.livePinch = true, true, true
	p.livePointerDevice, p.livePointerInstance = device, instance
	p.livePointerDownAt = time.Now()
	var script strings.Builder
	script.WriteString("set -e\n")
	appendADBPinch(&script, device, points, "down", p.nextTrackingID)
	err = p.writeLiveRawPointer(ctx, script.String())
	if errors.Is(err, errADBPointerNotOpened) || errors.Is(err, errADBPointerSetup) || errors.Is(err, errADBPointerReplaced) {
		p.clearLivePointerLocked()
	}
	// Every other failure may have created either contact. The connection owner
	// calls PointerCancel, which lifts both on the verified device generation.
	return err
}

func (p *ADBProvider) PinchMove(ctx context.Context, points [2]Point) error {
	if err := validatePinchPoints(points); err != nil {
		return err
	}
	p.touchMu.Lock()
	defer p.touchMu.Unlock()
	if !p.livePointerActive || !p.livePinch {
		return InvalidArguments("two-finger move requires an active pinch")
	}
	var script strings.Builder
	script.WriteString("set -e\n")
	appendADBPinch(&script, p.livePointerDevice, points, "move", 0)
	return p.writeLiveRawPointer(ctx, script.String())
}

func (p *ADBProvider) PinchUp(ctx context.Context, points [2]Point) error {
	if err := p.PinchMove(ctx, points); err != nil {
		return err
	}
	return p.PointerCancel(ctx)
}
