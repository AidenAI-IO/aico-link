package mnk

import (
	"context"
	"encoding/binary"
	"errors"
	"testing"

	"aico-agent/internal/agent/screen"
)

type mappingChangingDevice struct {
	layoutCaptureDevice
	change func()
}

func (d *mappingChangingDevice) Write(b []byte) error {
	if d.change != nil {
		d.change()
	}
	return d.layoutCaptureDevice.Write(b)
}

func TestHIDProviderCoordinateMappingSurvivesConcurrentCapture(t *testing.T) {
	state := &screen.ScreenState{}
	state.Update(1280, 720)
	pointer := &mappingChangingDevice{change: func() { state.Update(640, 480) }}
	provider := NewHIDProvider(pointer, nil, nil, state, true, "qwerty", nil)
	mapping := CoordinateMapping{Width: 1920, Height: 1080, Active: screen.ScreenActiveArea{X: 656, Width: 608, Height: 1080, Valid: true}}
	ctx := WithCoordinateMapping(context.Background(), mapping)
	err := provider.TouchActions(ctx, []TouchAction{
		{Type: "touch_down", Point: &Point{X: 0, Y: 0}},
		{Type: "move_to", Point: &Point{X: 1000, Y: 1000}},
		{Type: "touch_up"},
	})
	if err != nil {
		t.Fatal(err)
	}
	reports := pointer.bytes()
	start := reports[:6]
	end := reports[len(reports)-6:]
	wantStart := scalePixelToAbsolute(656, 1920)
	wantEnd := scalePixelToAbsolute(1263, 1920)
	if int(binary.LittleEndian.Uint16(start[2:4])) != wantStart || int(binary.LittleEndian.Uint16(end[2:4])) != wantEnd || end[0]&1 != 0 {
		t.Fatalf("mapping changed mid-gesture or contact held: first=%x last=%x", start, end)
	}
	width, height, _ := state.Dimensions()
	if width != 640 || height != 480 {
		t.Fatalf("request must not restore or overwrite another capture: %dx%d", width, height)
	}
}

func TestHIDProviderCoordinateMappingPinsTouchpadDirection(t *testing.T) {
	provider := NewTouchpadHIDProvider(nil, nil, nil, nil, "qwerty", nil)
	turn := TouchpadTurnedLeft
	ctx := WithCoordinateMapping(context.Background(), CoordinateMapping{TouchpadTurn: &turn})
	turn = TouchpadTurnedRight
	provider.SetTouchpadTurn(TouchpadTurnedRight)
	x, y, err := provider.normalizedToAbsoluteInContext(ctx, 200, 300)
	wantX, wantY, _ := TouchpadPoint(TouchpadTurnedLeft.ToPanel(200, 300))
	if err != nil || x != wantX || y != wantY {
		t.Fatalf("touchpad turn changed: (%d,%d) %v; want (%d,%d)", x, y, err, wantX, wantY)
	}
}

func TestHIDProviderCoordinateMappingCanceledHoldReleasesContact(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	pointer := &mappingChangingDevice{change: cancel}
	provider := NewHIDProvider(pointer, nil, nil, nil, true, "qwerty", nil)
	if err := provider.Click(ctx, 500, 500, ButtonLeft, 2000); !errors.Is(err, context.Canceled) {
		t.Fatalf("hold did not observe cancellation: %v", err)
	}
	reports := pointer.bytes()
	if len(reports) < 12 || reports[0]&1 == 0 || reports[len(reports)-6]&1 != 0 {
		t.Fatalf("canceled hold left contact down: %x", reports)
	}
}
