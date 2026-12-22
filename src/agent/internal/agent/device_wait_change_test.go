package agent

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"image"
	"net/http"
	"net/http/httptest"
	"testing"
	"testing/synctest"
	"time"

	"aico-agent/internal/agent/screen"
	"aico-agent/internal/agent/screenprovider"

	"github.com/tmc/langchaingo/schema"
	langtools "github.com/tmc/langchaingo/tools"
)

// Raw samples never touch the screenshot cache.
type changeFrames struct {
	calls int
	frame func(int) lumaFrame
}

func (f *changeFrames) LatestFrameWithFormat(format string, _ int, _ bool, _ screenprovider.CropHint) (*frameMetadata, []byte, screenCaptureInfo, error) {
	if format != "raw" {
		return nil, nil, screenCaptureInfo{}, errors.New("unexpected screenshot")
	}
	f.calls++
	frame := f.frame(f.calls)
	return &frameMetadata{
		Seq: uint64(f.calls), Width: uint32(frame.width), Height: uint32(frame.height),
		Stride: uint32(frame.stride), PixelFormat: "nv12",
	}, frame.y, screenCaptureInfo{}, nil
}

func TestDeviceCLIWaitChangePolling(t *testing.T) {
	for _, tc := range []struct {
		name    string
		changed bool
		stable  bool
		frame   func(int) lumaFrame
	}{
		{"quiet loading page", false, true, func(int) lumaFrame { return stableTestFrame(image.Rectangle{}, 0) }},
		{"status bar", false, true, func(i int) lumaFrame { return stableTestFrame(image.Rect(0, 0, 80, 12), byte(i*20)) }},
		{"pointer", false, true, func(i int) lumaFrame { return stableTestFrame(image.Rect(37, 77, 44, 84), byte(i*20)) }},
		{"continuous tile", false, true, func(i int) lumaFrame { return stableTestFrame(image.Rect(10, 40, 40, 70), byte(100+40*(i%2))) }},
		{"transition still moving", true, false, func(i int) lumaFrame { return stableTestFrame(image.Rect(0, 0, 80, 160), byte(20*i)) }},
		{"delayed transition", true, true, func(i int) lumaFrame {
			if i <= 3 {
				return stableTestFrame(image.Rectangle{}, 0)
			}
			return stableTestFrame(image.Rect(0, 40, 80, 140), 220)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				frames := &changeFrames{frame: tc.frame}
				wait := NewWaitStableScreenTool(frames, ScreenStableDefaults{})
				wait.pointer = &pointerTracker{last: &normalizedPoint{X: 500, Y: 500}}
				got, err := wait.waitChange(t.Context(), 1500*time.Millisecond, progressSample{}, nil)
				early := tc.changed && tc.stable
				if err != nil || got.Samples != frames.calls || got.Samples == 0 || got.Reason != "" ||
					got.Changed != tc.changed || got.Stable != tc.stable ||
					got.TimedOut == early || (got.ElapsedMs < 1500) != early || got.ElapsedMs > 1500 {
					t.Fatalf("change result=%+v error=%v", got, err)
				}
				if early && got.ElapsedMs < 450+250 {
					t.Fatalf("did not confirm stability after transition: %+v", got)
				}
			})
		})
	}
}

func TestDeviceCLIWaitChangeUnavailable(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		frames := &changeFrames{frame: func(int) lumaFrame { return lumaFrame{} }}
		wait := NewWaitStableScreenTool(frames, ScreenStableDefaults{})
		rt := &Runtime{tools: &ToolSet{tools: map[string]langtools.Tool{"wait_for_stable_screen": wait}}}
		resp, err := executeDeviceCLI(t.Context(), &Server{runtime: rt}, []string{"wait", "--change", "300"}, &deviceCLICapture{})
		var got changeWaitResult
		if err != nil || json.Unmarshal([]byte(resp.Output), &got) != nil || frames.calls == 0 ||
			got.Samples != 0 || got.Reason != "capture_unavailable" || !got.TimedOut || got.Stable || got.Changed {
			t.Fatalf("unavailable wait: %q, err=%v", resp.Output, err)
		}
	})
}

