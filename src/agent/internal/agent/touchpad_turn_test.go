package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"image"
	"strings"
	"testing"

	"aico-agent/internal/agent/mnk"
	"aico-agent/internal/agent/screen"
	langtools "github.com/tmc/langchaingo/tools"
)

type fakeTouchpadTurn struct {
	*mnk.MockProvider
	turn mnk.TouchpadTurn
}

func (f *fakeTouchpadTurn) SetTouchpadTurn(turn mnk.TouchpadTurn) { f.turn = turn }
func (f *fakeTouchpadTurn) TouchpadTurn() mnk.TouchpadTurn        { return f.turn }
func (f *fakeTouchpadTurn) HoldTouch(context.Context, float64, float64, func() error) error {
	return nil
}

func TestTouchpadTurnFollowsScreenshotOrientation(t *testing.T) {
	state := &screen.ScreenState{}
	provider := &fakeTouchpadTurn{}
	c := &touchpadTurnCorrector{provider: provider, screen: state}
	jpeg := []byte{0xff}

	state.UpdateScreenshot(jpeg, 1920, 1080)
	if !c.prepare() || provider.turn != touchpadDefaultLandscapeTurn {
		t.Fatalf("landscape must start from the unconfirmed default, got %v", provider.turn)
	}
	// A touch that reacted at its mirror flips and confirms the direction.
	if _, err := c.confirm(true); err != nil {
		t.Fatal(err)
	}
	flipped := oppositeTouchpadTurn(touchpadDefaultLandscapeTurn)
	if c.prepare() || provider.turn != flipped {
		t.Fatalf("mirror report not applied: %v", provider.turn)
	}
	// No screenshot since an invalidation is not evidence of portrait.
	state.InvalidateCapture()
	if c.prepare() || provider.turn != flipped {
		t.Fatalf("unknown dimensions reset the turn: %v", provider.turn)
	}
	state.UpdateScreenshot(jpeg, 1080, 1920)
	if c.prepare() || provider.turn != mnk.TouchpadUpright {
		t.Fatalf("portrait did not reset the turn: %v", provider.turn)
	}
	if _, err := c.confirm(false); err == nil {
		t.Fatal("orientation_set in portrait must fail")
	}
	state.UpdateScreenshot(jpeg, 1920, 1080)
	if !c.prepare() || provider.turn != touchpadDefaultLandscapeTurn {
		t.Fatalf("leaving landscape must drop the confirmed direction: %v", provider.turn)
	}
}

func TestTurnCheckSequenceKeepsExplicitInterval(t *testing.T) {
	for input, want := range map[string]string{
		`{"type":"tap_sequence","points":[{"x":500,"y":500},{"x":900,"y":500}]}`:                   "1000",
		`{"type":"tap_sequence","points":[{"x":500,"y":500},{"x":900,"y":500}],"interval_ms":300}`: "300",
		`{"type":"tap","point":{"x":500,"y":500}}`:                                                 "",
	} {
		var args map[string]json.RawMessage
		if err := json.Unmarshal([]byte(withTurnCheckSequenceInterval(input)), &args); err != nil {
			t.Fatal(err)
		}
		if got := string(args["interval_ms"]); got != want {
			t.Errorf("%s: interval_ms=%q, want %q", input, got, want)
		}
	}
}

func TestTouchpadTurnResetsOnAnyPortraitScreenshot(t *testing.T) {
	state := &screen.ScreenState{}
	provider := &fakeTouchpadTurn{}
	c := &touchpadTurnCorrector{provider: provider, screen: state}
	state.SetScreenshotObserver(c.observeScreenshot)
	state.UpdateScreenshot([]byte{0xff}, 1920, 1080)
	c.prepare()
	c.remember(mnk.TouchpadTurnedLeft)
	// A portrait screenshot from any path, then landscape again: the old
	// direction must not survive as confirmed.
	state.UpdateScreenshot([]byte{0xff}, 1080, 1920)
	state.UpdateScreenshot([]byte{0xff}, 1920, 1080)
	if !c.prepare() || provider.turn != touchpadDefaultLandscapeTurn {
		t.Fatalf("turn after a portrait screenshot = %v, want unconfirmed default", provider.turn)
	}
}

