package agent

import (
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"image"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"aico-agent/internal/agent/screen"
	"aico-agent/internal/agent/screenprovider"
)

func TestHTTPStabilityPoll(t *testing.T) {
	var polls, full atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var request struct{ Format string }
		if json.NewDecoder(r.Body).Decode(&request) != nil || request.Format != "raw" || r.Header.Get("benchmark-task-id") != "demo" {
			t.Error("poll must preserve raw capture and task routing")
		}
		if budget := r.Header.Get("X-Aico-Stability-Grid-Ms"); budget != "" {
			if ms, err := strconv.Atoi(budget); err != nil || ms < 1 || ms > 2000 {
				t.Errorf("bad budget %q", budget)
			}
			switch polls.Add(1) {
			case 1:
				grid := make([]byte, 40*80*8)
				for i := 0; i < len(grid); i += 8 {
					binary.LittleEndian.PutUint32(grid[i:], 160)
					binary.LittleEndian.PutUint32(grid[i+4:], 2)
				}
				_, _ = w.Write([]byte(`{"ok":true,"data":{"meta":{"seq":1,"width":40,"height":80,"stride":320,"pixel_format":"luma_grid"},"image":"` + base64.StdEncoding.EncodeToString(grid) + `"}}`))
				return
			case 2:
				w.WriteHeader(http.StatusNoContent)
				return
			}
		}
		full.Add(1)
		_, _ = w.Write([]byte(`{"ok":true,"data":{"meta":{"seq":2,"width":2,"height":2,"pixel_format":"nv12"},"image":"ICAgIA=="}}`))
	}))
	defer server.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	state := &screen.ScreenState{}
	tool := NewWaitStableScreenTool(screenprovider.NewHTTP(server.URL, "demo"), ScreenStableDefaults{}, state)
	_, means, err := tool.waitFrameCapture(ctx, false)()
	if err != nil || len(means.means) != 3200 || means.means[0] != 80 {
		t.Fatalf("grid decoding failed: %v", err)
	}
	result, err := tool.wait(ctx, "{}")
	if err != nil || result.Stable || !result.OK || full.Load() != 0 {
		t.Fatalf("expired poll should finish unstable without retry: %+v %v", result, err)
	}
	// A legacy bridge can still return pixels to an opted-in client.
	for _, change := range []bool{false, true, false} {
		meta, means, err := tool.waitFrameCapture(ctx, change)()
		if err != nil || meta.PixelFormat != "nv12" || means.means[0] != 32 {
			t.Fatalf("pixel fallback: %v %v", meta, err)
		}
		if change {
			state.UpdateActiveArea(2, 2, screen.ScreenActiveArea{Width: 1, Height: 2, Valid: true})
		}
	}
	if polls.Load() != 3 || full.Load() != 3 {
		t.Fatal("conditional and cropped waits must request pixels")
	}
}

func TestStabilityStandaloneCapture(t *testing.T) {
	path := filepath.Join(t.TempDir(), "frame.sock")
	listener, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 4*time.Second)
	defer cancel()
	client := screenprovider.NewFallbackFromSources(screenprovider.NewFrameService(path), nil)
	tool := NewWaitStableScreenTool(client, ScreenStableDefaults{TimeoutMs: 500, StableMs: 1})
	done := make(chan error, 1)
	var output string
	go func() {
		var err error
		output, err = tool.Call(ctx, "{}")
		done <- err
	}()

	deadline, _ := ctx.Deadline()
	listener.SetDeadline(deadline)
	var lease net.Conn
	frames := 0
	for {
		conn, err := listener.Accept()
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		conn.SetDeadline(deadline)
		header, _, err := readUDSMessage(conn)
		var req struct {
			Method, Format string
			Timeout        int `json:"timeout_ms"`
		}
		if err != nil || json.Unmarshal(header, &req) != nil {
			t.Fatalf("request: %s %v", header, err)
		}
		switch req.Method {
		case "capture_session":
			lease = conn
			err = writeUDSMessage(conn, []byte(`{"status":"OK"}`), nil)
		case "health":
			err = writeUDSMessage(conn, []byte(`{"status":"OK","capture_mode":"on_demand","state":"RUNNING","active_capture_sessions":1}`), nil)
		case "latest_frame":
			if lease == nil {
				t.Fatal("capture started without a session")
			}
			frames++
			if frames == 1 {
				if req.Timeout <= 500 {
					t.Fatalf("cold lock got only the motion budget: %s", header)
				}
				time.Sleep(550 * time.Millisecond)
			}
			format := "nv12"
			if req.Format == "jpeg" {
				format = "jpeg"
			}
			reply := `{"status":"OK","frame":{"seq":` + strconv.Itoa(frames) + `,"pixel_format":"` + format + `","width":2,"height":2,"bytes":6}}`
			err = writeUDSMessage(conn, []byte(reply), []byte{80, 80, 80, 80, 128, 128})
		default:
			t.Fatalf("unexpected request: %s", header)
		}
		if err != nil {
			t.Fatal(err)
		}
		if req.Format == "jpeg" {
			break
		}
	}
	var result waitStableScreenObservationResult
	if err := <-done; err != nil || json.Unmarshal([]byte(output), &result) != nil || !result.Stable {
		t.Fatalf("wait after cold lock: %s, %v", output, err)
	}
	if _, err := lease.Read(make([]byte, 1)); err != io.EOF {
		t.Fatalf("capture lease not released: %v", err)
	}
}

