package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"aico-agent/internal/agent/mnk"
	"aico-agent/internal/agent/screen"
)

type coordinateControlRecordingProvider struct {
	*mnk.MockProvider
	dragStarts int
}

func (p *coordinateControlRecordingProvider) DragStart(ctx context.Context, x, y float64, button string) error {
	p.dragStarts++
	return p.MockProvider.DragStart(ctx, x, y, button)
}

func TestCoordinateDebugControlValidatesBeforeSendingInput(t *testing.T) {
	valid := coordinateControlRequest{
		FrameSeq: "123",
		Mapping:  mnk.CoordinateMapping{Width: 1920, Height: 1080, Active: screen.ScreenActiveArea{X: 656, Width: 608, Height: 1080, Valid: true}},
		Gesture:  mnk.MNKRequest{Operation: "click", Click: &mnk.ClickParams{X: 500, Y: 200, HoldMs: 600}},
	}
	for _, scenario := range []string{"valid", "offscreen", "negative hold", "long hold", "oversized source", "crop outside source", "missing mapping", "persistent drag", "long path", "long swipe"} {
		t.Run(scenario, func(t *testing.T) {
			body, _ := json.Marshal(valid)
			var req coordinateControlRequest
			_ = json.Unmarshal(body, &req)
			switch scenario {
			case "offscreen":
				req.Gesture.Click.X = 1001
			case "negative hold":
				req.Gesture.Click.HoldMs = -1
			case "long hold":
				req.Gesture.Click.HoldMs = 2001
			case "oversized source":
				req.Mapping.Width = 8193
			case "crop outside source":
				req.Mapping.Active.X = 1500
			case "missing mapping":
				req.Mapping.Active.Valid = false
			case "persistent drag":
				req.Gesture = mnk.MNKRequest{Operation: "drag_start", DragStart: &mnk.DragPointParams{X: 500, Y: 200, Button: mnk.ButtonLeft}}
			case "long path", "long swipe":
				req.Gesture = mnk.MNKRequest{Operation: "swipe", Swipe: &mnk.SwipeParams{Path: [][2]float64{{0, 0}, {1000, 1000}}, DurationMs: 100}}
				if scenario == "long path" {
					req.Gesture.Swipe.Path = make([][2]float64, 65)
				} else {
					req.Gesture.Swipe.DurationMs = 5001
				}
			}
			provider := &coordinateControlRecordingProvider{MockProvider: mnk.NewMockProvider()}
			server := &Server{runtime: &Runtime{tools: &ToolSet{mnkProvider: provider}}}
			body, _ = json.Marshal(req)
			r := httptest.NewRequest(http.MethodPost, "/api/coordinate-debug/control", bytes.NewReader(body))
			r.Header.Set("Content-Type", "application/json")
			w := httptest.NewRecorder()
			server.handleCoordinateDebugControl(w, r)
			if scenario == "valid" {
				if w.Code != http.StatusOK || len(provider.ClickCalls()) != 1 || provider.ClickCalls()[0].HoldMs != 600 || w.Header().Get("X-Control-Frame-Seq") != "123" {
					t.Fatalf("gesture not executed: status=%d body=%s clicks=%+v", w.Code, w.Body.String(), provider.ClickCalls())
				}
			} else if w.Code != http.StatusBadRequest || len(provider.ClickCalls())+len(provider.SwipeCalls())+provider.dragStarts != 0 {
				t.Fatalf("invalid gesture reached provider: status=%d body=%s", w.Code, w.Body.String())
			}
		})
	}
}

func TestCoordinateDebugControlPreservesSwipeOptionsAndRejectsChangedTouchpadTurn(t *testing.T) {
	ordinaryHID := mnk.NewHIDProvider(nil, nil, nil, nil, true, "qwerty", nil)
	if _, ok := videoControlTouchpad(ordinaryHID); ok {
		t.Fatal("ordinary HID must not require touchpad direction")
	}
	provider := mnk.NewMockProvider()
	server := &Server{runtime: &Runtime{tools: &ToolSet{mnkProvider: provider}}}
	body := `{"frame_seq":"42","mapping":{"source_width":1920,"source_height":1080,"active_area":{"x":656,"y":0,"width":608,"height":1080,"valid":true}},"gesture":{"operation":"swipe","swipe":{"path":[[100,200],[300,600],[500,800]],"duration_ms":300,"hold_before_ms":600,"hold_after_ms":200}}}`
	send := func(body string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(http.MethodPost, "/api/coordinate-debug/control", bytes.NewBufferString(body))
		r.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		server.handleCoordinateDebugControl(w, r)
		return w
	}
	if w := send(body); w.Code != http.StatusOK {
		t.Fatalf("swipe failed: %d %s", w.Code, w.Body.String())
	}
	got := provider.SwipeCalls()
	if len(got) != 1 || len(got[0].Path) != 3 || got[0].HoldBeforeMs != 600 || got[0].HoldAfterMs != 200 || got[0].DurationMs != 300 {
		t.Fatalf("swipe options lost: %+v", got)
	}
	touchpad := mnk.NewTouchpadHIDProvider(nil, nil, nil, nil, "qwerty", nil)
	touchpad.SetTouchpadTurn(mnk.TouchpadTurnedLeft)
	server.runtime.tools.mnkProvider = touchpad
	if w := send(body); w.Code != http.StatusConflict {
		t.Fatalf("stale turn must be rejected before writing: %d %s", w.Code, w.Body.String())
	}
	if w := send(body + `{}`); w.Code != http.StatusBadRequest {
		t.Fatalf("trailing JSON must be rejected: %d %s", w.Code, w.Body.String())
	}
}

func TestCoordinateDebugControlRequiresExplicitCoordinates(t *testing.T) {
	for _, gesture := range []string{
		`{"operation":"click","click":{"y":200}}`,
		`{"operation":"click","click":{"x":null,"y":200}}`,
		`{"operation":"double_click","double_click":{"x":500}}`,
		`{"operation":"double_click","double_click":{"x":500,"y":null}}`,
		`{"operation":"swipe","swipe":{"path":[[500],[600,700]],"duration_ms":100}}`,
		`{"operation":"swipe","swipe":{"path":[[null,100],[600,700]],"duration_ms":100}}`,
		`{"operation":"swipe","swipe":{"path":[[500,100,200],[600,700]],"duration_ms":100}}`,
		`{"operation":"click","click":{"x":0,"y":0}}`,
	} {
		provider := mnk.NewMockProvider()
		server := &Server{runtime: &Runtime{tools: &ToolSet{mnkProvider: provider}}}
		body := `{"frame_seq":"42","mapping":{"source_width":1920,"source_height":1080,"active_area":{"x":656,"y":0,"width":608,"height":1080,"valid":true}},"gesture":` + gesture + `}`
		r := httptest.NewRequest(http.MethodPost, "/api/coordinate-debug/control", bytes.NewBufferString(body))
		r.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		server.handleCoordinateDebugControl(w, r)
		want := http.StatusBadRequest
		if gesture == `{"operation":"click","click":{"x":0,"y":0}}` {
			want = http.StatusOK
		}
		if w.Code != want {
			t.Fatalf("gesture %s: status %d, want %d", gesture, w.Code, want)
		}
		if want == http.StatusBadRequest && len(provider.ClickCalls())+len(provider.SwipeCalls()) != 0 {
			t.Fatal("invalid coordinates reached provider")
		}
	}
}
