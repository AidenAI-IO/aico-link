package mnk

import (
	"aico-agent/internal/agent/screen"
	"bytes"
	"context"
	"encoding/binary"
	"math"
	"strings"
	"testing"
	"time"
)

func TestDragActivationPointMovesExactlyTwoHundredWithinBounds(t *testing.T) {
	const wantDistance = 200.0
	if dragStartMoveDistance != wantDistance {
		t.Fatalf("dragStartMoveDistance = %.2f, want %.2f", dragStartMoveDistance, wantDistance)
	}
	if dragStartMoveSpeed != 500 {
		t.Fatalf("dragStartMoveSpeed = %.2f, want 500", dragStartMoveSpeed)
	}
	if dragStartMoveDurationMs != 400 {
		t.Fatalf("dragStartMoveDurationMs = %d, want 400", dragStartMoveDurationMs)
	}
	for _, start := range []Point{
		{X: 500, Y: 500},
		{X: 0, Y: 0},
		{X: 1000, Y: 500},
		{X: 500, Y: 1000},
		{X: 17, Y: 983},
	} {
		activation := dragActivationPoint(start)
		distance := math.Hypot(activation.X-start.X, activation.Y-start.Y)
		if distance != wantDistance {
			t.Errorf("dragActivationPoint(%+v) = %+v, distance %.2f; want %.2f", start, activation, distance, wantDistance)
		}
		if activation.X < 0 || activation.X > 1000 || activation.Y < 0 || activation.Y > 1000 {
			t.Errorf("dragActivationPoint(%+v) = %+v, want coordinates in [0,1000]", start, activation)
		}
		if activation.X != start.X && activation.Y != start.Y {
			t.Errorf("dragActivationPoint(%+v) = %+v, want movement on one axis", start, activation)
		}
	}
}

func TestHIDProviderDragStartInterpolatesActivationMoveWithoutRelease(t *testing.T) {
	pointer := &layoutCaptureDevice{}
	provider := NewHIDProvider(pointer, nil, nil, nil, true, "qwerty", nil)
	provider.swipeSteps = 4

	if err := provider.DragStart(context.Background(), 600, 115, ButtonLeft); err != nil {
		t.Fatalf("DragStart() error = %v", err)
	}

	reports := pointer.bytes()
	const reportSize = 6
	if got, want := len(reports), (1+provider.swipeSteps)*reportSize; got != want {
		t.Fatalf("DragStart() wrote %d bytes, want %d", got, want)
	}

	startX, startY, err := provider.normalizedToAbsolute(600, 115)
	if err != nil {
		t.Fatalf("normalized start: %v", err)
	}
	activation := dragActivationPoint(Point{X: 600, Y: 115})
	endX, endY, err := provider.normalizedToAbsolute(activation.X, activation.Y)
	if err != nil {
		t.Fatalf("normalized activation point: %v", err)
	}

	previousY := -1
	for offset := 0; offset < len(reports); offset += reportSize {
		report := reports[offset : offset+reportSize]
		if report[0]&0x03 != 0x03 {
			t.Fatalf("report %d flags = %#x, want contact held", offset/reportSize, report[0])
		}
		x := int(binary.LittleEndian.Uint16(report[2:4]))
		y := int(binary.LittleEndian.Uint16(report[4:6]))
		if x != startX {
			t.Fatalf("report %d x = %d, want %d", offset/reportSize, x, startX)
		}
		if offset == 0 && y != startY {
			t.Fatalf("initial y = %d, want %d", y, startY)
		}
		if previousY >= 0 && y <= previousY {
			t.Fatalf("report %d y = %d, want greater than previous %d", offset/reportSize, y, previousY)
		}
		previousY = y
	}
	if gotX := int(binary.LittleEndian.Uint16(reports[len(reports)-4 : len(reports)-2])); gotX != endX {
		t.Fatalf("final x = %d, want %d", gotX, endX)
	}
	if gotY := int(binary.LittleEndian.Uint16(reports[len(reports)-2:])); gotY != endY {
		t.Fatalf("final y = %d, want %d", gotY, endY)
	}
	if !provider.dragActive {
		t.Fatal("DragStart() did not preserve active contact state")
	}
}