func TestStabilityBlockedCapture(t *testing.T) {
	for _, mode := range []string{"cancel", "timeout", "observation"} {
		t.Run(mode, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "frame.sock")
			listener, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
			if err != nil {
				t.Fatal(err)
			}
			defer listener.Close()
			listener.SetDeadline(time.Now().Add(3 * time.Second))
			client := screenprovider.NewFallbackFromSources(screenprovider.NewFrameService(path), nil)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			done := make(chan error, 1)
			var result waitStableScreenResult
			go func() {
				if mode == "observation" {
					shot := NewScreenshotTool(client, &screen.ScreenState{})
					_, err := shot.Call(withProgressSample(ctx, &progressSample{}, nil), "{}")
					done <- err
					return
				}
				tool := NewWaitStableScreenTool(client, ScreenStableDefaults{TimeoutMs: 500})
				var err error
				result, err = tool.wait(ctx, "{}")
				done <- err
			}()
			for _, method := range []string{"health", "latest_frame"} {
				conn, err := listener.Accept()
				if err != nil {
					t.Fatal(err)
				}
				defer conn.Close()
				conn.SetDeadline(time.Now().Add(3 * time.Second))
				header, _, err := readUDSMessage(conn)
				var request struct {
					Method    string
					TimeoutMS int `json:"timeout_ms"`
				}
				if err != nil || json.Unmarshal(header, &request) != nil || request.Method != method {
					t.Fatalf("request %q: %v", header, err)
				}
				if method == "health" {
					if err := writeUDSMessage(conn, []byte(`{"status":"OK","capture_mode":"on_demand","state":"RUNNING"}`), nil); err != nil {
						t.Fatal(err)
					}
				} else if mode != "observation" && (request.TimeoutMS <= 0 || request.TimeoutMS > 500) {
					t.Fatalf("missing remaining budget: %s", header)
				}
			}
			if mode != "timeout" {
				cancel()
			}
			select {
			case err := <-done:
				if mode == "timeout" {
					if err != nil || !result.OK || result.Stable || result.ElapsedMs < 490 ||
						result.Reason != "capture_unavailable" || result.FramesDiffered != nil {
						t.Fatalf("timeout result=%+v err=%v", result, err)
					}
				} else if !errors.Is(err, context.Canceled) {
					t.Fatalf("canceled capture: %v", err)
				}
			case <-time.After(2 * time.Second):
				t.Fatal("blocked read outlived cancellation or stability deadline")
			}
		})
	}
}

