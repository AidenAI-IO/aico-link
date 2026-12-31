package agent

import (
	"aico-agent/internal/agent/screenprovider"
	"context"
	"encoding/json"
	"net/http"
	"time"
	"unicode/utf16"

	"aico-agent/internal/agent/mnk"
	"aico-agent/internal/ble"
)

// This provider has no USB devices, runtime crop state or USB profile gate.
type iosCaptureInput struct {
	*mnk.HIDProvider
	text coordinateManualKeyboardText
}

func newIOSCaptureInput(socket, layout string) *iosCaptureInput {
	keyboard := newBLEDevice(socket, ble.KeyboardReport)
	return &iosCaptureInput{
		HIDProvider: mnk.NewTouchpadHIDProvider(
			newBLEDevice(socket, ble.TouchpadReport), keyboard, newBLEDevice(socket, ble.ConsumerReport),
			nil, layout, nil,
		),
		text: coordinateManualKeyboardText{&KeyboardTextTool{dev: keyboard, keyboardLayout: layout}},
	}
}

type iosFrameRef struct {
	Peer   string `json:"peer"`
	Source string `json:"source"`
	Seq    uint64 `json:"frame_seq"`
	Width  int    `json:"width"`
	Height int    `json:"height"`
}

func (r iosFrameRef) validFrame() bool {
	return r.Peer != "" && r.Seq != 0 && (r.Source == "sck" || r.Source == "replaykit" || r.Source == "projection" || r.Source == "airplay" || r.Source == "adb") && r.Width > 0 && r.Width < r.Height
}

type iosControlRequest struct {
	coordinateDebugScreenshotOptions
	iosFrameRef
	Refresh bool     `json:"refresh"`
	Type    string   `json:"type"`
	X       *int     `json:"x"`
	Y       *int     `json:"y"`
	EndX    *int     `json:"end_x"`
	EndY    *int     `json:"end_y"`
	Text    string   `json:"text"`
	Keys    []string `json:"keys"`
}

func (r iosControlRequest) valid(wda bool) bool {
	if !r.validFrame() || r.CropBlackBars {
		return false
	}
	if wda {
		if !wdaPeer.MatchString(r.Peer) || (r.Source != "sck" && r.Source != "airplay" && r.Source != "replaykit") {
			return false
		}
		if r.Type == "keyboard_text" {
			return r.X == nil && r.Y == nil && r.EndX == nil && r.EndY == nil && len(r.Keys) == 0 && mnk.ValidateInsertionText(r.Text) == nil && len(utf16.Encode([]rune(r.Text))) <= 512
		}
		if r.Type == "keyboard_tap" && (len(r.Keys) != 1 || (r.Keys[0] != "enter" && r.Keys[0] != "tab" && r.Keys[0] != "backspace" && r.Keys[0] != "delete")) {
			return false
		}
	}
	if r.Type == "keyboard_text" || r.Type == "keyboard_tap" {
		return r.X == nil && r.Y == nil && r.EndX == nil && r.EndY == nil && validateCoordinateKeyboardEvent(coordinatePointerEvent{Type: r.Type, Keys: r.Keys, Text: r.Text}) == nil
	}
	if r.Text != "" || len(r.Keys) != 0 {
		return false
	}
	valid := func(v *int) bool { return v != nil && *v >= 0 && *v <= 1000 }
	switch r.Type {
	case "home", "app_switch":
		return r.X == nil && r.Y == nil && r.EndX == nil && r.EndY == nil
	case "tap", "long_press", "double_tap":
		return valid(r.X) && valid(r.Y) && r.EndX == nil && r.EndY == nil
	case "swipe":
		return valid(r.X) && valid(r.Y) && valid(r.EndX) && valid(r.EndY)
	}
	return false
}

func (p *iosCaptureInput) send(ctx context.Context, r iosControlRequest) error {
	switch r.Type {
	case "home", "app_switch":
		platform := "ios"
		if r.Source == "projection" || r.Source == "adb" {
			platform = "android"
		}
		return runCoordinateNavigation(ctx, p, platform, r.Type)
	case "keyboard_tap":
		return p.Keypress(ctx, r.Keys)
	case "keyboard_text":
		return p.text.KeyboardText(ctx, r.Text)
	}
	return sendPreviewTouch(ctx, p, r)
}

func (c *wdaClient) send(ctx context.Context, r iosControlRequest) error {
	input := c.input(r.Peer)
	switch r.Type {
	case "home":
		return input.SystemAction(ctx, "home")
	case "app_switch":
		return input.TouchActions(ctx, []mnk.TouchAction{
			{Type: "touch_down", Point: &mnk.Point{X: 500, Y: 1000}},
			{Type: "move_to", Point: &mnk.Point{X: 500, Y: 500}, DurationMs: 350},
			{Type: "wait", DurationMs: 250}, {Type: "touch_up"},
		})
	case "keyboard_tap":
		return input.Keypress(ctx, r.Keys)
	case "keyboard_text":
		return input.InsertText(ctx, r.Text, false)
	}
	return sendPreviewTouch(ctx, input, r)
}