func TestHIDProviderDragStartCancellationReleasesAtLastActivationPosition(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	pointer := &cancelAfterWritesDevice{cancel: cancel, cancelAt: 2}
	provider := NewHIDProvider(pointer, nil, nil, nil, true, "qwerty", nil)
	provider.swipeSteps = 4

	err := provider.DragStart(ctx, 600, 115, ButtonLeft)
	if err != context.Canceled {
		t.Fatalf("DragStart() error = %v, want context canceled", err)
	}

	reports := pointer.bytes()
	const reportSize = 6
	wantReports := 2 + provider.releaseRepeatCount // press, first move, repeated cleanup releases
	if got := len(reports) / reportSize; got != wantReports {
		t.Fatalf("DragStart() reports = %d, want %d", got, wantReports)
	}
	lastMove := reports[reportSize : 2*reportSize]
	wantX := binary.LittleEndian.Uint16(lastMove[2:4])
	wantY := binary.LittleEndian.Uint16(lastMove[4:6])
	for offset := 2 * reportSize; offset < len(reports); offset += reportSize {
		release := reports[offset : offset+reportSize]
		if release[0]&0x03 != 0 {
			t.Fatalf("cleanup report %d flags = %#x, want contact released", offset/reportSize, release[0])
		}
		if gotX := binary.LittleEndian.Uint16(release[2:4]); gotX != wantX {
			t.Fatalf("cleanup report %d x = %d, want last emitted x %d", offset/reportSize, gotX, wantX)
		}
		if gotY := binary.LittleEndian.Uint16(release[4:6]); gotY != wantY {
			t.Fatalf("cleanup report %d y = %d, want last emitted y %d", offset/reportSize, gotY, wantY)
		}
	}
	if provider.dragActive {
		t.Fatal("DragStart() left drag active after successful cancellation cleanup")
	}
}

type cancelAfterWritesDevice struct {
	layoutCaptureDevice
	cancel   context.CancelFunc
	cancelAt int
	writes   int
}

func (d *cancelAfterWritesDevice) Write(report []byte) error {
	if err := d.layoutCaptureDevice.Write(report); err != nil {
		return err
	}
	d.writes++
	if d.writes == d.cancelAt {
		d.cancel()
	}
	return nil
}

func TestHIDProviderRejectsHorizontalScroll(t *testing.T) {
	pointer := &layoutCaptureDevice{}
	provider := NewHIDProvider(pointer, nil, nil, nil, false, "qwerty", nil)

	err := provider.Scroll(context.Background(), 3, 0)
	if got := AsError(err); got == nil || got.Kind != ErrInvalidArguments {
		t.Fatalf("Scroll() error = %v, want invalid arguments", err)
	}
	if report := pointer.bytes(); len(report) != 0 {
		t.Fatalf("report length = %d, want 0", len(report))
	}
}

func TestHIDProviderVerticalScrollUsesSixByteReport(t *testing.T) {
	pointer := &layoutCaptureDevice{}
	provider := NewHIDProvider(pointer, nil, nil, nil, false, "qwerty", nil)

	if err := provider.Scroll(context.Background(), 0, -3); err != nil {
		t.Fatalf("Scroll() error = %v", err)
	}
	report := pointer.bytes()
	if len(report) != 6 {
		t.Fatalf("report length = %d, want 6", len(report))
	}
	if report[5] != byte(253) {
		t.Fatalf("wheel byte = %d, want 253", report[5])
	}
}

