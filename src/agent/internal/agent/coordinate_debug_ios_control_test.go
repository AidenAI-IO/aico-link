package agent

import (
	"context"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"aico-agent/internal/agent/mnk"
	"aico-agent/internal/ble"
)

func TestCoordinateDebugIOSControl(t *testing.T) {
	ready := true
	s := &Server{runtime: &Runtime{tools: &ToolSet{}}, bleStatusRequest: func(context.Context, string) (ble.RuntimeStatus, error) {
		return ble.RuntimeStatus{HIDReady: ready, TrustedDeviceAddr: "phone", ConnectedDeviceAddr: "phone"}, nil
	}}
	s.iosInput = newIOSCaptureInput("", "qwerty")
	s.runtime.link = &phoneLink{wireless: true, frame: []byte("jpeg"), source: "replaykit", meta: frameMetadata{PixelFormat: "jpeg", Width: 592, Height: 1280, Seq: 40}, received: time.Now()}

	var reports [][]byte
	device := mnk.NewHIDReportDevice("ble", false, func(data []byte) error { reports = append(reports, append([]byte(nil), data...)); return nil })
	s.iosInput.HIDProvider = mnk.NewTouchpadHIDProvider(device, device, device, nil, mnk.DefaultKeyboardLayout, nil)
	s.iosInput.text.tool.dev = device
	handler := s.Handler()
	const prefix = `{"peer":"phone","width":592,"height":1280,"source":"replaykit","frame_seq":38,`
	const tap = prefix + `"type":"tap","x":0,"y":1000}`
	post := func(body string, code int) string {
		t.Helper()
		reports = nil
		r := httptest.NewRequest("POST", "/api/debug/coordinate/ios-control", strings.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		if w.Code != code || (code == 200) != (len(reports) > 0) {
			t.Fatalf("%s: %d %s (%d reports)", body, w.Code, w.Body, len(reports))
		}
		return w.Body.String()
	}
	for _, bad := range []string{`"type":"tap","x":0}`, `"type":"tap","y":0,"x":1001}`, `"type":"swipe","x":3,"y":5}`, `"type":"keyboard_text","text":"中文"}`, `"type":"home","x":1}`, `"type":"unknown"}`} {
		post(prefix+bad, 400)
	}
	for _, change := range [][2]string{{"592", "600"}, {"replaykit", "sck"}, {"phone", "another"}, {"38", "41"}, {"38", "1"}} {
		post(strings.Replace(tap, change[0], change[1], 1), 409)
	}
	s.link().received = time.Time{}
	post(tap, 409)
	s.link().received = time.Now()
	s.link().source = "sck"
	post(strings.Replace(tap, "replaykit", "sck", 1), 200)
	s.link().source = "replaykit"
	ready = false
	post(tap, 409)
	ready = true
	release, _, _ := s.runtime.devicePermission.tryAcquire("worker")
	post(tap, 409)
	release()
	post(tap, 200)
	if reports[0][0] != ble.TouchpadReport || reports[len(reports)-1][4]&1 != 0 {
		t.Fatalf("touch reports %x", reports)
	}
	post(prefix+`"type":"swipe","x":1,"y":1,"end_x":900,"end_y":300}`, 200)
	post(strings.Replace(tap, "tap", "double_tap", 1), 200)
	post(strings.Replace(tap, "tap", "long_press", 1), 200)
	post(prefix+`"type":"home"}`, 200)
	post(prefix+`"type":"app_switch"}`, 200)
	post(prefix+`"type":"keyboard_text","text":"a"}`, 200)
	if len(reports) != 2 || reports[0][2] != 4 || reports[1][2] != 0 {
		t.Fatalf("keyboard reports %x", reports)
	}
	result := post(prefix+`"type":"keyboard_tap","keys":["enter"],"refresh":true}`, 200)
	if len(reports) != 2 || !strings.Contains(result, `"ok":true`) || !strings.Contains(result, `"error"`) {
		t.Fatalf("input replayed or unacknowledged on refresh error: %s %x", result, reports)
	}
	var replaced atomic.Bool
	s.bleStatusRequest = previewPeer(&replaced)
	replacePhoneDuringRecovery(s.runtime, &replaced)
	post(prefix+`"type":"keyboard_text","text":"a"}`, 409)
	if !replaced.Load() {
		t.Fatal("expected recovery to replace the paired phone")
	}
}
