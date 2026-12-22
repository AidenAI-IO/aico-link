package agent

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"

	"aico-agent/internal/agent/mnk"
	"nhooyr.io/websocket"
)

type coordinateKeyboardRecorder struct {
	*mnk.MockProvider
	texts []string
	fail  bool
}

func (p *coordinateKeyboardRecorder) KeyboardText(_ context.Context, text string) error {
	if p.fail {
		return errors.New("keyboard unavailable")
	}
	p.texts = append(p.texts, text)
	return nil
}

func coordinateKeyboardTestEvent(kind string) coordinatePointerEvent {
	e := pointerTestEvent(kind)
	e.X, e.Y, e.Button = nil, nil, ""
	if kind == "keyboard_tap" {
		e.Keys = []string{"ctrl", "a"}
	} else {
		e.Text = "hello world!"
	}
	return e
}

func TestCoordinateDebugKeyboardValidatesAndReleasesPermission(t *testing.T) {
	for _, kind := range []string{"keyboard_tap", "keyboard_text"} {
		for _, scenario := range []string{"valid", "bad mapping", "mixed fields", "invalid input", "worker busy", "pointer active", "canceled"} {
			t.Run(kind+"/"+scenario, func(t *testing.T) {
				p := &coordinateKeyboardRecorder{MockProvider: mnk.NewMockProvider()}
				r := &Runtime{tools: &ToolSet{mnkProvider: p}}
				s := &coordinatePointerSession{runtime: r}
				defer s.cancel()
				e := coordinateKeyboardTestEvent(kind)
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				switch scenario {
				case "bad mapping":
					e.Mapping.Active.Valid = false
				case "mixed fields":
					e.X = pointerTestFloat(0)
				case "invalid input":
					if kind == "keyboard_tap" {
						e.Keys = []string{"power"}
					} else {
						e.Text = "hello\x00"
					}
				case "worker busy":
					release, _, _ := r.devicePermission.tryAcquire("worker")
					defer release()
				case "pointer active":
					if err := s.dispatch(ctx, pointerTestEvent("pointer_down")); err != nil {
						t.Fatal(err)
					}
				case "canceled":
					cancel()
				}
				err := s.dispatch(ctx, e)
				if (err == nil) != (scenario == "valid") {
					t.Fatalf("unexpected dispatch result: %v", err)
				}
				if scenario == "valid" {
					if kind == "keyboard_tap" && !reflect.DeepEqual(p.KeypressCalls()[0].Keys, e.Keys) {
						t.Fatal("chord changed")
					}
					if kind == "keyboard_text" && !reflect.DeepEqual(p.texts, []string{e.Text}) {
						t.Fatal("text changed")
					}
				} else if len(p.KeypressCalls())+len(p.texts) != 0 {
					t.Fatal("rejected input reached device")
				}
				if scenario != "pointer active" && s.unlock != nil {
					t.Fatal("keyboard retained input lock")
				}
				if scenario == "valid" {
					if !r.configOperations.TryLock() {
						t.Fatal("keyboard retained configuration lock")
					}
					r.configOperations.Unlock()
					release, _, _ := r.devicePermission.tryAcquire("next")
					if release == nil {
						t.Fatal("keyboard retained device permission")
					}
					release()
				}
			})
		}
	}
}

func TestCoordinateDebugKeyboardBoundsAndTextFailure(t *testing.T) {
	for _, keys := range [][]string{nil, {"ctrl"}, {"a", "b"}, {"ctrl", "ctrl", "a"}, {"KEYCODE_POWER"}, {"unknown"}, {"ctrl", "shift", "alt", "meta", "a", "b"}} {
		e := coordinateKeyboardTestEvent("keyboard_tap")
		e.Keys = keys
		if validateCoordinateKeyboardEvent(e) == nil {
			t.Fatalf("accepted invalid chord: %v", keys)
		}
	}
	for _, text := range []string{"", strings.Repeat("x", 17), "中文", "a\r", "a\x7f"} {
		e := coordinateKeyboardTestEvent("keyboard_text")
		e.Text = text
		if validateCoordinateKeyboardEvent(e) == nil {
			t.Fatalf("accepted invalid text: %q", text)
		}
	}
	p := &coordinateKeyboardRecorder{MockProvider: mnk.NewMockProvider(), fail: true}
	r := &Runtime{tools: &ToolSet{mnkProvider: p, textInputHW: &textInputHardwareDeps{keyboardText: &KeyboardTextTool{textProvider: p}}}}
	s := &coordinatePointerSession{runtime: r}
	if s.dispatch(t.Context(), coordinateKeyboardTestEvent("keyboard_text")) == nil || s.unlock != nil {
		t.Fatal("failed keyboard input retained ownership")
	}
	p.fail = false
	e := coordinateKeyboardTestEvent("keyboard_text")
	e.Text = "ni hao\n\t!"
	if err := s.dispatch(t.Context(), e); err != nil {
		t.Fatal("manual text incorrectly used model text heuristics:", err)
	}
	if !reflect.DeepEqual(p.texts, []string{e.Text}) {
		t.Fatalf("manual text changed: %q", p.texts)
	}
}

