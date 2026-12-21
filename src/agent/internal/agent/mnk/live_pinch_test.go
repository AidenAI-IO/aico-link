package mnk

import (
	"context"
	"encoding/binary"
	"errors"
	"strings"
	"testing"
	"time"
)

type pinchCaptureDevice struct {
	layoutCaptureDevice
	fail bool
}

func (d *pinchCaptureDevice) SupportsTwoTouch() bool { return true }
func (d *pinchCaptureDevice) Write(report []byte) error {
	if d.fail {
		return errors.New("USB disconnected")
	}
	return d.layoutCaptureDevice.Write(report)
}

func TestHIDProviderCoordinateMappingLivePinchBothContactsAndRecovery(t *testing.T) {
	for _, touchpad := range []bool{false, true} {
		t.Run(map[bool]string{false: "android", true: "ios_rotated"}[touchpad], func(t *testing.T) {
			device := &pinchCaptureDevice{}
			provider := NewHIDProvider(device, nil, nil, nil, true, "qwerty", nil)
			if touchpad {
				provider = NewTouchpadHIDProvider(device, nil, nil, nil, "qwerty", nil)
				provider.SetTouchpadTurn(TouchpadTurnedLeft)
			}
			provider.releaseRepeatCount = 1
			ctx := context.Background()
			points := [2]Point{{X: 200, Y: 300}, {X: 800, Y: 700}}
			if err := provider.PinchDown(ctx, points); err != nil {
				t.Fatal(err)
			}
			if err := provider.PointerDown(ctx, 500, 500, ButtonLeft); err == nil {
				t.Fatal("single press interrupted two fingers")
			}
			if err := provider.PointerMove(ctx, 100, 100); err == nil {
				t.Fatal("single move changed two fingers")
			}
			points = [2]Point{{X: 100, Y: 200}, {X: 900, Y: 800}}
			if err := provider.PinchMove(ctx, points); err != nil {
				t.Fatal(err)
			}
			reports := device.bytes()
			size := 13
			if touchpad {
				size = 12
			}
			if len(reports) != 2*size {
				t.Fatalf("unexpected writes %x", reports)
			}
			last := reports[size:]
			if touchpad {
				if last[4] != 3 || last[8] != 7 {
					t.Fatalf("both tips must be down with distinct IDs: %x", last)
				}
				for index, offset := range []int{5, 9} {
					packed := uint32(last[offset]) | uint32(last[offset+1])<<8 | uint32(last[offset+2])<<16
					x, y := TouchpadTurnedLeft.ToPanel(points[index].X, points[index].Y)
					wantX, wantY, _ := TouchpadPoint(x, y)
					if int(packed&0xfff) != wantX || int(packed>>12) != wantY {
						t.Fatalf("rotated contact %d mapped incorrectly: %x", index, last)
					}
				}
			} else {
				if last[0] != 3 || last[6] != 3 || last[1] != 1 || last[7] != 2 || last[12] != 2 {
					t.Fatalf("invalid contacts: %x", last)
				}
				for index, offset := range []int{2, 8} {
					x, y := NormalizedToAbsolutePoint(points[index].X, points[index].Y)
					if int(binary.LittleEndian.Uint16(last[offset:])) != x || int(binary.LittleEndian.Uint16(last[offset+2:])) != y {
						t.Fatalf("contact %d mapped incorrectly", index)
					}
				}
			}
			device.fail = true
			if err := provider.PointerCancel(ctx); err == nil || !provider.livePointerActive {
				t.Fatal("failed release lost cleanup ownership")
			}
			device.fail = false
			if err := provider.PointerCancel(ctx); err != nil {
				t.Fatal(err)
			}
			reports = device.bytes()
			last = reports[len(reports)-size:]
			if touchpad {
				if last[4]&1 != 0 || last[8]&1 != 0 {
					t.Fatal("touchpad finger stuck")
				}
			} else if last[0] != 0 || last[6] != 0 || last[12] != 0 {
				t.Fatal("touchscreen finger stuck")
			}
			if provider.livePointerActive {
				t.Fatal("release retained ownership")
			}
			// A partially failed DOWN must still attempt a two-contact release.
			device.fail = true
			if err := provider.PinchDown(ctx, points); err == nil || !provider.livePointerActive {
				t.Fatal("partial DOWN lost ownership")
			}
			device.fail = false
			if err := provider.PointerCancel(ctx); err != nil {
				t.Fatal(err)
			}
		})
	}
	legacy := NewHIDProvider(&layoutCaptureDevice{}, nil, nil, nil, true, "qwerty", nil)
	if legacy.SupportsLivePinch() {
		t.Fatal("legacy single-contact descriptor advertised pinch")
	}
	if err := legacy.PinchDown(context.Background(), [2]Point{}); err == nil {
		t.Fatal("legacy descriptor accepted two contacts")
	}
}