func TestHIDProviderTouchActionsKeepsContactAcrossMoveAndWait(t *testing.T) {
	pointer := &layoutCaptureDevice{}
	provider := NewHIDProvider(pointer, nil, nil, nil, true, "qwerty", nil)
	actions := []TouchAction{
		{Type: "touch_down", Point: &Point{X: 100, Y: 800}},
		{Type: "wait", DurationMs: 0},
		{Type: "move_to", Point: &Point{X: 100, Y: 200}},
		{Type: "touch_up"},
	}
	if err := provider.TouchActions(context.Background(), actions); err != nil {
		t.Fatalf("TouchActions() error = %v", err)
	}
	data := pointer.bytes()
	if len(data) != 5*6 {
		t.Fatalf("wrote %d bytes, want five 6-byte reports", len(data))
	}
	// The press, move, and final release reports must preserve the contact bit
	// until touch_up; the repeated release reports must be zero-contact.
	for i, offset := range []int{0, 6} {
		if data[offset]&0x03 != 0x03 {
			t.Fatalf("report %d flags = %#x, want contact", i, data[offset])
		}
	}
	for offset := 12; offset < len(data); offset += 6 {
		if data[offset]&0x03 != 0 {
			t.Fatalf("release report at %d flags = %#x, want no contact", offset, data[offset])
		}
	}
}

func TestHIDProviderTouchActionsRejectsInvalidDurationBeforeActionHandlers(t *testing.T) {
	tests := []struct {
		name   string
		action TouchAction
	}{
		{name: "touch down", action: TouchAction{Type: "touch_down", Point: &Point{X: 100, Y: 800}, DurationMs: 30001}},
		{name: "move", action: TouchAction{Type: "move_to", Point: &Point{X: 100, Y: 200}, DurationMs: -1}},
		{name: "touch up", action: TouchAction{Type: "touch_up", DurationMs: 30001}},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			pointer := &layoutCaptureDevice{}
			provider := NewHIDProvider(pointer, nil, nil, nil, true, "qwerty", nil)
			err := provider.TouchActions(context.Background(), []TouchAction{test.action})
			if got := AsError(err); got == nil || got.Kind != ErrInvalidArguments {
				t.Fatalf("TouchActions() error = %v, want invalid arguments", err)
			}
			if report := pointer.bytes(); len(report) != 0 {
				t.Fatalf("invalid duration wrote %d bytes before validation", len(report))
			}
		})
	}
}

func TestHIDProviderTouchActionsRejectsExcessiveTotalDurationBeforeWriting(t *testing.T) {
	pointer := &layoutCaptureDevice{}
	provider := NewHIDProvider(pointer, nil, nil, nil, true, "qwerty", nil)
	actions := []TouchAction{
		{Type: "touch_down", Point: &Point{X: 100, Y: 800}},
		{Type: "move_to", Point: &Point{X: 100, Y: 600}, DurationMs: 30000},
		{Type: "wait", DurationMs: 30000},
		{Type: "move_to", Point: &Point{X: 100, Y: 200}, DurationMs: 1},
		{Type: "touch_up"},
	}

	err := provider.TouchActions(context.Background(), actions)
	if got := AsError(err); got == nil || got.Kind != ErrInvalidArguments || !strings.Contains(err.Error(), "total duration") {
		t.Fatalf("TouchActions() error = %v, want total-duration invalid arguments", err)
	}
	if report := pointer.bytes(); len(report) != 0 {
		t.Fatalf("excessive total duration wrote %d bytes before validation", len(report))
	}
}

func TestHIDProviderNormalizedToAbsoluteFallsBackToWholeSurface(t *testing.T) {
	provider := NewHIDProvider(nil, nil, nil, nil, false, "qwerty", nil)
	x, y, err := provider.normalizedToAbsolute(500, 250)
	if err != nil {
		t.Fatalf("normalizedToAbsolute returned error: %v", err)
	}
	if x != 16384 || y != 8192 {
		t.Fatalf("point = (%d,%d), want (16384,8192)", x, y)
	}
	if wantX, wantY := NormalizedToAbsolutePoint(500, 250); x != wantX || y != wantY {
		t.Fatalf("point = (%d,%d), want NormalizedToAbsolutePoint (%d,%d)", x, y, wantX, wantY)
	}
}

