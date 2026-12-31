package agent

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"image/jpeg"
	"io"
	"math"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"aico-agent/internal/agent/contextmanager"
	"aico-agent/internal/agent/messages"
	"aico-agent/internal/agent/screen"
	"aico-agent/internal/agent/screenprovider"

	"github.com/tmc/langchaingo/llms"
	"github.com/tmc/langchaingo/schema"
	langtools "github.com/tmc/langchaingo/tools"
)

type fakeUIGrounder struct {
	boxes  []uiElementBox
	err    error
	width  int
	height int
	calls  int
}

func (g *fakeUIGrounder) Detect(_ context.Context, rgb []byte, width, height int) ([]uiElementBox, error) {
	if len(rgb) != width*height*3 {
		return nil, fmt.Errorf("rgb has %d bytes for %dx%d", len(rgb), width, height)
	}
	g.calls++
	g.width, g.height = width, height
	return g.boxes, g.err
}

func TestScreenshotToolGrounding(t *testing.T) {
	const width, height = 60, 120
	pixels := bytes.Repeat([]byte{240, 240, 240}, width*height)
	jpegData, err := encodeJPEG(pixels, width, height, screenshotJPEGQuality)
	if err != nil {
		t.Fatalf("encodeJPEG() error = %v", err)
	}
	newTool := func(grounder uiGrounder) (*ScreenshotTool, *screen.ScreenState) {
		state := &screen.ScreenState{}
		client := &fakeScreenshotFrameClient{
			meta: frameMetadata{Width: width, Height: height, PixelFormat: "jpeg", Bytes: uint64(len(jpegData))},
			data: jpegData,
		}
		return &ScreenshotTool{client: client, screen: state, grounder: grounder, deviceTypeFn: func() string { return "macos" }}, state
	}
	decode := func(t *testing.T, output string) (postActionScreenshotResult, screenshotGrounding, []byte) {
		t.Helper()
		var result postActionScreenshotResult
		if err := json.Unmarshal([]byte(output), &result); err != nil || result.Grounding == nil {
			t.Fatalf("output %q, %v; want a grounding field", output, err)
		}
		requireGroundingInStateMessage(t, "screenshot", output, *result.Grounding)
		image, err := base64.StdEncoding.DecodeString(result.Data)
		if err != nil {
			t.Fatalf("decode data: %v", err)
		}
		return result, *result.Grounding, image
	}

	t.Run("marks control-sized elements in screenshot pixels", func(t *testing.T) {
		grounder := &fakeUIGrounder{boxes: []uiElementBox{
			{X1: 10, Y1: 20, X2: 50, Y2: 40, Score: 0.9},
			// Covers most of the screen: a page, not a tap target.
			{X1: 0, Y1: 0, X2: 60, Y2: 100, Score: 0.8},
			{X1: 0.4, Y1: 100.2, X2: 8.6, Y2: 119.9, Score: 0.5},
		}}
		tool, state := newTool(grounder)
		output, err := tool.Call(context.Background(), `{"grounding":true}`)
		if err != nil {
			t.Fatalf("Call() error = %v", err)
		}
		result, grounded, image := decode(t, output)
		if grounder.width != width || grounder.height != height {
			t.Fatalf("detector saw %dx%d, want the %dx%d screenshot", grounder.width, grounder.height, width, height)
		}
		// Normalized 0-1000, the units touch_gesture takes natively:
		// pixel / (size-1) * 1000 on a 60x120 screenshot.
		want := []uiGroundingElement{
			{ID: 1, Center: [2]float64{508.5, 252.1}, Box: [4]float64{169.5, 168.1, 847.5, 336.1}},
			{ID: 2, Center: [2]float64{84.7, 924.4}, Box: [4]float64{0, 840.3, 152.5, 1000}},
		}
		if grounded.Error != "" || fmt.Sprint(grounded.Elements) != fmt.Sprint(want) {
			t.Fatalf("grounding = %+v, want elements %+v", grounded, want)
		}
		if bytes.Equal(image, jpegData) || result.Size != len(image) {
			t.Fatalf("image was not replaced by the marked screenshot (size %d, %d bytes)", result.Size, len(image))
		}
		marked, err := jpeg.Decode(bytes.NewReader(image))
		if err != nil || marked.Bounds().Dx() != width || marked.Bounds().Dy() != height {
			t.Fatalf("marked image = %v, %v; want %dx%d JPEG", marked.Bounds(), err, width, height)
		}
		// The shell export and visual coordinates read the image the model saw.
		latest, _, _, _, ok := state.LatestScreenshot(0)
		if !ok || !bytes.Equal(latest, image) {
			t.Fatal("screen state does not hold the marked screenshot")
		}
	})

	t.Run("failure keeps the plain screenshot", func(t *testing.T) {
		tool, _ := newTool(&fakeUIGrounder{err: errors.New("npu busy")})
		output, err := tool.Call(context.Background(), `{"grounding":true}`)
		if err != nil {
			t.Fatalf("Call() error = %v", err)
		}
		_, grounded, image := decode(t, output)
		if grounded.Error != "npu busy" || len(grounded.Elements) != 0 || !bytes.Equal(image, jpegData) {
			t.Fatalf("grounding = %+v, want plain screenshot with the error", grounded)
		}
	})

	t.Run("default leaves the screenshot unmarked", func(t *testing.T) {
		grounder := &fakeUIGrounder{}
		tool, _ := newTool(grounder)
		output, err := tool.Call(context.Background(), `{}`)
		if err != nil {
			t.Fatalf("Call() error = %v", err)
		}
		var result postActionScreenshotResult
		if err := json.Unmarshal([]byte(output), &result); err != nil || result.ActionOutput != "ok" || result.Grounding != nil || grounder.width != 0 {
			t.Fatalf("result = %+v, %v; want plain ok without detection", result, err)
		}
		toolContent, followups := (&FunctionAgent{Tools: []langtools.Tool{tool}}).observationMessagesForStep(schema.AgentStep{
			Action: schema.AgentAction{Tool: "screenshot"}, Observation: output,
		})
		if toolContent != "ok" || len(followups) != 1 || strings.Contains(followupText(followups[0]), "UI grounding") {
			t.Fatalf("tool content %q, followups %v; want ok and a plain screenshot", toolContent, followups)
		}
	})
}