type previewTouchProvider interface {
	mnk.Provider
	SwipeWithDuration(context.Context, [][2]float64, string, int) error
}

func sendPreviewTouch(ctx context.Context, p previewTouchProvider, r iosControlRequest) error {
	x, y := float64(*r.X), float64(*r.Y)
	switch r.Type {
	case "double_tap":
		return p.DoubleClick(ctx, x, y, mnk.ButtonLeft)
	case "swipe":
		return p.SwipeWithDuration(ctx, [][2]float64{{x, y}, {float64(*r.EndX), float64(*r.EndY)}}, mnk.ButtonLeft, 350)
	case "long_press":
		return p.Click(ctx, x, y, mnk.ButtonLeft, 600)
	default:
		return p.Click(ctx, x, y, mnk.ButtonLeft, 0)
	}
}

func (s *Server) iosPeerReady(ctx context.Context, peer string) bool {
	status, err := s.bluetoothStatusRequest()(ctx, s.bluetoothServiceSocketPath())
	return s.iosInput != nil && err == nil && status.HIDReady && status.TrustedDeviceAddr == peer && status.ConnectedDeviceAddr == peer
}

// A pending release can wait long enough for another phone to take over.
// Keep the common path to one BLE status request per action.
func (s *Server) recoverPreviewPointer(ctx context.Context, peer string) bool {
	recovered, err := s.runtime.recoverCoordinatePointer(ctx)
	if err != nil || ctx.Err() != nil {
		return false
	}
	if !recovered {
		return true
	}
	check, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	return s.iosPeerReady(check, peer) && check.Err() == nil
}

func (s *Server) matchingIOSFrame(ctx context.Context, r iosFrameRef, snapshot bool) uint64 {
	meta, _, info, err := s.link().LatestFrameWithFormat("jpeg", 0, false, screenprovider.CropHint{})
	if err != nil || ctx.Err() != nil {
		return 0
	}
	// Allow more time to pick a point on a Debug snapshot than a live frame.
	maxLag := uint64(30)
	if snapshot {
		maxLag = 225
	}
	if info.Backend != r.Source || int(meta.Width) != r.Width || int(meta.Height) != r.Height || meta.Seq < r.Seq || meta.Seq-r.Seq > maxLag {
		return 0
	}
	return meta.Seq
}

func (s *Server) handleIOSControl(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	var req iosControlRequest
	r.Body = http.MaxBytesReader(w, r.Body, 4096)
	if !s.readCoordinateDebugRequest(w, r, &req) {
		return
	}
	wda := s.wdaControl()
	if !req.valid(wda != nil) {
		writeCoordinateDebugTapError(w, 400, "Invalid phone action, coordinates or portrait frame.")
		return
	}
	release, _, _ := s.runtime.devicePermission.tryAcquire("")
	if release == nil {
		writeCoordinateDebugTapError(w, 409, "Device input is busy.")
		return
	}
	defer release()
	ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
	defer cancel()
	if wda == nil && !s.iosPeerReady(ctx, req.Peer) {
		writeCoordinateDebugTapError(w, 409, "Check the paired phone and Bluetooth HID connection.")
		return
	}
	before := s.matchingIOSFrame(ctx, req.iosFrameRef, req.Refresh)
	if before == 0 {
		writeCoordinateDebugTapError(w, 409, "Screen changed or expired. Refresh before sending input.")
		return
	}
	if wda == nil && !s.recoverPreviewPointer(ctx, req.Peer) {
		writeCoordinateDebugTapError(w, 409, "Check the paired phone and previous contact release.")
		return
	}
	before = s.matchingIOSFrame(ctx, req.iosFrameRef, req.Refresh)
	if before == 0 {
		writeCoordinateDebugTapError(w, 409, "Screen changed during pointer recovery. Refresh before sending input.")
		return
	}
	if wda != nil {
		if err := wda.send(r.Context(), req); err != nil {
			writeCoordinateDebugTapError(w, 502, "WDA input blocked or unverified. Check the iPhone and any open alert before retrying.")
			return
		}
	} else if err := s.iosInput.send(r.Context(), req); err != nil {
		writeCoordinateDebugTapError(w, 502, "BLE action outcome unknown. Check the phone before retrying.")
		return
	}
	response := coordinateDebugTapResponse{OK: true, ActionType: req.Type}
	if req.Refresh {
		// A failed refresh never triggers another input attempt.
		if sleepWithContext(r.Context(), 180*time.Millisecond) != nil {
			return
		}
		snap, err := s.captureIOSDebug(r.Context(), req.coordinateDebugScreenshotOptions)
		if err != nil || snap.FrameSeq <= before || snap.CaptureBackend != req.Source {
			response.Error = "No new frame. Capture again."
		} else {
			response.Screenshot = &coordinateDebugPostActionScreenshotResult{coordinateDebugScreenshotResult: *snap}
		}
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(response)
}