func TestCoordinateDebugKeyboardManualHIDTextPreservesCaseAndReleasesKeys(t *testing.T) {
	dev, path := newTestHIDDevice(t)
	defer dev.Close()
	text := coordinateManualKeyboardText{&KeyboardTextTool{dev: dev, keyboardLayout: mnk.KeyboardLayoutQWERTY}}
	if err := text.KeyboardText(t.Context(), "A! \n"); err != nil {
		t.Fatal(err)
	}
	reports, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(reports) != 4*16 {
		t.Fatalf("missing complete taps: %x", reports)
	}
	for i, want := range [][2]byte{{2, 4}, {2, 0x1e}, {0, 0x2c}, {0, 0x28}} {
		press, release := reports[i*16:i*16+8], reports[i*16+8:i*16+16]
		if press[0] != want[0] || press[2] != want[1] || string(release) != string(make([]byte, 8)) {
			t.Fatalf("incorrect ASCII tap %d: %x", i, reports[i*16:i*16+16])
		}
	}
	before := len(reports)
	text.tool.keyboardLayout = mnk.KeyboardLayoutQWERTZ
	if text.KeyboardText(t.Context(), "prefix^suffix") == nil {
		t.Fatal("unsupported dead key accepted")
	}
	reports, err = os.ReadFile(path)
	if err != nil || len(reports) != before {
		t.Fatal("unsupported paste typed a partial prefix")
	}
}

func TestCoordinateDebugKeyboardWebSocketAcknowledgesOrderedInput(t *testing.T) {
	p := &coordinateKeyboardRecorder{MockProvider: mnk.NewMockProvider()}
	s := &Server{runtime: &Runtime{tools: &ToolSet{mnkProvider: p}}}
	server := httptest.NewServer(http.HandlerFunc(s.handleCoordinateDebugPointer))
	defer server.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	conn, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(server.URL, "http"), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close(websocket.StatusNormalClosure, "")
	_, body, err := conn.Read(ctx)
	var ready struct {
		Keyboard bool `json:"keyboard"`
		Text     bool `json:"keyboard_text"`
	}
	if err != nil || json.Unmarshal(body, &ready) != nil || !ready.Keyboard || !ready.Text {
		t.Fatalf("missing keyboard capabilities: %s %v", body, err)
	}
	for i, kind := range []string{"keyboard_text", "keyboard_tap", "keyboard_text"} {
		e := coordinateKeyboardTestEvent(kind)
		e.ID = uint64(i + 1)
		body, _ := json.Marshal(e)
		if err := conn.Write(ctx, websocket.MessageText, body); err != nil {
			t.Fatal(err)
		}
	}
	for i := 1; i <= 3; i++ {
		_, body, err := conn.Read(ctx)
		var ack struct {
			ID      int  `json:"id"`
			Success bool `json:"success"`
		}
		if err != nil || json.Unmarshal(body, &ack) != nil || !ack.Success || ack.ID != i {
			t.Fatalf("invalid keyboard acknowledgement: %s %v", body, err)
		}
	}
}