func TestHIDProviderNormalizedToAbsoluteRejectsNonFiniteCoordinates(t *testing.T) {
	provider := NewHIDProvider(nil, nil, nil, nil, false, "qwerty", nil)
	for _, value := range []float64{math.NaN(), math.Inf(1), math.Inf(-1)} {
		if _, _, err := provider.normalizedToAbsolute(value, 500); err == nil || !strings.Contains(err.Error(), "finite") {
			t.Fatalf("normalizedToAbsolute(%v, 500) error = %v, want finite-coordinate error", value, err)
		}
	}
}

func TestHIDProviderNormalizedToAbsoluteUsesActiveArea(t *testing.T) {
	screenState := &screen.ScreenState{}
	screenState.UpdateActiveArea(1920, 1080, screen.ScreenActiveArea{X: 656, Y: 0, Width: 608, Height: 1080, Valid: true})
	provider := NewHIDProvider(nil, nil, nil, screenState, false, "qwerty", nil)

	x, y, err := provider.normalizedToAbsolute(0, 500)
	if err != nil {
		t.Fatalf("normalizedToAbsolute returned error: %v", err)
	}
	if x != 0 {
		t.Fatalf("x = %d, want 0 at left edge of active_area", x)
	}
	if wantY := scalePixelToAbsolute(float64(1079)/2, 1080); y != wantY {
		t.Fatalf("y = %d, want %d", y, wantY)
	}
}

func TestHIDProviderTouchscreenNormalizedToAbsoluteUsesFrameSpaceWithinActiveArea(t *testing.T) {
	screenState := &screen.ScreenState{}
	screenState.UpdateActiveArea(1920, 1080, screen.ScreenActiveArea{X: 656, Y: 0, Width: 608, Height: 1080, Valid: true})
	provider := NewHIDProvider(nil, nil, nil, screenState, true, "qwerty", nil)

	x, y, err := provider.normalizedToAbsolute(627, 180)
	if err != nil {
		t.Fatalf("normalizedToAbsolute returned error: %v", err)
	}
	wantX := scalePixelToAbsolute(float64(656)+(627.0/1000.0)*float64(608-1), 1920)
	wantY := scalePixelToAbsolute((180.0/1000.0)*float64(1080-1), 1080)
	if x != wantX || y != wantY {
		t.Fatalf("point = (%d,%d), want (%d,%d)", x, y, wantX, wantY)
	}
}

func TestHIDProviderNormalizedToAbsolutePreservesNearlyFullAxisOffset(t *testing.T) {
	screenState := &screen.ScreenState{}
	screenState.UpdateActiveArea(1920, 1080, screen.ScreenActiveArea{X: 711, Y: 28, Width: 498, Height: 1052, Valid: true})
	provider := NewHIDProvider(nil, nil, nil, screenState, false, "qwerty", nil)

	x, y, err := provider.normalizedToAbsolute(500, 220)
	if err != nil {
		t.Fatalf("normalizedToAbsolute returned error: %v", err)
	}
	localX := 0.5 * float64(498-1)
	localY := 0.22 * float64(1052-1)
	wantX := scalePixelToAbsolute(localX, 498)
	wantY := scalePixelToAbsolute(28+localY, 1080)
	if x != wantX || y != wantY {
		t.Fatalf("point = (%d,%d), want (%d,%d)", x, y, wantX, wantY)
	}
}

// The touchpad report must match the descriptor iOS accepted on device:
// report id 5, scan time, button byte, then finger 1 with tip+confidence and
// 12-bit X/Y packed little endian, and a lifted finger 2 (contact id 1).
func TestTouchpadReportLayout(t *testing.T) {
	report, x, y := TouchpadReport(1234, 567, true, 0x0102)
	want := []byte{0x05, 0x02, 0x01, 0x00, 0x03, 0xd2, 0x74, 0x23, 0x04, 0x00, 0x00, 0x00}
	if !bytes.Equal(report, want) || x != 1234 || y != 567 {
		t.Fatalf("TouchpadReport = % x (%d,%d), want % x (1234,567)", report, x, y, want)
	}
	lifted, x, y := TouchpadReport(5000, -3, false, 0)
	if lifted[4] != 0x00 || x != TouchpadMaxX || y != 0 {
		t.Fatalf("lifted report = % x (%d,%d), want no tip and clamped (%d,0)", lifted, x, y, TouchpadMaxX)
	}
}