func TestStabilityGridMatchesLocalMeansDuringSessionRecovery(t *testing.T) {
	path := filepath.Join(t.TempDir(), "frame.sock")
	listener, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	serverDone := make(chan struct{})
	go func() {
		defer close(serverDone)
		listener.SetDeadline(time.Now().Add(3 * time.Second))
		for _, method := range []string{"health", "latest_frame"} {
			conn, err := listener.Accept()
			if err != nil {
				t.Error(err)
				return
			}
			defer conn.Close()
			header, _, err := readUDSMessage(conn)
			var request struct {
				Method string
				Format string
				Fresh  bool
				Grid   screenprovider.LumaGrid `json:"luma_grid"`
			}
			if err != nil || json.Unmarshal(header, &request) != nil || request.Method != method {
				t.Errorf("request %q: %v", header, err)
				return
			}
			if method == "health" {
				err = writeUDSMessage(conn, []byte(`{"status":"OK","capture_mode":"on_demand","state":"RECOVERING","active_capture_sessions":1}`), nil)
			} else {
				grid := request.Grid
				if !request.Fresh || request.Format != "raw" || grid.SourceWidth != 200 || grid.SourceHeight != 100 ||
					grid.X != 10 || grid.Y != 0 || grid.Width != 160 || grid.Height != 100 ||
					grid.Step != 2 || grid.IgnoreTopPercent != 8 || grid.Columns != 40 || grid.Rows != 80 {
					t.Errorf("unexpected grid request %s", header)
				}
				// A horizontal ramp sampled twice per 4-pixel block, once
				// per row, after removing the top eight status rows.
				payload := make([]byte, 40*80*8)
				for i := 0; i < 40*80; i++ {
					binary.LittleEndian.PutUint32(payload[i*8:], uint32(21+8*(i%40)))
					binary.LittleEndian.PutUint32(payload[i*8+4:], 2)
				}
				err = writeUDSMessage(conn, []byte(`{"status":"OK","frame":{"seq":9,"pixel_format":"luma_grid","width":40,"height":80,"stride":320,"bytes":25600}}`), payload)
			}
			if err != nil {
				t.Error(err)
				return
			}
		}
	}()
	state := &screen.ScreenState{}
	state.UpdateActiveArea(200, 100, screen.ScreenActiveArea{X: 10, Width: 160, Height: 100, Valid: true})
	client := screenprovider.NewFallbackFromSources(screenprovider.NewFrameService(path), nil)
	tool := NewWaitStableScreenTool(client, ScreenStableDefaults{}, state)
	meta, got, err := tool.waitFrameCapture(t.Context(), false)()
	<-serverDone
	if err != nil || meta.Seq != 9 {
		t.Fatalf("capture = %v, err = %v", meta, err)
	}
	frame := lumaFrame{width: 200, height: 100, stride: 200, y: make([]byte, 200*100)}
	for i := range frame.y {
		frame.y[i] = byte(i%200 - (i%4)/2)
	}
	want := newLumaBlockMeans(frame, tapSequenceCompareRegion(state, frame))
	if !got.comparable(want) || !slices.Equal(got.means, want.means) {
		t.Fatal("grid means differ from raw-frame comparison")
	}
}

// stableTestFrame is an 80x160 luminance frame with rect painted at value.
func stableTestFrame(rect image.Rectangle, value byte) lumaFrame {
	frame := lumaFrame{width: 80, height: 160, stride: 80, y: make([]byte, 80*160)}
	for i := range frame.y {
		frame.y[i] = 40
	}
	for y := rect.Min.Y; y < rect.Max.Y; y++ {
		for x := rect.Min.X; x < rect.Max.X; x++ {
			frame.y[y*80+x] = value
		}
	}
	return frame
}

func stableTestMeans(rect image.Rectangle, value byte) lumaBlockMeans {
	return newLumaBlockMeans(stableTestFrame(rect, value), image.Rect(0, 0, 80, 160))
}

func TestStableMotionTrackerQuietOnStaticScreen(t *testing.T) {
	tracker := stableMotionTracker{threshold: defaultDiffThreshold}
	still := stableTestMeans(image.Rectangle{}, 0)
	if got := tracker.compare(still, still); !got.quiet() || got.anyChanged {
		t.Fatalf("comparison = %+v, want quiet and unchanged", got)
	}
}

// A small area that changes in every frame (a playing video tile) stops
// counting after three comparisons, so the wait can end.
func TestStableMotionTrackerIgnoresSmallContinuousMotion(t *testing.T) {
	tracker := stableMotionTracker{threshold: defaultDiffThreshold}
	video := image.Rect(10, 40, 40, 70) // about 7% of the screen
	previous := stableTestMeans(video, 100)
	var got stableMotionComparison
	for i := 0; i < stableMotionPersistentComparisons; i++ {
		current := stableTestMeans(video, byte(100+40*((i+1)%2)))
		got = tracker.compare(previous, current)
		previous = current
		if i < stableMotionPersistentComparisons-1 && got.quiet() {
			t.Fatalf("comparison %d quiet before the motion was persistent: %+v", i+1, got)
		}
	}
	if !got.quiet() || got.ignored == 0 || !got.anyChanged {
		t.Fatalf("comparison = %+v, want quiet with the video area ignored", got)
	}

	// A new change elsewhere still breaks the quiet.
	elsewhere := stableTestFrame(video, byte(100+40*((stableMotionPersistentComparisons+1)%2)))
	for y := 120; y < 150; y++ {
		for x := 10; x < 70; x++ {
			elsewhere.y[y*80+x] = 220
		}
	}
	if got := tracker.compare(previous, newLumaBlockMeans(elsewhere, image.Rect(0, 0, 80, 160))); got.quiet() {
		t.Fatalf("a new change outside the ignored motion was quiet: %+v", got)
	}
}

// Most of the screen changing in every frame is a transition, which must be
// waited out instead of ignored.
func TestStableMotionTrackerDoesNotIgnoreLargeContinuousChange(t *testing.T) {
	tracker := stableMotionTracker{threshold: defaultDiffThreshold}
	page := image.Rect(0, 20, 80, 160)
	previous := stableTestMeans(page, 100)
	for i := 0; i < stableMotionPersistentComparisons+2; i++ {
		current := stableTestMeans(page, byte(100+40*((i+1)%2)))
		if got := tracker.compare(previous, current); got.quiet() || got.ignored != 0 {
			t.Fatalf("comparison %d = %+v, want a transition that is not quiet", i+1, got)
		}
		previous = current
	}
}