func TestDeviceCLIWaitChangePreviousObservation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		state := &screen.ScreenState{}
		frames := &changeFrames{frame: func(int) lumaFrame {
			return stableTestFrame(image.Rect(0, 0, 80, 160), 220)
		}}
		wait := NewWaitStableScreenTool(frames, ScreenStableDefaults{}, state)
		shot := &stubTool{name: "screenshot", output: terminationPolicyScreenshotObservation(t, 80, 160, image.Rectangle{})}
		rt := &Runtime{screenState: state, tools: &ToolSet{tools: map[string]langtools.Tool{
			"screenshot": shot, "wait_for_stable_screen": wait,
		}}}
		// The previous unmarked frame was dark. The UI changed before the
		// model issued its next command, so all polling samples are identical.
		ctx := context.WithValue(t.Context(), deviceCLIRuntimeKey{}, rt)
		call := func(command string) ToolResult {
			return executeToolCall(ctx, ToolCallExecution{
				Specs:  NewToolSpecs([]langtools.Tool{&ShellTool{deviceCLI: true}}),
				Action: schema.AgentAction{Tool: "shell", ToolInput: jsonString(map[string]string{"command": command})},
			}).Result
		}
		if got := call("device-cli look"); got.IsError() || len(shot.inputs) != 1 {
			t.Fatal("could not capture the reference")
		}
		got := call("device-cli wait --change 1500")
		var result changeWaitResult
		if got.IsError() || json.Unmarshal([]byte(got.Output), &result) != nil || !result.Changed ||
			result.TimedOut || !result.Stable || result.ElapsedMs >= 1500 || len(shot.inputs) != 2 ||
			len(got.deviceFrame.ImageBytes) == 0 || len(got.deviceCalls) != 1 || got.deviceCalls[0].dispatchedUIAction() {
			t.Fatalf("wait=%q calls=%+v screenshots=%d", got.Output, got.deviceCalls, len(shot.inputs))
		}
		state.InvalidateCapture()
		got = call("device-cli wait --change 500")
		if got.IsError() || json.Unmarshal([]byte(got.Output), &result) != nil || result.Changed ||
			!result.TimedOut || result.ElapsedMs != 500 || len(shot.inputs) != 3 || len(got.deviceFrame.ImageBytes) == 0 {
			t.Fatalf("invalidated reference or missing timeout observation: %q", got.Output)
		}
	})
}

func TestDeviceCLIWaitChangeCompactReference(t *testing.T) {
	const w, h = 498, 1080
	frame := lumaFrame{width: w, height: h, stride: w, y: make([]byte, w*h)}
	for i := range frame.y {
		frame.y[i] = byte(i / w)
	}
	// Progress v1 samples start at row 87, not stability's default 86.
	data := make([]byte, progressGridBytes)
	for y := 0; y < 80; y++ {
		for x := 0; x < 40; x++ {
			var sum uint32
			for j := 87 + 993*y/80; j < 87+993*(y+1)/80; j += 2 {
				for i := w * x / 40; i < w*(x+1)/40; i += 2 {
					sum += uint32(frame.y[j*w+i])
				}
			}
			binary.LittleEndian.PutUint32(data[(y*40+x)*12:], sum)
		}
	}
	sample := progressSample{request: screenprovider.ProgressRequest{TapX: -1, TapY: -1}}
	sample.set(w, h, data)
	means, bounds := sample.waitMeans()
	want := sampleLumaBlocks(frame, image.Rect(0, 87, w, h))
	if bounds != image.Rect(0, 0, w, h) || !means.comparable(want) {
		t.Fatal("missing compact baseline")
	}
	for i, value := range means.means {
		if value != want.means[i] {
			t.Fatalf("block %d: got %f, want %f", i, value, want.means[i])
		}
	}
}

func TestDeviceCLIWaitChangeCancellationAndPermission(t *testing.T) {
	frames := &changeFrames{frame: func(int) lumaFrame { return stableTestFrame(image.Rectangle{}, 0) }}
	wait := NewWaitStableScreenTool(frames, ScreenStableDefaults{})
	rt := &Runtime{tools: &ToolSet{tools: map[string]langtools.Tool{"wait_for_stable_screen": wait}}}
	s := &Server{runtime: rt}
	release, _, _ := rt.devicePermission.tryAcquire("worker")
	w := httptest.NewRecorder()
	s.handleDeviceCLIWait(w, httptest.NewRequest(http.MethodPost, "/api/device-cli/wait", bytes.NewBufferString(`["wait","--change","50"]`)))
	release()
	var response ToolInvokeResponse
	if json.Unmarshal(w.Body.Bytes(), &response) != nil || !response.IsError || frames.calls != 0 {
		t.Fatalf("busy device polled: %s", w.Body)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Millisecond)
	defer cancel()
	capture := &deviceCLICapture{deferObservation: true}
	_, err := executeDeviceCLI(ctx, s, []string{"wait", "--change", "30000"}, capture)
	if !errors.Is(err, context.DeadlineExceeded) || capture.needsScreenshot || len(capture.calls) != 0 {
		t.Fatalf("canceled wait recorded as successful: %v", err)
	}
}
