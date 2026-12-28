package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"testing"
	"time"

	"aico-agent/internal/agent/mnk"
	"aico-agent/internal/agent/realtimevoice"
	"aico-agent/internal/agent/screenprovider"
)

func skydiveCommand(t *testing.T, body string) realtimevoice.SkydiveCommand {
	t.Helper()
	var cmd realtimevoice.SkydiveCommand
	if err := json.Unmarshal([]byte(body), &cmd); err != nil {
		t.Fatal(err)
	}
	return cmd
}

func TestSkydiveInput(t *testing.T) {
	provider := &coordinateKeyboardRecorder{MockProvider: mnk.NewMockProvider()}
	r := &Runtime{tools: &ToolSet{mnkProvider: provider}}
	s := r.NewSkydiveInput(t.Context())
	defer s.Close()
	s.ObserveFrame(&screenprovider.FrameMetadata{Width: 1600, Height: 1001, ActiveX: 500, ActiveWidth: 601, ActiveHeight: 1001})
	for _, body := range []string{
		`{"type":"computer.move","x":{"absolute":800},"y":500}`,
		`{"type":"computer.click","x":{"relative":-150}}`,
		`{"type":"computer.drag","from":{"x":500,"y":1000},"to":{"x":1100,"y":0}}`,
		`{"type":"computer.scroll","delta_y":-120}`,
		`{"type":"computer.hold","key":"cmd"}`,
		`{"type":"computer.press","character":"a"}`,
		`{"type":"computer.release"}`,
		`{"type":"computer.text","text":"Hello!"}`,
	} {
		cmd := skydiveCommand(t, body)
		trace := &realtimevoice.SkydivePointerTrace{}
		cmd.PointerTrace = trace
		if err := s.Execute(cmd); err != nil {
			t.Fatalf("%s: %v", body, err)
		}
		switch cmd.Type {
		case "computer.click":
			clicks := provider.ClickCalls()
			if len(clicks) != 1 || trace.CursorX != 800 || trace.Target == nil || !trace.Target.Valid || trace.Target.PixelX != 650 ||
				trace.Target.NormalizedX != clicks[0].X || trace.Target.NormalizedY != clicks[0].Y {
				t.Fatalf("relative click trace disagrees with device: %+v", trace)
			}
		case "computer.drag":
			if trace.From == nil || trace.Target == nil || trace.From.NormalizedX != 0 || trace.From.NormalizedY != 1000 ||
				trace.Target.NormalizedX != 1000 || trace.Target.NormalizedY != 0 {
				t.Fatalf("missing drag endpoints: %+v", trace)
			}
		case "computer.scroll":
			if trace.ScrollY != -3 {
				t.Fatalf("wrong scroll ticks: %d", trace.ScrollY)
			}
		}
	}
	clicks := provider.ClickCalls()
	if len(clicks) != 1 || clicks[0].X != 250 || clicks[0].Y != 500 {
		t.Fatalf("cursor did not map from full-frame pixels into the active area: %+v", clicks)
	}
	swipes := provider.SwipeCalls()
	if len(swipes) != 2 || !slices.Equal(swipes[0].Path, [][2]float64{{0, 1000}, {1000, 0}}) || swipes[1].Path[0][1] <= swipes[1].Path[1][1] {
		t.Fatalf("incorrect drag or scroll: %+v", swipes)
	}
	keys := provider.KeypressCalls()
	if len(keys) != 1 || !slices.Equal(keys[0].Keys, []string{"meta", "a"}) || len(s.HeldModifiers()) != 0 || !slices.Equal(provider.texts, []string{"Hello!"}) {
		t.Fatalf("keys=%+v text=%v", keys, provider.texts)
	}
}

