package agent

import (
	"context"
	"fmt"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"aico-agent/internal/agent/mnk"
	"aico-agent/internal/ble"
	"nhooyr.io/websocket"
)

type replacementPreviewPointer struct {
	mnk.LivePointerProvider
	replaced *atomic.Bool
}

func (p replacementPreviewPointer) PointerCancel(context.Context) error {
	p.replaced.Store(true)
	return nil
}

func replacePhoneDuringRecovery(r *Runtime, replaced *atomic.Bool) {
	r.pointerRecovery.mu.Lock()
	defer r.pointerRecovery.mu.Unlock()
	r.pointerRecovery.pointer = replacementPreviewPointer{replaced: replaced}
}

func previewPeer(replaced *atomic.Bool) func(context.Context, string) (ble.RuntimeStatus, error) {
	return func(context.Context, string) (ble.RuntimeStatus, error) {
		peer := "phone"
		if replaced.Load() {
			peer = "replacement"
		}
		return ble.RuntimeStatus{HIDReady: true, TrustedDeviceAddr: peer, ConnectedDeviceAddr: peer}, nil
	}
}

type rotatingPreviewPointer struct {
	mnk.LivePointerProvider
	link *phoneLink
}

func (p rotatingPreviewPointer) PointerCancel(context.Context) error {
	p.link.mu.Lock()
	defer p.link.mu.Unlock()
	m := &p.link.meta
	m.Width, m.Height = m.Height, m.Width
	m.Seq++
	p.link.received = time.Now()
	return nil
}

func expectRotationDuringRecovery(r *Runtime) {
	r.pointerRecovery.mu.Lock()
	defer r.pointerRecovery.mu.Unlock()
	r.pointerRecovery.pointer = rotatingPreviewPointer{link: r.link}
}

func TestCoordinateDebugIOSPinch(t *testing.T) {
	var replaced atomic.Bool
	s := &Server{runtime: &Runtime{tools: &ToolSet{}}, bleStatusRequest: previewPeer(&replaced)}
	s.iosInput = newIOSCaptureInput("", "qwerty")
	s.runtime.link = &phoneLink{wireless: true, frame: []byte("jpeg"), source: "sck", meta: frameMetadata{PixelFormat: "jpeg", Width: 592, Height: 1280, Seq: 40}, received: time.Now()}

	reports := make(chan []byte, 80)
	dev := mnk.NewHIDReportDevice("ble", false, func(data []byte) error { reports <- append([]byte(nil), data...); return nil })
	s.iosInput.HIDProvider = mnk.NewTouchpadHIDProvider(dev, dev, dev, nil, mnk.DefaultKeyboardLayout, nil)
	web := httptest.NewServer(s.Handler())
	defer web.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 6*time.Second)
	defer cancel()
	dial := func() *websocket.Conn {
		t.Helper()
		c, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(web.URL, "http")+"/api/coordinate-debug/ios-pinch", nil)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { c.Close(websocket.StatusGoingAway, "") })
		return c
	}
	send := func(c *websocket.Conn, kind string, seq, x int, accepted bool) {
		t.Helper()
		body := fmt.Sprintf(`{"peer":"phone","source":"sck","width":592,"height":1280,"frame_seq":%d,"type":"%s","points":[{"x":%d,"y":500},{"x":%d,"y":500}]}`, seq, kind, x, 1000-x)
		if err := c.Write(ctx, websocket.MessageText, []byte(body)); err != nil {
			t.Fatal(err)
		}
		_, ack, err := c.Read(ctx)
		if accepted && (err != nil || string(ack) != kind) || !accepted && websocket.CloseStatus(err) != websocket.StatusNormalClosure {
			t.Fatalf("%s: ack=%s err=%v", kind, ack, err)
		}
	}
	released := func() {
		t.Helper()
		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			if unlock, _, _ := s.runtime.devicePermission.tryAcquire(""); unlock != nil {
				unlock()
				return
			}
			time.Sleep(time.Millisecond)
		}
		t.Fatal("gesture did not release device")
	}
	send(dial(), "move", 38, 300, false)
	send(dial(), "down", 38, -1, false)
	send(dial(), "down", 2, 400, false)
	if len(reports) > 0 {
		t.Fatal("invalid gesture reached HID")
	}
	c := dial()
	send(c, "down", 38, 400, true)
	send(dial(), "down", 38, 390, false)
	send(c, "move", 39, 300, true)
	send(c, "up", 40, 200, true)
	released()
	previous := -1
	lifted := false
	count := 0
	for len(reports) > 0 {
		r := <-reports
		if len(r) != 12 || r[0] != 5 {
			t.Fatalf("wrong report %x", r)
		}
		if r[4] == 0 && r[8] == 4 {
			lifted = true
			continue
		}
		width := (int(r[9]) | int(r[10]&15)<<8) - (int(r[5]) | int(r[6]&15)<<8)
		if lifted || r[4] != 3 || r[8] != 7 || width <= previous {
			t.Fatalf("expected expanding pair, got %x", r)
		}
		previous = width
		count++
	}
	if !lifted || count < 4 {
		t.Fatalf("moves=%d lifted=%t", count, lifted)
	}
	for _, abort := range []bool{true, false} {
		c = dial()
		send(c, "down", 39, 250, true)
		if abort {
			c.Close(websocket.StatusGoingAway, "")
		} else {
			send(c, "move", 38, 370, false)
		}
		released()
		var last []byte
		for len(reports) > 0 {
			last = <-reports
		}
		if len(last) != 12 || last[4] != 0 || last[8] != 4 {
			t.Fatalf("contacts left down: %x", last)
		}
	}
	replacePhoneDuringRecovery(s.runtime, &replaced)
	send(dial(), "down", 40, 250, false)
	if !replaced.Load() || len(reports) != 0 {
		t.Fatal("gesture reached a replacement phone during recovery")
	}
	replaced.Store(false)
	expectRotationDuringRecovery(s.runtime)
	send(dial(), "down", 40, 250, false)
	if len(reports) != 0 {
		t.Fatal("pinch started on a rotated frame after recovery")
	}
}