func TestWaitStableScreenToolEndsWhileAVideoTileKeepsPlaying(t *testing.T) {
	video := image.Rect(10, 40, 40, 70)
	var frames []fakeWaitStableFrame
	for i := 0; i < 20; i++ {
		frames = append(frames, fakeWaitStableFrame{
			meta: frameMetadata{Seq: uint64(i + 1), Width: 80, Height: 160, Stride: 80, PixelFormat: "nv12"},
			data: append(stableTestFrame(video, byte(100+40*(i%2))).y, make([]byte, 80*80)...),
		})
	}
	tool := NewWaitStableScreenTool(&fakeWaitStableFrameClient{rawFrames: frames}, ScreenStableDefaults{TimeoutMs: 3000, StableMs: 250})
	result, err := tool.wait(context.Background(), "{}")
	if err != nil {
		t.Fatal(err)
	}
	if !result.Stable || result.IgnoredMotionBlocks == 0 || result.FramesDiffered == nil || !*result.FramesDiffered {
		t.Fatalf("result = %+v, want stable with the video tile ignored", result)
	}
	if result.ElapsedMs >= 3000 {
		t.Fatalf("elapsed_ms = %d, want the wait to end before the timeout", result.ElapsedMs)
	}
}

// The plane-reading comparison for decoded JPEG screenshots must classify
// blocks like the generic per-pixel comparison.
func TestScreenshotProgressYCbCrPathMatchesGenericPath(t *testing.T) {
	for _, changed := range []image.Rectangle{
		{},
		image.Rect(0, 0, 200, 32),
		image.Rect(20, 100, 120, 200),
		image.Rect(60, 300, 75, 316),
	} {
		before, _ := extractScreenshotImage(terminationPolicyScreenshotObservation(t, 200, 400, image.Rectangle{}))
		after, _ := extractScreenshotImage(terminationPolicyScreenshotObservation(t, 200, 400, changed))
		if _, ok := after.(*image.YCbCr); !ok {
			t.Fatalf("decoded screenshot is %T, want *image.YCbCr", after)
		}
		bounds := screenshotProgressBounds(after.Bounds())
		fast, _ := screenshotProgressBlockDiffRatio(before, after, bounds, nil)
		generic, _ := screenshotProgressBlockDiffRatio(asRGBA(before), asRGBA(after), bounds, nil)
		if diff := fast - generic; diff > 0.002 || diff < -0.002 {
			t.Fatalf("changed=%v: plane path ratio %.4f, generic %.4f", changed, fast, generic)
		}
	}
}

func asRGBA(img image.Image) *image.RGBA {
	out := image.NewRGBA(img.Bounds())
	for y := img.Bounds().Min.Y; y < img.Bounds().Max.Y; y++ {
		for x := img.Bounds().Min.X; x < img.Bounds().Max.X; x++ {
			out.Set(x, y, img.At(x, y))
		}
	}
	return out
}

type slowWaitFrameClient struct {
	fakeWaitStableFrameClient
	delay time.Duration
}

func (c *slowWaitFrameClient) LatestFrameWithFormat(format string, quality int, crop bool, hint screenprovider.CropHint) (*frameMetadata, []byte, screenCaptureInfo, error) {
	time.Sleep(c.delay)
	return c.fakeWaitStableFrameClient.LatestFrameWithFormat(format, quality, crop, hint)
}

// A capture that cannot finish before the deadline is not started, so a
// screen that never settles ends the wait near the configured timeout.
func TestWaitStableScreenToolDoesNotOverrunItsTimeout(t *testing.T) {
	var frames []fakeWaitStableFrame
	for i := 0; i < 20; i++ {
		frames = append(frames, fakeWaitStableFrame{
			meta: frameMetadata{Seq: uint64(i + 1), Width: 80, Height: 160, Stride: 80, PixelFormat: "nv12"},
			data: append(stableTestFrame(image.Rect(0, 20, 80, 160), byte(60+60*(i%2))).y, make([]byte, 80*80)...),
		})
	}
	client := &slowWaitFrameClient{fakeWaitStableFrameClient: fakeWaitStableFrameClient{rawFrames: frames}, delay: 300 * time.Millisecond}
	tool := NewWaitStableScreenTool(client, ScreenStableDefaults{TimeoutMs: 700, StableMs: 250})
	result, err := tool.wait(context.Background(), "{}")
	if err != nil {
		t.Fatal(err)
	}
	if result.Stable || result.ElapsedMs > 750 {
		t.Fatalf("result = %+v, want an unstable result within the 700ms timeout", result)
	}
}