func TestSkydiveBottomEdgeSwipe(t *testing.T) {
	// Both phone frames ended at y=1041. The move before drag targeted
	// the dark bottom margin, not the last detected row of the display.
	for _, tc := range []struct {
		x, y, width, height uint32
		start, end          int
	}{
		{735, 28, 438, 1014, 1053, 850},
		{722, 14, 475, 1028, 1063, 800},
	} {
		t.Run(fmt.Sprint(tc.start), func(t *testing.T) {
			provider := mnk.NewMockProvider()
			r := &Runtime{tools: &ToolSet{mnkProvider: provider}}
			s := r.NewSkydiveInput(t.Context())
			defer s.Close()
			s.ObserveFrame(&screenprovider.FrameMetadata{
				Width: 1920, Height: 1080, ActiveX: tc.x, ActiveY: tc.y, ActiveWidth: tc.width, ActiveHeight: tc.height,
			})
			for i, body := range []string{
				fmt.Sprintf(`{"type":"computer.move","x":960,"y":%d}`, tc.start),
				`{"type":"computer.drag"}`,
				fmt.Sprintf(`{"type":"computer.move","x":960,"y":%d}`, tc.end),
				`{"type":"computer.release"}`,
			} {
				cmd := skydiveCommand(t, body)
				trace := &realtimevoice.SkydivePointerTrace{}
				cmd.PointerTrace = trace
				if err := s.Execute(cmd); err != nil {
					t.Fatalf("%s: %v", body, err)
				}
				if cmd.Type == "computer.drag" && trace.CursorY != 1041 {
					t.Fatalf("drag started at y=%v, want the last active row", trace.CursorY)
				}
				if i == 0 {
					if trace.Target == nil || !trace.Target.Valid || trace.Target.PixelY != float64(tc.start) || trace.Target.NormalizedY != 1000 {
						t.Fatalf("trace lost the requested or adjusted origin: %+v", trace.Target)
					}
				}
			}
			events := provider.PointerEvents()
			wantX := float64(960-tc.x) / float64(tc.width-1) * 1000
			wantY := float64(tc.end-int(tc.y)) / float64(tc.height-1) * 1000
			if len(events) != 3 || events[0].Type != "down" || events[0].X != wantX || events[0].Y != 1000 ||
				events[1].Type != "move" || events[1].Y != wantY || events[2].Type != "up" || events[2].Y != wantY {
				t.Fatalf("wrong bottom-edge swipe: %+v", events)
			}
		})
	}
}

func TestSkydiveEdgeTolerance(t *testing.T) {
	provider := mnk.NewMockProvider()
	r := &Runtime{tools: &ToolSet{mnkProvider: provider}}
	s := r.NewSkydiveInput(t.Context())
	defer s.Close()
	s.ObserveFrame(&screenprovider.FrameMetadata{Width: 1000, Height: 1000, ActiveX: 200, ActiveY: 100, ActiveWidth: 501, ActiveHeight: 801})
	for _, body := range []string{
		`{"type":"computer.click","x":168,"y":52}`,
		`{"type":"computer.click","x":{"relative":50},"y":{"relative":80}}`,
		`{"type":"computer.drag","from":{"x":732,"y":948},"to":{"x":{"relative":-50},"y":{"relative":-80}}}`,
	} {
		if err := s.Execute(skydiveCommand(t, body)); err != nil {
			t.Fatalf("%s: %v", body, err)
		}
	}
	clicks := provider.ClickCalls()
	if len(clicks) != 2 || clicks[0].X != 0 || clicks[0].Y != 0 || clicks[1].X != 100 || clicks[1].Y != 100 {
		t.Fatalf("relative movement did not start at the clamped cursor: %+v", clicks)
	}
	swipes := provider.SwipeCalls()
	if len(swipes) != 1 || !slices.Equal(swipes[0].Path, [][2]float64{{1000, 1000}, {900, 900}}) {
		t.Fatalf("wrong clamped drag origin or relative endpoint: %+v", swipes)
	}
	for _, p := range [][2]int{{167, 500}, {733, 500}, {450, 51}, {450, 949}, {732, 949}} {
		cmd := skydiveCommand(t, fmt.Sprintf(`{"type":"computer.click","x":%d,"y":%d}`, p[0], p[1]))
		if err := s.Execute(cmd); !errors.Is(err, realtimevoice.ErrSkydiveCoordinates) {
			t.Fatalf("point %v: expected rejection, got %v", p, err)
		}
	}
	if len(provider.ClickCalls()) != 2 {
		t.Fatal("out-of-tolerance click reached the device")
	}
}