func TestCoordinateDebugKeyboardReusesIOSProfileAndReleasesAtInputBoundaries(t *testing.T) {
	for _, boundary := range []string{"blur", "disconnect", "navigation", "pointer", "invalid", "backend failure"} {
		t.Run(boundary, func(t *testing.T) {
			var events []string
			controller := newTestIOSKeyboardIsolationController(&events)
			p := &coordinateKeyboardRecorder{MockProvider: mnk.NewMockProvider()}
			r := &Runtime{tools: &ToolSet{mnkProvider: p, iosKeyboardIsolation: controller}}
			s := &coordinatePointerSession{runtime: r}
			defer s.cancel()
			for _, kind := range []string{"keyboard_text", "keyboard_tap", "keyboard_text"} {
				if err := s.dispatch(t.Context(), coordinateKeyboardTestEvent(kind)); err != nil {
					t.Fatal(err)
				}
			}
			if !reflect.DeepEqual(events, []string{"attach"}) {
				t.Fatalf("profile switched between keystrokes: %v", events)
			}
			if release, _, _ := r.devicePermission.tryAcquire("worker"); release != nil {
				release()
				t.Fatal("worker interrupted an active typing burst")
			}
			var err error
			switch boundary {
			case "blur":
				err = s.dispatch(t.Context(), coordinatePointerEvent{Type: "keyboard_release"})
			case "disconnect":
				err = s.cancel()
			case "navigation":
				e := pointerTestEvent("navigation")
				e.Action = "home"
				err = s.dispatch(t.Context(), e)
			case "pointer":
				err = s.dispatch(t.Context(), pointerTestEvent("pointer_down"))
			case "invalid":
				e := coordinateKeyboardTestEvent("keyboard_text")
				e.Mapping.Active.Valid = false
				err = s.dispatch(t.Context(), e)
			case "backend failure":
				p.fail = true
				err = s.dispatch(t.Context(), coordinateKeyboardTestEvent("keyboard_text"))
			}
			if (err != nil) != (boundary == "invalid" || boundary == "backend failure") {
				t.Fatal("unexpected boundary result:", err)
			}
			if !reflect.DeepEqual(events, []string{"attach", "detach"}) || s.keyboardBatch != nil {
				t.Fatalf("typing profile not released: %v", events)
			}
			if err := s.cancel(); err != nil {
				t.Fatal(err)
			}
			if release, _, _ := r.devicePermission.tryAcquire("worker"); release == nil {
				t.Fatal("input permission retained")
			} else {
				release()
			}
		})
	}
}

func TestCoordinateDebugKeyboardIdleReleasesIOSProfileWithoutDisconnect(t *testing.T) {
	profileEvents := make(chan string, 8)
	controller := &iosKeyboardIsolationController{run: func(_ context.Context, _ string, args ...string) ([]byte, error) {
		profileEvents <- args[0]
		return nil, nil
	}}
	p := &coordinateKeyboardRecorder{MockProvider: mnk.NewMockProvider()}
	r := &Runtime{tools: &ToolSet{mnkProvider: p, iosKeyboardIsolation: controller}}
	s := &Server{runtime: r}
	server := httptest.NewServer(http.HandlerFunc(s.handleCoordinateDebugPointer))
	defer server.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	conn, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(server.URL, "http"), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close(websocket.StatusNormalClosure, "")
	if _, _, err := conn.Read(ctx); err != nil {
		t.Fatal(err)
	}
	for id := uint64(1); id <= 2; id++ {
		e := coordinateKeyboardTestEvent("keyboard_text")
		e.ID = id
		body, _ := json.Marshal(e)
		if err := conn.Write(ctx, websocket.MessageText, body); err != nil {
			t.Fatal(err)
		}
		_, body, err := conn.Read(ctx)
		var ack struct {
			Success bool `json:"success"`
		}
		if err != nil || json.Unmarshal(body, &ack) != nil || !ack.Success {
			t.Fatalf("keyboard ack: %s %v", body, err)
		}
		for _, want := range []string{"attach", "detach"} {
			select {
			case got := <-profileEvents:
				if got != want {
					t.Fatalf("got %q, want %q", got, want)
				}
			case <-ctx.Done():
				t.Fatal("idle keyboard cleanup timed out")
			}
		}
		deadline := time.Now().Add(time.Second)
		for {
			if release, _, _ := r.devicePermission.tryAcquire("worker"); release != nil {
				release()
				break
			}
			if time.Now().After(deadline) {
				t.Fatal("idle keyboard retained permission")
			}
			time.Sleep(time.Millisecond)
		}
	}
}