func TestDeviceCLILandscapeTurnFlow(t *testing.T) {
	state := &screen.ScreenState{}
	shotJSON := terminationPolicyScreenshotObservation(t, 400, 200, image.Rectangle{})
	visual, ok := parseScreenshotObservation(shotJSON)
	if !ok {
		t.Fatal("failed to parse test screenshot")
	}
	state.UpdateScreenshot(visual.ImageBytes, 400, 200)

	provider := &fakeTouchpadTurn{MockProvider: mnk.NewMockProvider()}
	turn := &touchpadTurnCorrector{
		provider:    provider,
		screen:      state,
		orientation: func() (bool, error) { return true, nil },
	}
	touch := &TouchGestureTool{mnkProvider: provider, screen: state, turn: turn}
	shot := &stubTool{name: "screenshot", output: shotJSON}
	rt := &Runtime{
		screenState: state,
		tools: &ToolSet{
			screen:       state,
			mnkProvider:  provider,
			touchpadTurn: turn,
			tools: map[string]langtools.Tool{
				"screenshot":    shot,
				"touch_gesture": touch,
				"quick_action":  &QuickActionTool{deviceTypeFn: func() string { return "iOS" }, touch: touch},
			},
		},
	}
	srv := &Server{runtime: rt}

	// The original failure was a Home swipe followed by a blocked tap.
	for _, args := range [][]string{{"home"}, {"tap", "200", "500"}} {
		capture := &deviceCLICapture{deferObservation: true}
		res, err := executeDeviceCLI(context.Background(), srv, args, capture)
		if err != nil || !res.IsError || !actionNotDispatched(res.ToolError) || !strings.Contains(res.Error, "device-cli tap X Y --mirror-ok") {
			t.Fatalf("unconfirmed %v = (%v, %v), want unsent action with CLI guidance", args, res.ToolError, err)
		}
	}

	// 2. tap --mirror-ok succeeds, returns CLI pending note, and draws red+blue rings on final frame.
	cap2 := &deviceCLICapture{deferObservation: true}
	res2, err := executeDeviceCLI(context.Background(), srv, []string{"tap", "200", "500", "--mirror-ok"}, cap2)
	if err != nil || res2.IsError {
		t.Fatalf("mirror-ok tap = (%+v, %v), want success", res2, err)
	}
	if !strings.Contains(res2.Output, "device-cli orientation-set expected") {
		t.Fatalf("mirror-ok output = %q, want CLI orientation-set guidance", res2.Output)
	}
	if cap2.turnCheckPoint == nil || cap2.turnCheckPoint.X != 200 || cap2.turnCheckPoint.Y != 500 {
		t.Fatalf("turn check point = %+v, want (200,500)", cap2.turnCheckPoint)
	}
	// A rejected second tap in the same shell leaves the first tap visible.
	blocked, err := executeDeviceCLI(context.Background(), srv, []string{"tap", "250", "500"}, cap2)
	if err != nil || !blocked.IsError || len(cap2.calls) != 2 || !cap2.calls[1].NotDispatched {
		t.Fatalf("blocked tap = (%v, %v), calls = %+v", blocked.ToolError, err, cap2.calls)
	}
	if point := cap2.turnCheckPoint; point == nil || point.X != 200 || point.Y != 500 {
		t.Fatalf("point after blocked tap = %+v, want (200,500)", point)
	}
	if err := cap2.finishShell(context.Background(), rt, false); err != nil {
		t.Fatalf("finishShell() error = %v", err)
	}
	if bytes.Equal(cap2.frame.ImageBytes, cap2.progress.finalJPEG) {
		t.Fatal("final model frame must carry red/blue mirror rings distinct from clean progress frame")
	}

	// 3. orientation-set mirror flips & confirms the direction and does not count as a UI touch.
	cap3 := &deviceCLICapture{deferObservation: true}
	res3, err := executeDeviceCLI(context.Background(), srv, []string{"orientation-set", "mirror"}, cap3)
	if err != nil || res3.IsError {
		t.Fatalf("orientation-set = (%+v, %v), want success", res3, err)
	}
	if len(cap3.calls) != 1 || cap3.calls[0].dispatchedUIAction() {
		t.Fatalf("orientation-set must not count as a dispatched UI action: %+v", cap3.calls)
	}
	if got, want := provider.turn, oppositeTouchpadTurn(touchpadDefaultLandscapeTurn); got != want {
		t.Fatalf("turn after orientation-set mirror = %v, want %v", got, want)
	}

	// A redundant probe does not send a press or count against the UI budget.
	probe := &deviceCLICapture{deferObservation: true}
	res, err := executeDeviceCLI(context.Background(), srv, []string{"orientation-probe", "200", "500"}, probe)
	if err != nil || res.IsError || len(probe.calls) != 1 || probe.calls[0].dispatchedUIAction() {
		t.Fatalf("redundant probe = (%+v, %v), evidence = %+v", res, err, probe.calls)
	}

	// 4. Subsequent plain tap succeeds now that orientation is confirmed.
	cap4 := &deviceCLICapture{deferObservation: true}
	res4, err := executeDeviceCLI(context.Background(), srv, []string{"tap", "200", "500"}, cap4)
	if err != nil || res4.IsError {
		t.Fatalf("confirmed plain tap = (%+v, %v), want success", res4, err)
	}

	// A failure after possible dispatch must invalidate the earlier markers.
	rt.tools.tools["touch_gesture"] = &stubTool{name: "touch_gesture", err: errors.New("lost acknowledgement")}
	capture := &deviceCLICapture{deferObservation: true, turnCheckPoint: &touchGesturePostMarkerInfo{X: 200, Y: 500}}
	failed, err := executeDeviceCLI(context.Background(), srv, []string{"tap", "250", "500"}, capture)
	if err != nil || !failed.IsError || capture.turnCheckPoint != nil {
		t.Fatalf("failed tap = (%v, %v), stale point = %+v", failed.ToolError, err, capture.turnCheckPoint)
	}
}