func TestSkydiveBlocksUnsafeInput(t *testing.T) {
	provider := mnk.NewMockProvider()
	r := &Runtime{tools: &ToolSet{mnkProvider: provider}}
	s := r.NewSkydiveInput(t.Context())
	defer s.Close()
	frame := screenprovider.FrameMetadata{Seq: 42, Width: 800, Height: 900, ActiveX: 200, ActiveWidth: 400, ActiveHeight: 900}
	click := skydiveCommand(t, `{"type":"computer.click","x":400,"y":100}`)
	if err := s.Execute(click); err == nil {
		t.Fatal("acted before receiving a frame")
	}
	s.ObserveFrame(&frame)
	move := skydiveCommand(t, `{"type":"computer.move","x":167,"y":100}`)
	trace := &realtimevoice.SkydivePointerTrace{}
	move.PointerTrace = trace
	if err := s.Execute(move); err == nil {
		t.Fatal("accepted a point beyond the horizontal tolerance")
	}
	if trace.FrameSeq != "42" || trace.CursorX != 400 || trace.ActiveX != 200 || trace.ActiveWidth != 400 ||
		trace.Target == nil || trace.Target.Valid || trace.Target.PixelX != 167 {
		t.Fatalf("failure reset lost the rejected position or its frame: %+v", trace)
	}
	for _, body := range []string{
		`{"type":"computer.click","x":null,"y":100}`,
		`{"type":"computer.click","x":{"relative":10,"absolute":300},"y":100}`,
		`{"type":"computer.click"}`,
		`{"type":"computer.drag","path":[[1,2],[3,4]]}`,
		`{"type":"computer.confirm"}`,
		`{"type":"computer.inspect"}`,
	} {
		if err := s.Execute(skydiveCommand(t, body)); err == nil {
			t.Fatalf("accepted %s", body)
		}
	}
	release, _, _ := r.devicePermission.tryAcquire("worker")
	if release == nil {
		t.Fatal("failed input leaked device permission")
	}
	if err := s.Execute(click); err == nil {
		t.Fatal("acted while a Worker owned the device")
	}
	release()
	stale := *s.frame.Load()
	stale.at = time.Now().Add(-3 * time.Second)
	s.frame.Store(&stale)
	if err := s.Execute(click); err == nil {
		t.Fatal("acted on stale video")
	}
	s.ObserveFrame(&frame)
	s.Close()
	if err := s.Execute(click); err == nil || len(provider.ClickCalls()) != 0 || len(provider.PointerEvents()) != 0 {
		t.Fatal("unsafe command reached the provider")
	}
}

func TestSkydiveVideoOrientationRespectsWorker(t *testing.T) {
	p := mnk.NewTouchpadHIDProvider(nil, nil, nil, nil, "qwerty", nil)
	r := &Runtime{tools: &ToolSet{mnkProvider: p, touchpadTurn: &touchpadTurnCorrector{provider: p}}}
	s := r.NewSkydiveInput(t.Context())
	defer s.Close()
	frame := screenprovider.FrameMetadata{Width: 1200, Height: 800, ActiveWidth: 1200, ActiveHeight: 800, CaptureTSNS: 20}
	release, _, _ := r.devicePermission.tryAcquire("worker")
	s.ObserveFrame(&frame)
	if p.TouchpadTurn() != mnk.TouchpadUpright || s.freshFrame() != nil {
		t.Fatal("video rotated the shared provider while a Worker owned it")
	}
	release()
	s.ObserveFrame(&frame)
	if p.TouchpadTurn() != touchpadDefaultLandscapeTurn {
		t.Fatal("landscape video did not turn the touchpad")
	}
	frame.CaptureTSNS = 40
	s.ObserveFrame(&frame)
	// A preview can deliver a pre-rotation sample late, or reuse it on a
	// newer frame. Neither is evidence that the phone returned to portrait.
	frame.ActiveWidth = 400
	frame.CaptureTSNS = 30
	r.observeVideoTurn(&frame, false)
	cached := []byte(`{"width":1200,"height":800,"active_width":400,"active_height":800,"capture_ts_ns":"50","active_cached":true}`)
	if err := json.Unmarshal(cached, &frame); err != nil {
		t.Fatal(err)
	}
	r.observeVideoTurn(&frame, false)
	s.ObserveFrame(&frame)
	if p.TouchpadTurn() != touchpadDefaultLandscapeTurn || s.freshFrame() != nil {
		t.Fatal("old or cached portrait bounds overrode a newer landscape turn")
	}
	frame.ActiveCached = false
	release, _, _ = r.devicePermission.tryAcquire("")
	if release == nil {
		t.Fatal("could not start Classic contact")
	}
	r.observeVideoTurn(&frame, false)
	if p.TouchpadTurn() != touchpadDefaultLandscapeTurn {
		t.Fatal("preview reset the turn during a Classic contact")
	}
	frame.ActiveWidth = 1200
	s.ObserveFrame(&frame)
	if s.freshFrame() == nil || r.tools.touchpadTurn.lastVideoTS != 40 {
		t.Fatal("matching frame should remain usable without taking over the Classic lease")
	}
	release()
	frame.ActiveWidth = 400
	s.ObserveFrame(&frame)
	if p.TouchpadTurn() != mnk.TouchpadUpright {
		t.Fatal("portrait video with black bars kept the landscape turn")
	}
}