func TestCoordinateDebugAndroidPointer(t *testing.T) {
	var replaced atomic.Bool
	s := &Server{runtime: &Runtime{tools: &ToolSet{}}, bleStatusRequest: previewPeer(&replaced)}
	reports := make(chan []byte, 80)
	dev := mnk.NewHIDReportDevice("ble", true, func(data []byte) error {
		reports <- append([]byte(nil), data...)
		return nil
	})
	s.iosInput = &iosCaptureInput{HIDProvider: mnk.NewHIDProvider(dev, dev, dev, nil, true, mnk.DefaultKeyboardLayout, nil)}
	s.runtime.link = &phoneLink{wireless: true, frame: []byte("jpeg"), source: "adb", meta: frameMetadata{PixelFormat: "jpeg", Width: 1200, Height: 2608, Seq: 42}, received: time.Now()}
	web := httptest.NewServer(s.Handler())
	defer web.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 6*time.Second)
	defer cancel()
	dial := func() *websocket.Conn {
		t.Helper()
		c, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(web.URL, "http")+"/api/coordinate-debug/android-pointer", nil)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { c.Close(websocket.StatusGoingAway, "") })
		return c
	}
	send := func(c *websocket.Conn, kind string, x, seq int, accepted bool) {
		t.Helper()
		body := fmt.Sprintf(`{"peer":"phone","source":"adb","width":1200,"height":2608,"frame_seq":%d,"type":"%s","points":[{"x":%d,"y":500}]}`, seq, kind, x)
		if err := c.Write(ctx, websocket.MessageText, []byte(body)); err != nil {
			t.Fatal(err)
		}
		_, ack, err := c.Read(ctx)
		if accepted && (err != nil || string(ack) != kind) || !accepted && websocket.CloseStatus(err) != websocket.StatusNormalClosure {
			t.Fatalf("%s: ack=%s err=%v", kind, ack, err)
		}
	}
	check := func(touching bool) []byte {
		t.Helper()
		select {
		case r := <-reports:
			if len(r) != 6 || (r[0]&1 != 0) != touching {
				t.Fatalf("touching=%v report=%x", touching, r)
			}
			return r
		case <-ctx.Done():
			t.Fatal("missing HID report")
			return nil
		}
	}
	send(dial(), "move", 300, 42, false)
	send(dial(), "down", 300, 1, false)
	send(dial(), "down", 1001, 42, false)
	if len(reports) != 0 {
		t.Fatal("invalid input reached phone")
	}
	c := dial()
	send(c, "down", 100, 41, true)
	down := check(true)
	send(dial(), "down", 200, 42, false)
	send(c, "move", 500, 42, true)
	moved := check(true)
	if string(down) == string(moved) {
		t.Fatal("motion did not reach HID before release")
	}
	send(c, "move", 500, 42, true)
	if len(reports) != 0 {
		t.Fatal("hold generated extra motion")
	}
	send(c, "up", 900, 42, true)
	final := check(true)
	if string(final) == string(moved) {
		t.Fatal("coalesced final position was lost")
	}
	if up := check(false); string(up[1:]) != string(final[1:]) {
		t.Fatalf("wrong release: %x", up)
	}
	if len(reports) != 0 {
		t.Fatal("repeated release on live BLE path")
	}
	send(c, "down", 200, 42, true)
	check(true)
	send(c, "up", 200, 42, true)
	check(false)
	if len(reports) != 0 {
		t.Fatal("stationary tap generated a duplicate move")
	}
	for _, abort := range []bool{true, false} {
		c = dial()
		send(c, "down", 200, 42, true)
		check(true)
		if abort {
			c.Close(websocket.StatusGoingAway, "")
		} else {
			send(c, "move", 300, 41, false)
		}
		check(false)
		deadline := time.Now().Add(time.Second)
		for {
			if release, _, _ := s.runtime.devicePermission.tryAcquire(""); release != nil {
				release()
				break
			}
			if time.Now().After(deadline) {
				t.Fatal("pointer retained the device lease")
			}
			time.Sleep(time.Millisecond)
		}
		for len(reports) > 0 {
			check(false)
		}
	}
	replacePhoneDuringRecovery(s.runtime, &replaced)
	send(dial(), "down", 200, 42, false)
	if !replaced.Load() || len(reports) != 0 {
		t.Fatal("gesture reached a replacement phone during recovery")
	}
	replaced.Store(false)
	expectRotationDuringRecovery(s.runtime)
	send(dial(), "down", 200, 42, false)
	if len(reports) != 0 {
		t.Fatal("pointer started on a rotated frame after recovery")
	}
}