func TestHelperUIGrounderProtocol(t *testing.T) {
	dir := t.TempDir()
	helper := filepath.Join(dir, "helper")
	script := fmt.Sprintf("#!/bin/sh\nAICO_UI_GROUNDING_HELPER=1 exec %q -test.run='^TestUIGroundingHelperProcess$'\n", os.Args[0])
	if err := os.WriteFile(helper, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	grounder := newHelperUIGrounder(helper, dir)
	defer grounder.Close()

	if _, err := grounder.detect(context.Background(), []byte("jpeg"), 4, 2, true); !errors.Is(err, errGroundingRGBOnly) {
		t.Fatalf("legacy helper must not receive JPEG requests: %v", err)
	}
	rgb := make([]byte, 4*2*3)
	custom := context.WithValue(context.Background(), groundingConfidenceKey{}, float32(0.5))
	if _, err := grounder.Detect(custom, rgb, 4, 2); err == nil || !strings.Contains(err.Error(), "updated") {
		t.Fatalf("legacy helper silently ignored custom confidence: %v", err)
	}
	for request := 1; request <= 2; request++ {
		boxes, err := grounder.Detect(context.Background(), rgb, 4, 2)
		if err != nil {
			t.Fatalf("Detect() #%d error = %v", request, err)
		}
		// The fake helper reports its request count, proving the process stays resident.
		want := []uiElementBox{{X1: 0, Y1: 0, X2: 4, Y2: 2, Score: float64(request)}}
		if fmt.Sprint(boxes) != fmt.Sprint(want) {
			t.Fatalf("Detect() #%d = %+v, want %+v", request, boxes, want)
		}
	}
	if _, err := grounder.Detect(context.Background(), rgb, 3, 2); err == nil {
		t.Fatal("Detect() accepted RGB data that does not match the size")
	}
}

// While UI Grounding is on the helper is loaded ahead of the first request
// and is never idled out; turning the setting off releases it.
func TestHelperUIGrounderResidency(t *testing.T) {
	dir := t.TempDir()
	helper := filepath.Join(dir, "helper")
	script := fmt.Sprintf("#!/bin/sh\nAICO_UI_GROUNDING_HELPER=1 exec %q -test.run='^TestUIGroundingHelperProcess$'\n", os.Args[0])
	if err := os.WriteFile(helper, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	grounder := newHelperUIGrounder(helper, dir)
	grounder.idleTimeout = 20 * time.Millisecond
	defer grounder.Close()
	running := func() bool {
		grounder.mu.Lock()
		defer grounder.mu.Unlock()
		return grounder.cmd != nil
	}
	waitFor := func(want bool) {
		t.Helper()
		deadline := time.Now().Add(5 * time.Second)
		for running() != want {
			if time.Now().After(deadline) {
				t.Fatalf("helper running = %v, want %v", !want, want)
			}
			time.Sleep(5 * time.Millisecond)
		}
	}

	grounder.SetResident(true)
	waitFor(true) // preloaded without any request
	if _, err := grounder.Detect(context.Background(), make([]byte, 4*2*3), 4, 2); err != nil {
		t.Fatalf("Detect() error = %v", err)
	}
	time.Sleep(10 * grounder.idleTimeout)
	if !running() {
		t.Fatal("resident helper exited after the idle timeout")
	}

	// A request whose context already ended must not kill the resident helper.
	expired, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := grounder.Detect(expired, make([]byte, 4*2*3), 4, 2); !errors.Is(err, context.Canceled) {
		t.Fatalf("Detect() with an expired context error = %v, want context.Canceled", err)
	}
	if !running() {
		t.Fatal("an expired request stopped the resident helper")
	}

	grounder.SetResident(false)
	waitFor(false) // released when the setting is turned off

	// On demand again: an explicit request starts it, and it idles out.
	if _, err := grounder.Detect(context.Background(), make([]byte, 4*2*3), 4, 2); err != nil {
		t.Fatalf("on-demand Detect() error = %v", err)
	}
	waitFor(false)
}

func TestGroundingNativeAndLocalRenderUseSameCapture(t *testing.T) {
	dir := t.TempDir()
	helper := filepath.Join(dir, "helper")
	script := fmt.Sprintf("#!/bin/sh\nAICO_UI_GROUNDING_HELPER=1 AICO_TEST_JPEG=1 exec %q -test.run='^TestUIGroundingHelperProcess$'\n", os.Args[0])
	if err := os.WriteFile(helper, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	grounder := newHelperUIGrounder(helper, dir)
	defer grounder.Close()
	const width, height = 60, 120
	plain, err := encodeJPEG(bytes.Repeat([]byte{245}, width*height*3), width, height, screenshotJPEGQuality)
	if err != nil {
		t.Fatal(err)
	}
	sock := filepath.Join(dir, "render.sock")
	listener, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	renderer := screenprovider.NewFallback(sock)
	done := make(chan error, 1)
	go func() {
		conn, err := listener.Accept()
		if err != nil {
			done <- err
			return
		}
		defer conn.Close()
		header, data, err := readUDSMessage(conn)
		var req struct {
			Method        string
			Width, Height int
			Count         int `json:"rect_count"`
		}
		if err != nil || json.Unmarshal(header, &req) != nil || req.Method != "render_grounding" ||
			req.Width != width || req.Height != height || req.Count < 9 || len(data) != req.Count*11+len(plain) ||
			!bytes.Equal(data[req.Count*11:], plain) || !bytes.Equal(data[:11], []byte{10, 0, 20, 0, 50, 0, 21, 0, 0, 229, 255}) {
			done <- fmt.Errorf("unexpected render request %s: %v", header, err)
			return
		}
		done <- writeUDSMessage(conn, []byte(`{"method":"render_grounding","status":"OK"}`), plain)
	}()
	out, elements, err := groundScreenshot(context.Background(), grounder, renderer, plain)
	if err != nil || !bytes.Equal(out, plain) || len(elements) != 1 || elements[0].Center != [2]float64{30, 30} {
		t.Fatalf("native render: %v, %+v", err, elements)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	listener.Close()
	out, local, err := groundScreenshot(context.Background(), grounder, renderer, plain)
	if err != nil || bytes.Equal(out, plain) || len(local) != 1 || local[0] != elements[0] {
		t.Fatalf("local fallback: %v, %+v", err, local)
	}
	// A custom threshold must bypass the default-only combined capture,
	// including when the helper is warm. The next request uses the default.
	client := &inlineScreenshotClient{fakeScreenshotFrameClient: &fakeScreenshotFrameClient{
		meta: frameMetadata{Width: width, Height: height, PixelFormat: "jpeg"}, data: plain,
	}}
	tool := &ScreenshotTool{client: client, grounder: grounder, deviceTypeFn: func() string { return "macos" }}
	for _, tc := range []struct {
		confidence float64
		want       int
	}{{1, 0}, {0, 2}, {0.75, 1}} {
		opts := coordinateDebugScreenshotOptions{Grounding: true, Confidence: &tc.confidence}
		raw, err := tool.Call(opts.groundingContext(context.Background()), `{"grounding":true}`)
		var result screenshotResult
		if err != nil || json.Unmarshal([]byte(raw), &result) != nil || result.Grounding == nil ||
			result.Grounding.Error != "" || len(result.Grounding.Elements) != tc.want || client.requests != 0 {
			t.Fatalf("confidence %v: grounding=%+v inline=%d err=%v", tc.confidence, result.Grounding, client.requests, err)
		}
	}
	_, local, err = groundScreenshot(context.Background(), grounder, nil, plain)
	if err != nil || len(local) != 1 {
		t.Fatalf("default after overrides: %v, %+v", err, local)
	}
}

// TestUIGroundingHelperProcess is the fake helper started by TestHelperUIGrounderProtocol.
func TestUIGroundingHelperProcess(t *testing.T) {
	if os.Getenv("AICO_UI_GROUNDING_HELPER") != "1" {
		t.Skip("helper process only")
	}
	in := bufio.NewReader(os.Stdin)
	jpegMode := os.Getenv("AICO_TEST_JPEG") == "1"
	if jpegMode {
		fmt.Println("READY 960 960 CONFIDENCE SHARED JPEG")
	} else {
		fmt.Println("READY 960 960")
	}
	for requests := 1; ; requests++ {
		command, err := in.ReadByte()
		if err != nil || command == 'Q' {
			os.Exit(0)
		}
		var size [2]uint32
		if jpegMode {
			confidence := float32(0.9)
			if command == 'C' {
				if binary.Read(in, binary.LittleEndian, &confidence) != nil {
					os.Exit(1)
				}
				command, err = in.ReadByte()
				if err != nil {
					os.Exit(1)
				}
			}
			var n uint32
			if command != 'J' || binary.Read(in, binary.LittleEndian, &size) != nil ||
				binary.Read(in, binary.LittleEndian, &n) != nil || n > 4<<20 {
				os.Exit(1)
			}
			frame, err := jpeg.Decode(io.LimitReader(in, int64(n)))
			if err != nil || uint32(frame.Bounds().Dx()) != size[0] || uint32(frame.Bounds().Dy()) != size[1] {
				os.Exit(1)
			}
			switch {
			case confidence > 0.9:
				fmt.Print("OK 0 1.0\n")
			case confidence <= 0.5:
				fmt.Print("OK 2 1.0\n10 20 50 40 0.9\n10 60 50 80 0.5\n")
			default:
				fmt.Print("OK 1 1.0\n10 20 50 40 0.9\n")
			}
			continue
		}
		if command != 'D' || binary.Read(in, binary.LittleEndian, &size) != nil {
			fmt.Println("ERR bad request")
			os.Exit(1)
		}
		if _, err := io.CopyN(io.Discard, in, int64(size[0])*int64(size[1])*3); err != nil {
			os.Exit(1)
		}
		fmt.Printf("OK 1 1.0\n0 0 %d %d %d\n", size[0], size[1], requests)
	}
}

// Under the visual coordinate protocol, touch_gesture takes screenshot pixels,
// so the wrapped screenshot tool must report grounding in the same pixels.
func TestVisualCoordinatesGroundingUsesTouchGestureUnits(t *testing.T) {
	const width, height = 60, 120
	jpegData, err := encodeJPEG(bytes.Repeat([]byte{240, 240, 240}, width*height), width, height, screenshotJPEGQuality)
	if err != nil {
		t.Fatalf("encodeJPEG() error = %v", err)
	}
	state := &screen.ScreenState{}
	screenshot := &ScreenshotTool{
		client: &fakeScreenshotFrameClient{
			meta: frameMetadata{Width: width, Height: height, PixelFormat: "jpeg", Bytes: uint64(len(jpegData))},
			data: jpegData,
		},
		screen:       state,
		grounder:     &fakeUIGrounder{boxes: []uiElementBox{{X1: 10, Y1: 20, X2: 50, Y2: 40, Score: 0.9}}},
		deviceTypeFn: func() string { return "macos" },
	}
	touch := &visualRecordingTool{name: "touch_gesture"}
	frames := newVisualCoordinates(state)
	tools := frames.wrap([]langtools.Tool{screenshot, touch})

	output, err := tools[0].Call(context.Background(), `{"grounding":true}`)
	if err != nil {
		t.Fatalf("Call() error = %v", err)
	}
	var result postActionScreenshotResult
	if err := json.Unmarshal([]byte(output), &result); err != nil || result.Grounding == nil || len(result.Grounding.Elements) != 1 {
		t.Fatalf("output %q, %v; want one grounded element", output, err)
	}
	element := result.Grounding.Elements[0]
	if element.Center != [2]float64{30, 30} || element.Box != [4]float64{10, 20, 50, 40} {
		t.Fatalf("element = %+v, want pixel center (30,30) and box (10,20,50,40)", element)
	}
	if result.Data == "" || result.ActionOutput != "ok" {
		t.Fatalf("result lost its image or action output: %+v", result.screenshotResult)
	}

	// The reported center goes into touch_gesture unchanged and reaches the
	// device as the same normalized point the plain screenshot tool reports.
	input, _ := json.Marshal(map[string]any{"type": "tap", "point": map[string]any{"x": element.Center[0], "y": element.Center[1]}})
	if _, err := tools[1].Call(context.Background(), string(input)); err != nil {
		t.Fatalf("touch_gesture Call() error = %v", err)
	}
	if len(touch.inputs) != 1 {
		t.Fatalf("touch_gesture inputs = %v", touch.inputs)
	}
	point, _ := touch.inputs[0]["point"].(map[string]any)
	x, _ := point["x"].(float64)
	y, _ := point["y"].(float64)
	if math.Abs(x-508.5) > 0.1 || math.Abs(y-252.1) > 0.1 {
		t.Fatalf("device point = %v, want the normalized element center (508.5, 252.1)", point)
	}

	// Other visual tools (keyboard_tap, quick_action, open_app, ...) return
	// grounded post-action screenshots too; they are converted the same way.
	grounded := `{"width":60,"height":120,"format":"jpeg","size":1,"data":"YQ==","action_output":"ok",` +
		`"grounding":{"elements":[{"id":1,"center":[508.5,252.1],"box":[169.5,168.1,847.5,336.1]}]}}`
	keyboard := frames.wrap([]langtools.Tool{&stubTool{name: "keyboard_tap", visual: true, output: grounded}})[0]
	output, err = keyboard.Call(context.Background(), `{"keys":["enter"]}`)
	if err != nil {
		t.Fatalf("wrapped keyboard_tap Call() error = %v", err)
	}
	var keyed postActionScreenshotResult
	if err := json.Unmarshal([]byte(output), &keyed); err != nil || keyed.Grounding == nil ||
		keyed.Grounding.Elements[0].Center != [2]float64{30, 30} {
		t.Fatalf("keyboard_tap output %q, %v; want the pixel center (30,30)", output, err)
	}
	if !keyboard.(visualObservationTool).ReturnsVisualObservation() {
		t.Fatal("wrapping keyboard_tap lost its visual observation capability")
	}
	if plain := frames.wrap([]langtools.Tool{&stubTool{name: "shell"}})[0]; plain.Name() != "shell" {
		t.Fatalf("non-visual tool = %T", plain)
	} else if _, wrapped := plain.(*visualScreenshotTool); wrapped {
		t.Fatal("non-visual tool was wrapped")
	}

	// A grounded post-action observation coming back through the wrapped
	// touch_gesture is converted to pixels as well.
	normalized := `{"width":60,"height":120,"format":"jpeg","size":1,"data":"YQ==","action_output":"ok",` +
		`"grounding":{"elements":[{"id":1,"center":[508.5,252.1],"box":[169.5,168.1,847.5,336.1]}]}}`
	gesture := frames.wrap([]langtools.Tool{&stubTool{name: "touch_gesture", output: normalized}})[0]
	output, err = gesture.Call(context.Background(), string(input))
	if err != nil {
		t.Fatalf("wrapped touch_gesture Call() error = %v", err)
	}
	var posted postActionScreenshotResult
	if err := json.Unmarshal([]byte(output), &posted); err != nil || posted.Grounding == nil || len(posted.Grounding.Elements) != 1 {
		t.Fatalf("post-action output %q, %v; want one grounded element", output, err)
	}
	if got := posted.Grounding.Elements[0]; got.Center != [2]float64{30, 30} || got.Box != [4]float64{10, 20, 50, 40} {
		t.Fatalf("post-action element = %+v, want pixel center (30,30) and box (10,20,50,40)", got)
	}
}

// requireGroundingInStateMessage checks what the model reads for a grounded
// observation: the tool result keeps the tool's own output, and the element
// list travels in the state message that carries the image.
func requireGroundingInStateMessage(t *testing.T, toolName, output string, grounding screenshotGrounding) {
	t.Helper()
	tool := &stubTool{name: toolName, visual: true}
	toolContent, followups := (&FunctionAgent{Tools: []langtools.Tool{tool}}).observationMessagesForStep(schema.AgentStep{
		Action: schema.AgentAction{Tool: toolName}, Observation: output,
	})
	if strings.Contains(toolContent, "elements") || strings.Contains(toolContent, "grounding") {
		t.Fatalf("tool content %q carries grounding; want it in the state message", toolContent)
	}
	if len(followups) != 1 {
		t.Fatalf("followups = %v, want one state message with the image", followups)
	}
	text := followupText(followups[0])
	want, _ := json.Marshal(grounding)
	if grounding.Error != "" {
		want = []byte(grounding.Error)
	}
	if !strings.Contains(text, string(want)) {
		t.Fatalf("state message %q does not carry grounding %s", text, want)
	}
}

func followupText(message llms.MessageContent) string {
	var text strings.Builder
	for _, part := range message.Parts {
		if part, ok := part.(llms.TextContent); ok {
			text.WriteString(part.Text)
		}
	}
	return text.String()
}

// Every post-action screenshot (stable-wait and fixed-delay tools alike)
// follows the live UI Grounding setting, and grounding goes into the state
// message while the tool result keeps its own output.
func TestPostActionScreenshotFollowsUIGroundingSetting(t *testing.T) {
	const width, height = 60, 120
	jpegData, err := encodeJPEG(bytes.Repeat([]byte{240, 240, 240}, width*height), width, height, screenshotJPEGQuality)
	if err != nil {
		t.Fatalf("encodeJPEG() error = %v", err)
	}
	newScreenshot := func(grounder uiGrounder) *ScreenshotTool {
		return &ScreenshotTool{
			client: &fakeScreenshotFrameClient{
				meta: frameMetadata{Width: width, Height: height, PixelFormat: "jpeg", Bytes: uint64(len(jpegData))},
				data: jpegData,
			},
			screen:       &screen.ScreenState{},
			grounder:     grounder,
			deviceTypeFn: func() string { return "macos" },
		}
	}
	wait := &stubTool{name: "wait_for_stable_screen", output: `{"ok":true,"stable":true,"elapsed_ms":5}`}
	boxes := []uiElementBox{{X1: 10, Y1: 20, X2: 50, Y2: 40, Score: 0.9}}
	enabled := true
	setting := func() bool { return enabled }
	call := func(t *testing.T, tool langtools.Tool, input string) postActionScreenshotResult {
		t.Helper()
		tool.(*postActionScreenshotTool).SetUIGroundingFunc(setting)
		output, err := tool.Call(context.Background(), input)
		if err != nil {
			t.Fatalf("Call() error = %v", err)
		}
		var result postActionScreenshotResult
		if err := json.Unmarshal([]byte(output), &result); err != nil {
			t.Fatalf("decode %q: %v", output, err)
		}
		if result.ActionOutput != "ok" {
			t.Fatalf("action_output = %q, want the tool's own output", result.ActionOutput)
		}
		if result.Grounding != nil {
			requireGroundingInStateMessage(t, tool.Name(), output, *result.Grounding)
		}
		return result
	}
	tools := map[string]func(uiGrounder) langtools.Tool{
		"stable wait (touch_gesture)": func(g uiGrounder) langtools.Tool {
			return newPostActionStableScreenshotTool(&stubTool{name: "touch_gesture", output: "ok"}, wait, newScreenshot(g), 0, ScreenStableDefaults{})
		},
		"fixed delay (enter_text)": func(g uiGrounder) langtools.Tool {
			return newPostActionScreenshotTool(&stubTool{name: "enter_text", output: "ok"}, newScreenshot(g), 0)
		},
	}
	for name, build := range tools {
		t.Run(name, func(t *testing.T) {
			enabled = true
			on := &fakeUIGrounder{boxes: boxes}
			if result := call(t, build(on), `{"type":"tap","point":{"x":500,"y":250}}`); result.Grounding == nil || len(result.Grounding.Elements) != 1 || on.width != width {
				t.Fatalf("setting on: grounding = %+v, want one element", result.Grounding)
			}
			enabled = false
			off := &fakeUIGrounder{boxes: boxes}
			if result := call(t, build(off), `{"type":"tap","point":{"x":500,"y":250}}`); result.Grounding != nil || off.width != 0 {
				t.Fatalf("setting off: grounding = %+v, detector ran = %v", result.Grounding, off.width != 0)
			}
			// A device without the detector stays plain and silent.
			enabled = true
			if result := call(t, build(nil), `{"type":"tap","point":{"x":500,"y":250}}`); result.Grounding != nil {
				t.Fatalf("no detector: grounding = %+v, want none", result.Grounding)
			}
		})
	}
}

// The screenshot attached to a user turn follows the live UI Grounding
// setting, and its element list goes into the state message text in the
// normalized coordinates used by device-cli across providers.
func TestStateHookGroundsUserTurnScreenshotWhenEnabled(t *testing.T) {
	const width, height = 60, 120
	jpegData, err := encodeJPEG(bytes.Repeat([]byte{240, 240, 240}, width*height), width, height, screenshotJPEGQuality)
	if err != nil {
		t.Fatalf("encodeJPEG() error = %v", err)
	}
	for _, tc := range []struct {
		name       string
		enabled    bool
		provider   string
		wantCenter string // "" means no grounding
	}{
		{name: "on, normalized model", enabled: true, provider: "openai", wantCenter: `"center":[508.5,252.1]`},
		{name: "on, Anthropic", enabled: true, provider: "anthropic", wantCenter: `"center":[508.5,252.1]`},
		{name: "off", enabled: false, provider: "openai"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			grounder := &fakeUIGrounder{boxes: []uiElementBox{{X1: 10, Y1: 20, X2: 50, Y2: 40, Score: 0.9}}}
			screenshot := &ScreenshotTool{
				client: &fakeScreenshotFrameClient{
					meta: frameMetadata{Width: width, Height: height, PixelFormat: "jpeg", Bytes: uint64(len(jpegData))},
					data: jpegData,
				},
				screen:       &screen.ScreenState{},
				grounder:     grounder,
				deviceTypeFn: func() string { return "macos" },
			}
			tools := &ToolSet{tools: map[string]langtools.Tool{"screenshot": screenshot}}
			enabled := tc.enabled
			// The runtime installs the live ui_grounding_enabled setting.
			runtime := NewRuntimeWithDeps(Config{InputMode: "realtime", UIGroundingEnabled: &enabled}, nil, nil, tools, NewSkillIndex())
			runtime.models = NewModelManager(ModelConfig{Provider: tc.provider, Model: "test-model"}, ProxyConfig{})
			manager, err := contextmanager.NewContextManagerFromMessageList(t.TempDir(), nil)
			if err != nil {
				t.Fatal(err)
			}
			runtime.contextManager = manager
			manager.AddAppendMessageHook(runtime.foregroundStateHook(manager))
			if err := manager.AppendMessage(messages.Message{Role: messages.MessageRoleUser, Content: "hello"}); err != nil {
				t.Fatalf("AppendMessage() error = %v", err)
			}
			state := manager.MessageListDump().Messages[0]
			if state.Role != messages.MessageRoleState || len(state.Attachments) != 1 {
				t.Fatalf("state message = %#v, want one screenshot attachment", state)
			}
			if tc.wantCenter == "" {
				if strings.Contains(state.Content, "UI grounding") || grounder.width != 0 {
					t.Fatalf("state content %q, detector ran = %v; want no grounding", state.Content, grounder.width != 0)
				}
				return
			}
			if !strings.Contains(state.Content, deviceCLIGroundingCoordinates) || !strings.Contains(state.Content, tc.wantCenter) {
				t.Fatalf("state content %q, want grounding with %s", state.Content, tc.wantCenter)
			}
		})
	}
}

type inlineScreenshotClient struct {
	*fakeScreenshotFrameClient
	pair     *screenprovider.GroundedFrame
	requests int
}

func (c *inlineScreenshotClient) ObservationJPEG(_ context.Context, _ bool, crop bool, hint screenprovider.CropHint, options screenprovider.ObservationOptions) (*frameMetadata, []byte, screenCaptureInfo, error) {
	if !options.Grounding {
		return c.LatestFrameWithFormat("jpeg", screenshotJPEGQuality, crop, hint)
	}
	c.requests++
	meta, data, info, err := c.LatestFrameWithFormat("jpeg", screenshotJPEGQuality, crop, hint)
	meta.Grounding = c.pair
	return meta, data, info, err
}

func TestScreenshotGroundingIsOptInAndCompatible(t *testing.T) {
	plain, err := encodeJPEG(bytes.Repeat([]byte{245}, 32*64*3), 32, 64, 20)
	if err != nil {
		t.Fatal(err)
	}
	marked, err := encodeJPEG(make([]byte, 32*64*3), 32, 64, 20)
	if err != nil {
		t.Fatal(err)
	}
	client := &inlineScreenshotClient{fakeScreenshotFrameClient: &fakeScreenshotFrameClient{
		meta: frameMetadata{Width: 32, Height: 64, PixelFormat: "jpeg"}, data: plain,
	}, pair: &screenprovider.GroundedFrame{JPEG: marked, Elements: []uiGroundingElement{}}}
	local := &fakeUIGrounder{}
	tool := &ScreenshotTool{client: client, grounder: local, deviceTypeFn: func() string { return "macos" }}
	for _, tc := range []struct {
		input                   string
		auto, old               bool
		wantRequests, wantLocal int
	}{
		{`{}`, false, false, 0, 0},
		{`{"grounding":true}`, false, false, 1, 0},
		{`{}`, true, false, 2, 0},
		{`{"grounding":true}`, false, true, 3, 1},
	} {
		if tc.old {
			client.pair = nil
		}
		var out string
		if tc.auto {
			out, err = tool.CallWithoutStartupWait(context.Background(), true)
		} else {
			out, err = tool.Call(context.Background(), tc.input)
		}
		v, ok := parseScreenshotObservation(out)
		wantImage := plain
		if tc.wantRequests > 0 && !tc.old {
			wantImage = marked
		}
		if err != nil || !ok || !bytes.Equal(v.ImageBytes, wantImage) || client.requests != tc.wantRequests || local.calls != tc.wantLocal ||
			(v.Result.Grounding != nil) != (tc.wantRequests > 0) {
			t.Fatalf("%+v: requests=%d local=%d result=%+v err=%v", tc, client.requests, local.calls, v.Result.Grounding, err)
		}
	}
	if client.calls != 4 {
		t.Fatalf("unexpected recapture: %d calls", client.calls)
	}
}

func TestHelperUIGrounderColdStartAfterCapture(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "helper")
	// Keep stdout open without sending READY. The marking deadline, not
	// EOF or the helper's 30s startup limit, must end this attempt.
	if err := os.WriteFile(path, []byte("#!/bin/sh\nread -r line\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	helper := newHelperUIGrounder(path, dir)
	defer helper.Close()
	plain, err := encodeJPEG(make([]byte, 60*120*3), 60, 120, 20)
	if err != nil {
		t.Fatal(err)
	}
	client := &inlineScreenshotClient{fakeScreenshotFrameClient: &fakeScreenshotFrameClient{
		meta: frameMetadata{Width: 60, Height: 120, PixelFormat: "jpeg"}, data: plain,
	}}
	shot := &ScreenshotTool{client: client, grounder: helper}
	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	_, data, _, err := shot.captureJPEG(ctx, false, false, true, nil)
	if err != nil || !bytes.Equal(data, plain) || client.requests != 0 || helper.cmd != nil {
		t.Fatalf("cold capture: err=%v, grounded requests=%d", err, client.requests)
	}
	if _, err := helper.detect(ctx, data, 60, 120, true); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("cold marking: %v", err)
	}
}

func TestDeviceCLIObservationWithBusyGrounder(t *testing.T) {
	plain, err := encodeJPEG(make([]byte, 60*120*3), 60, 120, 20)
	if err != nil {
		t.Fatal(err)
	}
	client := &inlineScreenshotClient{fakeScreenshotFrameClient: &fakeScreenshotFrameClient{
		meta: frameMetadata{Width: 60, Height: 120, PixelFormat: "jpeg"}, data: plain,
	}}
	helper := &helperUIGrounder{}
	shot := &ScreenshotTool{client: client, grounder: helper, deviceTypeFn: func() string { return "macos" }}
	tools := &ToolSet{tools: map[string]langtools.Tool{"screenshot": shot}}
	tools.SetUIGroundingFunc(func() bool { return true })
	capture := deviceCLICapture{needsScreenshot: true}
	helper.mu.Lock() // Simulate preload or another in-flight detection.
	defer helper.mu.Unlock()
	done := make(chan error, 1)
	go func() { done <- capture.finishShell(t.Context(), &Runtime{tools: tools}, true) }()
	select {
	case err := <-done:
		g := capture.frame.Result.Grounding
		if err != nil || client.calls != 1 || client.requests != 0 || !bytes.Equal(capture.frame.ImageBytes, plain) ||
			g == nil || !strings.Contains(g.Error, "busy") {
			t.Fatalf("plain fallback: err=%v, captures=%d grounded=%d result=%+v", err, client.calls, client.requests, g)
		}
	case <-time.After(time.Second):
		t.Fatal("screenshot waited for a busy detector")
	}
}

func TestDeviceCLICombinedGrounding(t *testing.T) {
	const width, height = 60, 120
	plain, err := encodeJPEG(bytes.Repeat([]byte{240}, width*height*3), width, height, 20)
	if err != nil {
		t.Fatal(err)
	}
	marked, err := encodeJPEG(make([]byte, width*height*3), width, height, 20)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name            string
		enabled, failed bool
	}{
		{"plain", false, false},
		{"grounded", true, false},
		{"detector error", true, true},
		{"late success", true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			late := tc.name == "late success"
			if late && testing.Short() {
				t.Skip("exercises the five-second final observation deadline")
			}
			path := filepath.Join(t.TempDir(), "frame.sock")
			listener, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
			if err != nil {
				t.Fatal(err)
			}
			defer listener.Close()
			done := make(chan struct{})
			go func() {
				defer close(done)
				listener.SetDeadline(time.Now().Add(5 * time.Second))
				for _, method := range []string{"health", "latest_frame"} {
					conn, err := listener.Accept()
					if err != nil {
						t.Error(err)
						return
					}
					defer conn.Close()
					header, _, err := readUDSMessage(conn)
					var req struct {
						Method, Format string
						Fresh          bool
						Grounding      *bool
						Progress       *screenprovider.ProgressRequest `json:"progress_v1"`
					}
					if err != nil || json.Unmarshal(header, &req) != nil || req.Method != method {
						t.Errorf("bad request %q: %v", header, err)
						return
					}
					if method == "health" {
						err = writeUDSMessage(conn, []byte(`{"status":"OK","capture_mode":"on_demand","state":"RUNNING"}`), nil)
					} else {
						if req.Progress == nil || req.Format != "jpeg" || !req.Fresh || (req.Grounding != nil) != tc.enabled || (req.Grounding != nil && !*req.Grounding) {
							t.Errorf("unexpected request %q", header)
						}
						body := plain
						resp := map[string]any{"status": "OK", "frame": frameMetadata{Width: width, Height: height, PixelFormat: "jpeg", Seq: 4, Bytes: uint64(len(plain))}}
						if tc.failed {
							resp["grounding"] = map[string]any{"bytes": 0, "elements": []any{}, "error": "detector busy"}
						} else if tc.enabled {
							body = append(append([]byte{}, plain...), marked...)
							resp["grounding"] = map[string]any{"bytes": len(marked), "elements": []uiGroundingElement{{ID: 1, Center: [2]float64{30, 30}, Box: [4]float64{10, 20, 50, 40}}}}
						}
						resp["progress_v1_bytes"] = progressGridBytes
						body = append(body, make([]byte, progressGridBytes)...)
						reply, _ := json.Marshal(resp)
						if late {
							time.Sleep(5100 * time.Millisecond)
						}
						err = writeUDSMessage(conn, reply, body)
					}
					if err != nil {
						t.Error(err)
						return
					}
				}
			}()
			detector := &fakeUIGrounder{}
			shot := &ScreenshotTool{client: newScreenCaptureClient(NewFrameServiceClient(path), nil), grounder: detector, deviceTypeFn: func() string { return "macos" }}
			tools := &ToolSet{tools: map[string]langtools.Tool{"screenshot": shot}}
			tools.SetUIGroundingFunc(func() bool { return tc.enabled })
			capture := deviceCLICapture{needsScreenshot: true}
			if err := capture.finishShell(context.Background(), &Runtime{tools: tools}, true); err != nil {
				t.Fatal(err)
			}
			<-done
			if detector.calls != 0 || !bytes.Equal(capture.progress.finalJPEG, plain) || len(capture.progress.final.data) != progressGridBytes {
				t.Fatal("inline response repeated detection or replaced the plain comparison frame")
			}
			g := capture.frame.Result.Grounding
			switch {
			case late:
				if g == nil || !strings.Contains(g.Error, "deadline") || !bytes.Equal(capture.frame.ImageBytes, plain) {
					t.Fatalf("lost plain JPEG after annotation deadline: %+v", g)
				}
			case tc.failed:
				if g == nil || !strings.Contains(g.Error, "detector busy") || !bytes.Equal(capture.frame.ImageBytes, plain) {
					t.Fatalf("lost plain error fallback: %+v", g)
				}
			case tc.enabled:
				if g == nil || len(g.Elements) != 1 || g.Elements[0].Center != [2]float64{508.5, 252.1} || !bytes.Equal(capture.frame.ImageBytes, marked) {
					t.Fatalf("bad combined observation: %+v", g)
				}
			default:
				if g != nil || !bytes.Equal(capture.frame.ImageBytes, plain) {
					t.Fatal("plain capture was modified")
				}
			}
		})
	}
}

func TestDeviceCLIFinalScreenshotGrounding(t *testing.T) {
	const width, height = 60, 120
	jpegData, err := encodeJPEG(bytes.Repeat([]byte{240, 240, 240}, width*height), width, height, screenshotJPEGQuality)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name    string
		enabled bool
		failure error
	}{
		{name: "final capture", enabled: true},
		{name: "disabled"},
		{name: "detector failure", enabled: true, failure: errors.New("detector unavailable")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := &fakeScreenshotFrameClient{
				meta: frameMetadata{Width: width, Height: height, PixelFormat: "jpeg", Bytes: uint64(len(jpegData))},
				data: jpegData,
			}
			grounder := &fakeUIGrounder{boxes: []uiElementBox{{X1: 10, Y1: 20, X2: 50, Y2: 40, Score: 0.9}}, err: tc.failure}
			shot := &ScreenshotTool{client: client, grounder: grounder, deviceTypeFn: func() string { return "macos" }}
			tools := &ToolSet{tools: map[string]langtools.Tool{"screenshot": shot}}
			tools.SetUIGroundingFunc(func() bool { return tc.enabled })
			rt := &Runtime{tools: tools}
			capture := deviceCLICapture{needsScreenshot: true}
			const wantCaptures = 1
			if err := capture.finishShell(context.Background(), rt, true); err != nil {
				t.Fatal(err)
			}
			wantDetections := 0
			if tc.enabled {
				wantDetections = 1
			}
			if client.calls != wantCaptures || grounder.calls != wantDetections {
				t.Fatalf("captures=%d, detections=%d; want %d, %d", client.calls, grounder.calls, wantCaptures, wantDetections)
			}
			state := deviceCLIStateMessages(capture.frame, deviceCLIZoom{})
			if len(state) != 1 || len(state[0].Parts) != 2 {
				t.Fatal("expected one final image and its caption")
			}
			caption := followupText(state[0])
			_, data, ok := telemetryDataURL(state[0].Parts[1].(llms.ImageURLContent).URL)
			wantMarked := tc.enabled && tc.failure == nil
			if !ok || bytes.Equal(data, jpegData) == wantMarked {
				t.Fatalf("attached image marked=%v; want %v", !bytes.Equal(data, jpegData), wantMarked)
			}
			if wantMarked && (!strings.Contains(caption, `"center":[508.5,252.1]`) || !strings.Contains(caption, "normalized device-cli coordinates")) {
				t.Fatalf("caption missing normalized grounding: %s", caption)
			}
			if !tc.enabled && strings.Contains(caption, "UI grounding") {
				t.Fatalf("disabled grounding appeared in caption: %s", caption)
			}
			if tc.failure != nil && !strings.Contains(caption, tc.failure.Error()) {
				t.Fatalf("caption missing detector failure: %s", caption)
			}
		})
	}
}