// Touchpad coordinates cover the phone screen, not the HDMI frame, so a
// normalized point maps straight onto the logical range whatever the
// active_area is.
func TestTouchpadIgnoresActiveArea(t *testing.T) {
	screenState := &screen.ScreenState{}
	screenState.UpdateActiveArea(1920, 1080, screen.ScreenActiveArea{X: 711, Y: 0, Width: 498, Height: 1080, Valid: true})
	pointer := &layoutCaptureDevice{}
	provider := NewTouchpadHIDProvider(pointer, nil, nil, screenState, "qwerty", nil)
	if err := provider.Click(context.Background(), 500, 1000, "left", 1); err != nil {
		t.Fatal(err)
	}
	first := pointer.bytes()[:12]
	packed := uint32(first[5]) | uint32(first[6])<<8 | uint32(first[7])<<16
	if gotX, gotY := packed&0xfff, packed>>12; gotX != 960 || gotY != TouchpadMaxY {
		t.Fatalf("tap landed at (%d,%d), want (960,%d)", gotX, gotY, TouchpadMaxY)
	}
}

// Each landscape turn sends the point that iOS turns back onto the requested
// spot. The landing rules were measured on an iPhone with Zoom on: TurnedLeft
// lands a sent (x, y) at (1000-y, x), TurnedRight at (y, 1000-x).
func TestTouchpadTurnSendsPointThatLandsOnTarget(t *testing.T) {
	lands := map[TouchpadTurn]func(x, y float64) (float64, float64){
		TouchpadUpright:     func(x, y float64) (float64, float64) { return x, y },
		TouchpadTurnedLeft:  func(x, y float64) (float64, float64) { return 1000 - y, x },
		TouchpadTurnedRight: func(x, y float64) (float64, float64) { return y, 1000 - x },
	}
	for turn, land := range lands {
		for _, target := range [][2]float64{{0, 0}, {250, 750}, {800, 300}, {1000, 1000}} {
			sx, sy := turn.ToPanel(target[0], target[1])
			if gx, gy := land(sx, sy); gx != target[0] || gy != target[1] {
				t.Errorf("%s: sent (%v,%v) lands at (%v,%v), want %v", turn, sx, sy, gx, gy, target)
			}
		}
	}
}

func TestHIDProviderCoordinateMappingLivePointerPreservesButtonAndRelease(t *testing.T) {
	for _, touchscreen := range []bool{false, true} {
		pointer := &layoutCaptureDevice{}
		provider := NewHIDProvider(pointer, nil, nil, nil, touchscreen, "qwerty", nil)
		provider.tapHoldMs = 0
		provider.releaseRepeatCount = 1
		ctx := WithCoordinateMapping(context.Background(), CoordinateMapping{Width: 1920, Height: 1080, Active: screen.ScreenActiveArea{X: 656, Width: 608, Height: 1080, Valid: true}})
		if err := provider.PointerDown(ctx, 100, 200, ButtonRight); err != nil {
			t.Fatal(err)
		}
		if err := provider.PointerDown(ctx, 500, 500, ButtonLeft); err == nil {
			t.Fatal("second press accepted")
		}
		if err := provider.PointerMove(ctx, 400, 500); err != nil {
			t.Fatal(err)
		}
		// Skip the long-press wait; report tests verify button and endpoint state.
		provider.livePointerDownAt = time.Now().Add(-time.Second)
		if err := provider.PointerUp(ctx, 800, 900); err != nil {
			t.Fatal(err)
		}
		reportSize := 6
		reports := pointer.bytes()
		if len(reports)%reportSize != 0 {
			t.Fatalf("invalid reports: %v", reports)
		}
		first := 0
		if !touchscreen {
			first = reportSize
		} // absolute cursor position before press
		if touchscreen {
			if reports[first] != 3 {
				t.Fatalf("contact not pressed: %v", reports)
			}
		} else if reports[first] != 2 {
			t.Fatalf("right button lost: %v", reports)
		}
		last := reports[len(reports)-reportSize:]
		before := reports[len(reports)-2*reportSize : len(reports)-reportSize]
		offset := 1
		if touchscreen {
			offset = 2
		}
		if last[0] != 0 || !bytes.Equal(last[offset:offset+4], before[offset:offset+4]) {
			t.Fatalf("final coordinate was not sent before release: %v", reports)
		}
		wantX, wantY, err := provider.normalizedToAbsoluteInContext(ctx, 800, 900)
		if err != nil {
			t.Fatal(err)
		}
		for _, report := range [][]byte{before, last} {
			if int(binary.LittleEndian.Uint16(report[offset:offset+2])) != wantX || int(binary.LittleEndian.Uint16(report[offset+2:offset+4])) != wantY {
				t.Fatalf("release missed requested endpoint (%d,%d): %v", wantX, wantY, report)
			}
		}
		if provider.livePointerActive {
			t.Fatal("contact remains active")
		}
		if err := provider.PointerDown(ctx, 100, 200, ButtonLeft); err != nil {
			t.Fatal(err)
		}
		if err := provider.PointerCancel(ctx); err != nil {
			t.Fatal(err)
		}
		if provider.livePointerActive {
			t.Fatal("cancel did not clear contact")
		}
	}
}