type skydiveRecovery struct {
	mnk.LivePointerProvider
	duringRecovery func()
}

func (p skydiveRecovery) PointerCancel(context.Context) error {
	p.duringRecovery()
	return nil
}

func TestSkydiveRechecksFrameAfterPointerRecovery(t *testing.T) {
	for _, tc := range []struct {
		body string
		want error
	}{
		{`{"type":"computer.hold","button":"left","x":100,"y":200}`, realtimevoice.ErrSkydiveFrame},
		{`{"type":"computer.drag","from":{"x":100,"y":200}}`, realtimevoice.ErrSkydiveGeometry},
	} {
		provider := mnk.NewMockProvider()
		r := &Runtime{tools: &ToolSet{mnkProvider: provider}}
		s := r.NewSkydiveInput(t.Context())
		frame := screenprovider.FrameMetadata{Width: 501, Height: 1001, ActiveWidth: 501, ActiveHeight: 1001}
		s.ObserveFrame(&frame)
		r.pointerRecovery.pointer = skydiveRecovery{duringRecovery: func() {
			frame.Stale = tc.want == realtimevoice.ErrSkydiveFrame
			frame.ActiveWidth--
			s.ObserveFrame(&frame)
		}}
		if err := s.Execute(skydiveCommand(t, tc.body)); !errors.Is(err, tc.want) {
			t.Fatalf("%s: got %v, want %v", tc.body, err, tc.want)
		}
		release, _, _ := r.devicePermission.tryAcquire("worker")
		if release == nil || len(provider.PointerEvents()) != 0 {
			t.Fatal("invalidated frame authorized a press or retained the device")
		}
		release()
		s.Close()
	}
}

func TestSkydiveDragOwnership(t *testing.T) {
	for _, end := range []string{"release", "rotation", "disconnect"} {
		t.Run(end, func(t *testing.T) {
			provider := mnk.NewMockProvider()
			r := &Runtime{tools: &ToolSet{mnkProvider: provider}}
			s := r.NewSkydiveInput(t.Context())
			defer s.Close()
			frame := screenprovider.FrameMetadata{Width: 501, Height: 1001, ActiveWidth: 501, ActiveHeight: 1001}
			s.ObserveFrame(&frame)
			if err := s.Execute(skydiveCommand(t, `{"type":"computer.drag","from":{"x":250,"y":100}}`)); err != nil {
				t.Fatal(err)
			}
			if release, _, _ := r.devicePermission.tryAcquire("worker"); release != nil {
				release()
				t.Fatal("another task could interrupt the drag")
			}
			if err := s.Execute(skydiveCommand(t, `{"type":"computer.move","y":{"relative":300}}`)); err != nil {
				t.Fatal(err)
			}
			switch end {
			case "release":
				if err := s.Execute(skydiveCommand(t, `{"type":"computer.release"}`)); err != nil {
					t.Fatal(err)
				}
			case "rotation":
				frame.Width, frame.Height = frame.Height, frame.Width
				frame.ActiveWidth, frame.ActiveHeight = frame.Width, frame.Height
				s.ObserveFrame(&frame)
				if err := s.Execute(skydiveCommand(t, `{"type":"computer.move","x":300}`)); err == nil {
					t.Fatal("moved after rotation")
				}
			case "disconnect":
				s.Close()
			}
			events := provider.PointerEvents()
			if len(events) != 3 || events[1].Y != 400 || (events[2].Type == "cancel") != (end != "release") {
				t.Fatalf("pointer events: %+v", events)
			}
			release, _, _ := r.devicePermission.tryAcquire("worker")
			if release == nil {
				t.Fatal("drag leaked device ownership")
			}
			release()
		})
	}
}
