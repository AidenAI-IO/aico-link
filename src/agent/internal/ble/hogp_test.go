package ble_test

import (
	"bytes"
	"testing"

	"aico-agent/internal/agent/mnk"
	"aico-agent/internal/ble"
)

func TestHIDWithTouchpad(t *testing.T) {
	socket, reports := ble.StartTestHID(t)
	ctx := t.Context()
	if status, err := ble.RequestStatus(ctx, socket); err != nil || !status.HIDReady {
		t.Fatalf("HID not ready: %+v, %v", status, err)
	}
	device := func(id byte) *mnk.HIDDevice {
		return mnk.NewHIDReportDevice("ble", false, func(data []byte) error { return ble.RequestHID(ctx, socket, id, data) })
	}
	p := mnk.NewTouchpadHIDProvider(device(ble.TouchpadReport), device(ble.KeyboardReport), device(ble.ConsumerReport), nil, mnk.DefaultKeyboardLayout, nil)
	if err := p.Keypress(ctx, []string{"a"}); err != nil {
		t.Fatal(err)
	}
	if err := p.Keypress(ctx, []string{"volume_up"}); err != nil {
		t.Fatal(err)
	}
	if err := p.Click(ctx, 500, 500, "left", 1); err != nil {
		t.Fatal(err)
	}
	if err := p.Swipe(ctx, [][2]float64{{200, 800}, {200, 200}}, "left"); err != nil {
		t.Fatal(err)
	}
	got := reports()
	for id, press := range map[byte][]byte{ble.KeyboardReport: {0, 0, 4, 0, 0, 0, 0, 0}, ble.ConsumerReport: {2, 0}} {
		values := got[id]
		if len(values) != 2 || !bytes.Equal(values[0], press) || !bytes.Equal(values[1], make([]byte, len(press))) {
			t.Fatalf("report %d press/release: %x", id, values)
		}
	}
	touches := got[ble.TouchpadReport]
	down, gestures := false, 0
	for _, value := range touches {
		if len(value) != 11 || value[7] != 4 {
			t.Fatalf("invalid touchpad payload %x", value)
		}
		if value[3]&1 != 0 && !down {
			gestures++
		}
		down = value[3]&1 != 0
	}
	if gestures != 2 || down {
		t.Fatalf("click and swipe: %x", touches)
	}
	t.Logf("BLE HID: keyboard + volume press/release and %d touchpad notifications for click + swipe", len(touches))

	// HOGP strips the report ID. Both contact flags must remain in the same
	// notification, with distinct IDs and both tips lifted at the end.
	start := [2]mnk.Point{{X: 350, Y: 500}, {X: 650, Y: 500}}
	end := [2]mnk.Point{{X: 100, Y: 500}, {X: 900, Y: 500}}
	if err := p.PinchDown(ctx, start); err != nil {
		t.Fatal(err)
	}
	if err := p.PinchMove(ctx, end); err != nil {
		t.Fatal(err)
	}
	if err := p.PinchUp(ctx, end); err != nil {
		t.Fatal(err)
	}
	pair := reports()[ble.TouchpadReport]
	if len(pair) < 4 {
		t.Fatalf("incomplete pinch: %x", pair)
	}
	for i, value := range pair {
		tips := byte(0)
		if i < 3 {
			tips = 3
		}
		if len(value) != 11 || value[3] != tips || value[7] != (4|tips) {
			t.Fatalf("pinch notification %d: %x", i, value)
		}
	}
}