func TestHIDProviderCoordinateMappingLivePointerFailureCleanup(t *testing.T) {
	for _, phase := range []string{"down", "up", "cancel", "canceled up"} {
		t.Run(phase, func(t *testing.T) {
			device := &failOnceSwipeDevice{}
			provider := NewHIDProvider(device, nil, nil, nil, true, "qwerty", nil)
			provider.releaseRepeatCount = 1
			provider.tapHoldMs = 0
			if phase == "down" {
				device.failAt = 1
			}
			err := provider.PointerDown(context.Background(), 500, 500, ButtonLeft)
			if phase == "down" {
				if err == nil || provider.livePointerActive {
					t.Fatalf("partial down was not cleaned: err=%v active=%v", err, provider.livePointerActive)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			switch phase {
			case "up":
				device.failAt = device.writes + 2 // final held position succeeds; release fails
				if err := provider.PointerUp(context.Background(), 800, 900); err == nil {
					t.Fatal("missing release failure")
				}
				x, y, _ := provider.normalizedToAbsolute(800, 900)
				if provider.livePointerX != x || provider.livePointerY != y {
					t.Fatal("failed release did not retain final held position")
				}

			case "cancel":
				device.failAt = device.writes + 1
				if err := provider.PointerCancel(context.Background()); err == nil {
					t.Fatal("missing cancellation write failure")
				}
			case "canceled up":
				provider.tapHoldMs = 100
				ctx, cancel := context.WithCancel(context.Background())
				cancel()
				if err := provider.PointerUp(ctx, 500, 500); err == nil {
					t.Fatal("missing cancellation")
				}
				if provider.livePointerActive {
					t.Fatal("successful release left canceled up active")
				}
			}
			if err := provider.PointerCancel(context.Background()); err != nil {
				t.Fatal(err)
			}
			if provider.livePointerActive {
				t.Fatal("failed operation left contact active after retry")
			}
		})
	}
}

type delayedPressDevice struct {
	layoutCaptureDevice
	writtenAt time.Time
}

func (d *delayedPressDevice) Write(report []byte) error {
	if d.writtenAt.IsZero() {
		time.Sleep(20 * time.Millisecond)
		d.writtenAt = time.Now()
	}
	return d.layoutCaptureDevice.Write(report)
}
func TestHIDProviderCoordinateMappingHoldStartsAfterUSBPress(t *testing.T) {
	device := &delayedPressDevice{}
	p := NewHIDProvider(device, nil, nil, nil, true, "qwerty", nil)
	if err := p.PointerDown(context.Background(), 500, 500, ButtonRight); err != nil {
		t.Fatal(err)
	}
	defer p.PointerCancel(context.Background())
	if p.livePointerDownAt.Before(device.writtenAt) {
		t.Fatal("USB readiness delay consumed the contact hold")
	}
}