func TestADBProviderLivePinchUsesBothSlotsAndReleasesAfterPartialFailure(t *testing.T) {
	runner := &adbTestRunner{}
	p := newTestADBProvider(t, runner)
	p.cachedTouchDevice = adbTouchDevice{path: "/dev/input/event3", xMax: 1000, yMax: 2000, mt: true, hasTrackingID: true, protocolB: true, hasBtnTouch: true, slotMax: 9}
	p.touchDeviceExpires = time.Now().Add(time.Hour)
	p.liveDescriptor = p.cachedTouchDevice
	p.liveDescriptorInstance = "AICO_POINTER_ID\nboot-1\n1:23\n/sys/devices/input/input9"
	points := [2]Point{{X: 200, Y: 300}, {X: 800, Y: 700}}
	if err := p.PinchDown(context.Background(), points); err != nil {
		t.Fatal(err)
	}
	if err := p.PinchMove(context.Background(), points); err != nil {
		t.Fatal(err)
	}
	if err := p.PinchUp(context.Background(), points); err != nil {
		t.Fatal(err)
	}
	up := strings.Join(runner.commands[len(runner.commands)-1], " ")
	// Decode the bound binary events and assert both slots are lifted in one
	// SYN frame, instead of accepting an input motionevent single-touch fallback.
	slot := int32(-1)
	released := map[int32]bool{}
	complete := false
	for _, packet := range boundPointerPackets(t, up) {
		switch {
		case packet[0] == 3 && packet[1] == 47:
			slot = packet[2]
		case packet == [3]int32{3, 57, -1}:
			released[slot] = true
		case packet == [3]int32{0, 0, 0}:
			complete = released[int32(p.liveDescriptor.slotMin)] && released[int32(p.liveDescriptor.slotMin+1)]
			released = map[int32]bool{}
		}
	}
	if !complete || strings.Contains(up, "motionevent") {
		t.Fatalf("did not lift two tracking IDs: %s", up)
	}
	if p.livePointerActive {
		t.Fatal("contacts stuck after up")
	}
	fail := true
	p.runADB = func(ctx context.Context, executable string, args ...string) ([]byte, []byte, error) {
		if fail && strings.Contains(strings.Join(args, " "), "AICO_POINTER_BOUND") {
			return nil, nil, errors.New("partial raw write")
		}
		return runner.run(ctx, executable, args...)
	}
	if err := p.PinchDown(context.Background(), points); err == nil || !p.livePointerActive {
		t.Fatal("partial DOWN lost cleanup ownership")
	}
	if err := p.PointerCancel(context.Background()); err == nil || !p.livePointerActive {
		t.Fatal("failed release lost cleanup ownership")
	}
	fail = false
	if err := p.PointerCancel(context.Background()); err != nil {
		t.Fatal(err)
	}
	if p.livePointerActive {
		t.Fatal("release recovery left contacts active")
	}
	p.cachedTouchDevice.slotMax = 0
	p.liveDescriptor = p.cachedTouchDevice
	if err := p.PinchDown(context.Background(), points); err == nil {
		t.Fatal("single-slot device accepted pinch")
	}
}

func TestMockProviderRejectsMismatchedContactUpdates(t *testing.T) {
	ctx := context.Background()
	p := NewMockProvider()
	points := [2]Point{{X: 200, Y: 300}, {X: 800, Y: 700}}
	if err := p.PinchDown(ctx, points); err != nil {
		t.Fatal(err)
	}
	if p.PointerMove(ctx, 500, 500) == nil || p.PointerUp(ctx, 500, 500) == nil {
		t.Fatal("pointer update accepted during pinch")
	}
	if err := p.PointerCancel(ctx); err != nil {
		t.Fatal(err)
	}
	if err := p.PointerDown(ctx, 500, 500, ButtonLeft); err != nil {
		t.Fatal(err)
	}
	if p.PinchMove(ctx, points) == nil || p.PinchUp(ctx, points) == nil {
		t.Fatal("pinch update accepted during pointer")
	}
	if err := p.PointerCancel(ctx); err != nil {
		t.Fatal(err)
	}
}
