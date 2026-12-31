package agent

import (
	"aico-agent/internal/agent/mnk"
	"aico-agent/internal/agent/screen"
	"aico-agent/internal/logging"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/draw"
	"image/jpeg"
	"math"
	"strings"
	"sync/atomic"
	"time"

	langtools "github.com/tmc/langchaingo/tools"
)

const postActionScreenshotDelay = time.Second
const postActionCompletedDetail = "action_completed"
const actionDispatchedDetail = "action_dispatched"

func actionNotDispatched(err *ToolError) bool {
	return err != nil && err.Details[actionDispatchedDetail] == false
}

func actionNotDispatchedErrorf(ctx context.Context, code, format string, args ...any) string {
	te := NewToolErrorWithDetails(code, fmt.Sprintf(format, args...), map[string]any{actionDispatchedDetail: false})
	SetToolError(ctx, te)
	return toolErrorString(te)
}

type postActionScreenshotResult struct {
	screenshotResult
	ActionOutput  string   `json:"action_output"`
	ScreenStable  *bool    `json:"screen_stable,omitempty"`
	StableWaitMs  *int64   `json:"stable_wait_ms,omitempty"`
	ScreenChanged *bool    `json:"screen_changed,omitempty"`
	LastDiff      *float64 `json:"last_diff,omitempty"`
	// FramesDiffered is only read from wait_for_stable_screen observations,
	// which share this shape.
	FramesDiffered *bool `json:"frames_differed,omitempty"`
}

type touchGesturePostMarkerInfo struct {
	Type string  `json:"type"`
	X    float64 `json:"x"`
	Y    float64 `json:"y"`
}

// stripScreenshotData removes the base64 payload while retaining metadata used
// by session memory, logs, and tool consumers.
func stripScreenshotData(content string) string {
	var result postActionScreenshotResult
	if err := json.Unmarshal([]byte(content), &result); err != nil || result.Data == "" {
		return content
	}
	format := strings.TrimSpace(result.Format)
	if format == "" {
		format = "jpeg"
	}
	compact := map[string]interface{}{
		"width":  result.Width,
		"height": result.Height,
		"format": format,
		"size":   result.Size,
	}
	if strings.TrimSpace(result.ActionOutput) != "" {
		compact["action_output"] = result.ActionOutput
	}
	if result.Grounding != nil {
		compact["grounding"] = result.Grounding
	}
	if result.ScreenStable != nil {
		compact["screen_stable"] = *result.ScreenStable
	}
	if result.StableWaitMs != nil {
		compact["stable_wait_ms"] = *result.StableWaitMs
	}
	if result.ScreenChanged != nil {
		compact["screen_changed"] = *result.ScreenChanged
	}
	if result.LastDiff != nil {
		compact["last_diff"] = *result.LastDiff
	}
	data, err := json.Marshal(compact)
	if err != nil {
		return content
	}
	return string(data)
}

type postActionScreenshotTool struct {
	inner      langtools.Tool
	waitStable langtools.Tool
	screenshot langtools.Tool
	delay      time.Duration
	waitInput  string
	defaults   ScreenStableDefaults
	// pointer is set for pointer tools in absolute mouse mode; the pointer's
	// own movement is excluded from screen_changed.
	pointer *pointerTracker
	// Shared by copies of the touch tool across split drag shells.
	dragHeld *atomic.Bool
	// screen is set for pointer tools: an action is not sent when the screen
	// turned between portrait and landscape after the screenshot the model
	// chose its coordinates on.
	screen *screen.ScreenState
	// grounding reports the live ui_grounding_enabled setting. When it is on,
	// the final screenshot is marked with Set-of-Mark boxes so the model can
	// tap a detected element's center. Nil means off.
	grounding func() bool
}

// postActionGroundingDescription tells the model how to read a grounded
// post-action screenshot. It stays in the description whatever the setting,
// so the tool list does not change when UI Grounding is toggled.
const postActionGroundingDescription = " When UI Grounding is on, the final screenshot carries numbered boxes around detected interface components, and the state message with it lists each element's id, center and box in touch_gesture coordinates."

// screenshotResultGrounder grounds an already captured screenshot result.
// The screenshot tool implements it; stand-ins without a detector do not.
type screenshotResultGrounder interface {
	groundResult(ctx context.Context, result *screenshotResult)
}

type stableScreenWaiter interface {
	wait(context.Context, string) (waitStableScreenResult, error)
}

type unstableScreenRecoverer interface {
	recoverAfterUnstableScreen(context.Context, string) error
}

func newPostActionScreenshotTool(inner langtools.Tool, screenshot langtools.Tool, delay time.Duration) langtools.Tool {
	return newPostActionStableScreenshotTool(inner, nil, screenshot, delay, ScreenStableDefaults{})
}

func newPostActionStableScreenshotTool(inner langtools.Tool, waitStable langtools.Tool, screenshot langtools.Tool, delay time.Duration, defaults ScreenStableDefaults) langtools.Tool {
	t := &postActionScreenshotTool{
		inner:      inner,
		waitStable: waitStable,
		screenshot: screenshot,
		delay:      delay,
		waitInput:  defaults.InputJSON(),
		defaults:   defaults,
	}
	if inner.Name() == "touch_gesture" {
		t.dragHeld = new(atomic.Bool)
	}
	return t
}

// SetUIGroundingFunc installs the live ui_grounding_enabled setting.
func (t *postActionScreenshotTool) SetUIGroundingFunc(enabled func() bool) {
	if t != nil {
		t.grounding = enabled
	}
}

// groundingEnabled reports the live setting; false when none is installed.
func (t *postActionScreenshotTool) groundingEnabled() bool {
	return t != nil && t.grounding != nil && t.grounding()
}

func (t *postActionScreenshotTool) Name() string {
	return t.inner.Name()
}

func (t *postActionScreenshotTool) Description() string {
	if t.waitStable != nil {
		description := t.inner.Description() + " On successful execution, captures a pre-action baseline, waits for the screen to become stable (or until the configured timeout), and returns the final screenshot observation. screen_changed compares the pre-action baseline with the final stable screenshot using meaningful structural change detection; it ignores the top status area and minor image noise. When screen_changed=false and the action was expected to change the UI, do not assume success and inspect the screenshot before answering or repeating. screen_stable=false means the screen was still changing (for example during video playback) but the screenshot was still captured."
		return description + postActionGroundingDescription
	}
	return fmt.Sprintf(
		"%s Captures a pre-action baseline and, on successful execution, waits %s before returning the final screenshot observation. screen_changed reports meaningful structural change between those screenshots while ignoring the top status area and minor image noise.",
		t.inner.Description(),
		t.delay,
	) + postActionGroundingDescription
}

func (t *postActionScreenshotTool) ReturnsVisualObservation() bool {
	return true
}

func (t *postActionScreenshotTool) ArgsSchema() map[string]any {
	structured, ok := t.inner.(structuredInputTool)
	if !ok {
		return nil
	}
	return structured.ArgsSchema()
}

func (t *postActionScreenshotTool) Call(ctx context.Context, input string) (string, error) {
	touchscreenRCALogf("post_action start inner=%q input_len=%d", t.inner.Name(), len(input))
	timing := postActionTiming{tool: t.inner.Name(), started: time.Now()}
	defer timing.log()
	cli, _ := ctx.Value(deviceCLICaptureKey{}).(*deviceCLICapture)
	deferObservation := cli != nil && cli.deferObservation
	seenWidth, seenHeight, seenOK := t.screen.ScreenshotDimensions()
	// An unconfirmed landscape touch is observed as early as possible: its
	// reaction shows the turn direction and can fade within seconds, so the
	// baseline comparison and grounding are skipped and the screen is read
	// shortly after the touch instead of after a stable-screen wait.
	turnPending := false
	if reporter, ok := t.inner.(landscapeTurnChecker); ok {
		turnPending = reporter.landscapeTurnCheck(input)
	}
	var baselineImage image.Image
	release := releasesHeldContact(t.inner.Name(), input)
	checkOrientation := seenOK && !release
	if deferObservation && t.screen != nil && !release {
		// Baseline captures also update screen state. Keep comparing to the
		// orientation from the start of the shell (or first available frame).
		if cli.guardDimensions[0] == 0 && seenOK {
			cli.guardDimensions = [2]int{seenWidth, seenHeight}
		}
		seenWidth, seenHeight = cli.guardDimensions[0], cli.guardDimensions[1]
		checkOrientation = seenWidth > 0 && seenHeight > 0
	}
	if !turnPending && (!deferObservation || checkOrientation) {
		if waiter, ok := t.waitStable.(*WaitStableScreenTool); ok && !deferObservation {
			// The baseline itself waits for lock. Keep it through the final frame.
			defer beginStabilityCapture(ctx, waiter.client, false)()
		}
		var baselineOutput string
		var plain []byte
		baselineCtx := ctx
		if deferObservation && !cli.progress.started {
			baselineCtx = withProgressSample(ctx, &cli.progress.baseline, pointerTapPoint(t.inner.Name(), input))
		}
		baselineOutput, plain = t.captureBaseline(baselineCtx)
		var bounds image.Rectangle
		if deferObservation {
			// The dispatch guard only needs orientation. Decode pixels later,
			// once per shell, only if the final screen is fit for comparison.
			if cfg, err := jpeg.DecodeConfig(bytes.NewReader(plain)); err == nil {
				bounds = image.Rect(0, 0, cfg.Width, cfg.Height)
				if !cli.progress.started {
					cli.progress.baselineJPEG = plain
				}
			}
		} else if len(plain) != 0 {
			if img, err := jpeg.Decode(bytes.NewReader(plain)); err == nil {
				baselineImage, bounds = img, img.Bounds()
			}
		}
		timing.mark(&timing.baselineMs)
		if checkOrientation && !bounds.Empty() {
			if (seenWidth > seenHeight) != (bounds.Dx() > bounds.Dy()) {
				return t.turnedScreenResult(ctx, seenWidth, seenHeight, bounds, baselineOutput), nil
			}
		}
	}
	pointerBefore := t.pointer.current()
	if deferObservation {
		cli.progress.started = true
		// A preceding keyboard action has no pointer tracker. Snapshot the
		// shared position just before the first tool that can move it.
		if t.pointer != nil && !cli.progress.pointerStarted {
			cli.progress.pointerStarted = true
			cli.progress.pointerBefore = pointerBefore
		}
	}
	actionOutput, err := t.inner.Call(ctx, input)
	timing.mark(&timing.actionMs)
	if err != nil {
		touchscreenRCALogf("post_action inner error inner=%q err_type=%T", t.inner.Name(), err)
		return "", err
	}
	touchscreenRCALogf("post_action inner completed inner=%q output_len=%d", t.inner.Name(), len(actionOutput))
	if te := ToolErrorFromContext(ctx); te != nil {
		touchscreenRCALogf("post_action inner tool_error inner=%q code=%q category=%q", t.inner.Name(), te.Code, te.Category)
		return toolErrorString(te), nil
	}
	if legacyToolOutputLooksLikeError(actionOutput) {
		trimmed := strings.TrimSpace(actionOutput)
		te := NewToolError(CodeToolExecutionFailed, strings.TrimSpace(trimmed[len("error:"):]))
		SetToolError(ctx, te)
		return toolErrorString(te), nil
	}

	// Arm recovery only after the provider actually accepted drag_start, before
	// waiting or capturing can fail. CLI commands own the guard through their
	// final response; direct tool calls own it through this observation.
	drag, _ := ctx.Value(compositeDragKey{}).(*compositeDrag)
	var startPoint *normalizedPoint
	localDrag := drag == nil
	if t.inner.Name() == "touch_gesture" {
		startPoint = dragStartRecoveredPoint(input)
		if release {
			t.dragHeld.Store(false)
			if drag != nil {
				drag.release = nil
			}
		} else if recoverer, ok := t.inner.(unstableScreenRecoverer); ok && startPoint != nil {
			t.dragHeld.Store(true)
			if localDrag {
				drag = &compositeDrag{}
				defer drag.cleanup(ctx)
			}
			drag.release = func(cleanupCtx context.Context) error {
				if err := recoverer.recoverAfterUnstableScreen(cleanupCtx, input); err != nil {
					return err
				}
				t.dragHeld.Store(false)
				t.pointer.set(startPoint)
				return nil
			}
		}
	}

	pointerAfter := pointerFinalPoint(t.inner.Name(), input, actionOutput)
	t.pointer.set(pointerAfter)
	if deferObservation {
		if t.pointer != nil {
			cli.progress.pointerAfter = pointerAfter
			cli.progress.tap = pointerTapPoint(t.inner.Name(), input)
		}
		return actionOutput, nil
	}

	reportToolProgress(ctx, ToolProgress{Key: toolProgressWaitStableScreen})
	var waitResult waitStableScreenResult
	waitStable := t.waitStable != nil && !turnPending
	delay := t.delay
	if turnPending {
		delay = touchpadTurnPendingObserveDelay
	}
	if waitStable {
		touchscreenRCALogf("post_action wait_stable start inner=%q", t.inner.Name())
		if waiter, ok := t.waitStable.(stableScreenWaiter); ok {
			waitResult, err = waiter.wait(ctx, "{}")
			if err != nil {
				touchscreenRCALogf("post_action wait_stable error inner=%q err_type=%T", t.inner.Name(), err)
				return postActionErrorResultf(ctx, postActionErrorCode(err), "%s completed with output %q, but stable-screen wait failed: %v", t.inner.Name(), actionOutput, err), nil
			}
		} else {
			waitOutput, err := t.waitStable.Call(ctx, t.waitInput)
			if err != nil {
				touchscreenRCALogf("post_action wait_stable call error inner=%q err_type=%T", t.inner.Name(), err)
				return postActionErrorResultf(ctx, postActionErrorCode(err), "%s completed with output %q, but stable-screen wait failed: %v", t.inner.Name(), actionOutput, err), nil
			}
			if te := ToolErrorFromContext(ctx); te != nil {
				return wrapPostActionSubtoolError(ctx, te, "%s completed with output %q, but stable-screen wait failed: %s", t.inner.Name(), actionOutput, te.Message), nil
			}
			if legacyToolOutputLooksLikeError(waitOutput) {
				return postActionErrorResultf(ctx, CodeToolExecutionFailed, "%s completed with output %q, but stable-screen wait failed: %s", t.inner.Name(), actionOutput, waitOutput), nil
			}
			if err := json.Unmarshal([]byte(waitOutput), &waitResult); err != nil {
				return postActionErrorResultf(ctx, CodeToolExecutionFailed, "%s completed with output %q, but stable-screen wait returned invalid JSON: %v", t.inner.Name(), actionOutput, err), nil
			}
			if !waitResult.OK {
				return postActionErrorResultf(ctx, CodeToolExecutionFailed, "%s completed with output %q, but stable-screen wait failed: %s", t.inner.Name(), actionOutput, waitOutput), nil
			}
		}
		resolved := t.defaults.Resolved()
		timing.mark(&timing.waitMs)
		timing.stable = &waitResult.Stable
		logging.Infof("agent", "tools_post_action_screenshot", "stable-screen: tool=%s timeout_ms=%d elapsed_ms=%d stable=%v", t.inner.Name(), resolved.TimeoutMs, waitResult.ElapsedMs, waitResult.Stable)
		if !waitResult.OK {
			return postActionErrorResultf(ctx, CodeToolExecutionFailed, "%s completed with output %q, but stable-screen wait failed", t.inner.Name(), actionOutput), nil
		}
		if !waitResult.Stable {
			if recoverer, ok := t.inner.(unstableScreenRecoverer); ok {
				if err := recoverer.recoverAfterUnstableScreen(ctx, input); err != nil {
					return postActionErrorResultf(ctx, postActionErrorCode(err), "%s completed with output %q, but unstable-screen recovery failed: %v", t.inner.Name(), actionOutput, err), nil
				}
				if recovered := dragStartRecoveredPoint(input); recovered != nil {
					t.dragHeld.Store(false)
					if drag != nil {
						drag.release = nil
					}
					pointerAfter = recovered
					t.pointer.set(recovered)
				}
			}
		}
		touchscreenRCALogf(
			"post_action wait_stable completed inner=%q stable=%v elapsed_ms=%d frames_differed=%v last_diff=%s",
			t.inner.Name(),
			waitResult.Stable,
			waitResult.ElapsedMs,
			waitResult.FramesDiffered != nil && *waitResult.FramesDiffered,
			formatTouchscreenRCAFloatPtr(waitResult.LastDiff),
		)
	} else if err := sleepWithContext(ctx, delay); err != nil {
		return postActionErrorResultf(ctx, postActionErrorCode(err), "%s completed with output %q, but post-action delay failed: %v", t.inner.Name(), actionOutput, err), nil
	}

	touchscreenRCALogf("post_action screenshot start inner=%q", t.inner.Name())
	reportToolProgress(ctx, ToolProgress{Key: toolProgressReadScreen})
	grounder, canGround := t.screenshot.(screenshotResultGrounder)
	ground := canGround && t.groundingEnabled() && !turnPending
	if ground {
		ctx = context.WithValue(ctx, deferredGroundingKey{}, &deferredGrounding{})
	}
	timing.mark(nil)
	screenshotOutput, err := t.screenshot.Call(ctx, "{}")
	timing.mark(&timing.finalMs)
	if err != nil {
		touchscreenRCALogf("post_action screenshot error inner=%q err_type=%T", t.inner.Name(), err)
		return postActionErrorResultf(ctx, postActionErrorCode(err), "%s completed with output %q, but post-action screenshot failed: %v", t.inner.Name(), actionOutput, err), nil
	}
	if te := ToolErrorFromContext(ctx); te != nil {
		return wrapPostActionSubtoolError(ctx, te, "%s completed with output %q, but post-action screenshot failed: %s", t.inner.Name(), actionOutput, te.Message), nil
	}

	var result screenshotResult
	if err := json.Unmarshal([]byte(screenshotOutput), &result); err != nil {
		return postActionErrorResultf(ctx, CodeToolExecutionFailed, "%s completed with output %q, but post-action screenshot was invalid: %v", t.inner.Name(), actionOutput, err), nil
	}
	touchscreenRCALogf("post_action screenshot completed inner=%q display=%dx%d capture_backend=%q size=%d", t.inner.Name(), result.Width, result.Height, result.CaptureBackend, result.Size)

	payload := postActionScreenshotResult{
		screenshotResult: result,
		ActionOutput:     actionOutput,
	}
	if finalImage, _ := extractScreenshotImage(screenshotOutput); baselineImage != nil && finalImage != nil {
		var excluded []image.Rectangle
		if t.pointer != nil {
			excluded = pointerExclusionRects(finalImage.Bounds(), pointerBefore, pointerAfter)
		}
		if ratio, comparable := screenshotProgressChangeRatio(baselineImage, finalImage, excluded); comparable {
			changed := ratio > screenshotProgressChangedBlockThreshold
			// The pointer exclusion also hides feedback drawn at the touch
			// point, so a tap is checked there separately.
			tapDiff := -1.0
			if len(excluded) > 0 {
				if diff, ok := tapFeedbackDiff(baselineImage, finalImage, pointerTapPoint(t.inner.Name(), input)); ok {
					tapDiff = diff
					changed = changed || diff > tapFeedbackLumaThreshold
				}
			}
			payload.ScreenChanged = &changed
			// The changed-block share near the threshold is what decides
			// whether small UI changes count; keep it for later tuning.
			logging.Infof("agent", "tools_post_action_screenshot", "progress_compare: tool=%s screen_changed=%v changed_ratio=%.4f changed_blocks=%.0f pointer_excluded=%d tap_feedback_diff=%.1f", t.inner.Name(), changed, ratio, ratio*screenshotProgressGridColumns*screenshotProgressGridRows, len(excluded), tapDiff)
		}
	}
	timing.mark(&timing.compareMs)
	// Ground after the comparison, which needs the plain image, and before
	// the touch markers, so they are drawn on top and not detected.
	if ground {
		reportToolProgress(ctx, ToolProgress{Key: toolProgressMarkScreen})
		grounder.groundResult(ctx, &payload.screenshotResult)
		timing.mark(&timing.groundMs)
	}
	if waitStable {
		stable := waitResult.Stable
		elapsed := waitResult.ElapsedMs
		payload.ScreenStable = &stable
		payload.StableWaitMs = &elapsed
		payload.LastDiff = waitResult.LastDiff
	}
	if t.inner.Name() == "touch_gesture" && ctx.Value(deviceCLICaptureKey{}) == nil {
		if marker, ok := parseTouchGesturePostMarker(input); ok {
			markers := []touchGesturePostMarkerInfo{marker}
			if turnPending && !(marker.X == 500 && marker.Y == 500) {
				markers = append(markers, touchGesturePostMarkerInfo{Type: touchMarkerMirror, X: 1000 - marker.X, Y: 1000 - marker.Y})
			}
			applyTouchGesturePostMarkers(&payload.screenshotResult, markers)
		} else if turnPending {
			// The action output is the turn note, and an unguarded sequence
			// sends every tap, so the last input point is the one to judge.
			if last, ok := lastTapSequencePoint(input); ok {
				markers := []touchGesturePostMarkerInfo{last}
				if !(last.X == 500 && last.Y == 500) {
					markers = append(markers, touchGesturePostMarkerInfo{Type: touchMarkerMirror, X: 1000 - last.X, Y: 1000 - last.Y})
				}
				applyTouchGesturePostMarkers(&payload.screenshotResult, markers)
			}
		} else if markers := parseTapSequencePostMarkers(input, actionOutput); len(markers) > 0 {
			applyTouchGesturePostMarkers(&payload.screenshotResult, markers)
		}
	}

	timing.mark(&timing.markerMs)
	out, _ := json.Marshal(payload)
	if drag != nil && drag.release != nil && startPoint != nil {
		if err := ctx.Err(); err != nil {
			return postActionErrorResultf(ctx, postActionErrorCode(err), "drag_start observation canceled: %v", err), nil
		}
		if visual, ok := parseScreenshotObservation(string(out)); !ok || visual.Result.ScreenStable == nil || !*visual.Result.ScreenStable {
			return postActionErrorResultf(ctx, CodeToolExecutionFailed, "drag_start did not return a stable screenshot"), nil
		} else if _, _, err := image.DecodeConfig(bytes.NewReader(visual.ImageBytes)); err != nil {
			return postActionErrorResultf(ctx, CodeToolExecutionFailed, "drag_start returned an invalid screenshot: %v", err), nil
		}
		if localDrag {
			drag.release = nil
		}
	}
	return string(out), nil
}

// postActionTiming logs where the time of one post-action observation goes,
// so slow steps (baseline, action, stability wait, final capture, comparison
// and markers) can be told apart on the board.
type postActionTiming struct {
	tool                                                       string
	started, since                                             time.Time
	baselineMs, actionMs, waitMs, finalMs, compareMs, markerMs int64
	groundMs                                                   int64
	stable                                                     *bool
}

// mark charges the time since the previous mark to field, or skips it when
// field is nil.
func (p *postActionTiming) mark(field *int64) {
	now := time.Now()
	if p.since.IsZero() {
		p.since = p.started
	}
	if field != nil {
		*field = now.Sub(p.since).Milliseconds()
	}
	p.since = now
}

func (p *postActionTiming) log() {
	stable := "n/a"
	if p.stable != nil {
		stable = fmt.Sprint(*p.stable)
	}
	logging.Infof("agent", "tools_post_action_screenshot", "post_action_timing: tool=%s baseline_ms=%d action_ms=%d wait_ms=%d wait_stable=%s final_ms=%d compare_ms=%d ground_ms=%d marker_ms=%d total_ms=%d", p.tool, p.baselineMs, p.actionMs, p.waitMs, stable, p.finalMs, p.compareMs, p.groundMs, p.markerMs, time.Since(p.started).Milliseconds())
}

func parseTouchGesturePostMarker(input string) (touchGesturePostMarkerInfo, bool) {
	var args struct {
		Type  string          `json:"type"`
		Point json.RawMessage `json:"point"`
	}
	if err := json.Unmarshal([]byte(input), &args); err != nil || len(args.Point) == 0 || string(args.Point) == "null" {
		return touchGesturePostMarkerInfo{}, false
	}
	// The public schema asks for an object, while the low-level pointer parser
	// also accepts [x,y] as a compatibility form. Keep marker parsing aligned
	// with both accepted forms and require both coordinates when the point is
	// present so an invalid action cannot receive a misleading marker.
	trimmedPoint := strings.TrimSpace(string(args.Point))
	if strings.HasPrefix(trimmedPoint, "[") {
		var coordinates []json.RawMessage
		if err := json.Unmarshal(args.Point, &coordinates); err != nil || len(coordinates) != 2 {
			return touchGesturePostMarkerInfo{}, false
		}
		if !validTouchMarkerCoordinateJSON(coordinates[0]) || !validTouchMarkerCoordinateJSON(coordinates[1]) {
			return touchGesturePostMarkerInfo{}, false
		}
	} else if strings.HasPrefix(trimmedPoint, "{") {
		var object map[string]json.RawMessage
		if err := json.Unmarshal(args.Point, &object); err != nil || object["x"] == nil || object["y"] == nil {
			return touchGesturePostMarkerInfo{}, false
		}
		if !validTouchMarkerCoordinateJSON(object["x"]) || !validTouchMarkerCoordinateJSON(object["y"]) {
			return touchGesturePostMarkerInfo{}, false
		}
	} else {
		return touchGesturePostMarkerInfo{}, false
	}
	var point pointerPoint
	if err := json.Unmarshal(args.Point, &point); err != nil {
		return touchGesturePostMarkerInfo{}, false
	}
	marker := touchGesturePostMarkerInfo{
		Type: strings.ToLower(strings.TrimSpace(args.Type)),
		X:    point.X.Float64(),
		Y:    point.Y.Float64(),
	}
	if !validTouchGesturePostMarker(marker) {
		return touchGesturePostMarkerInfo{}, false
	}
	return marker, true
}

// parseTapSequencePostMarkers marks the taps a tap_sequence actually sent, as
// reported by its action output, so stopped-early points are not drawn.
func parseTapSequencePostMarkers(input, actionOutput string) []touchGesturePostMarkerInfo {
	var args struct {
		Type   string         `json:"type"`
		Points []pointerPoint `json:"points"`
	}
	if err := json.Unmarshal([]byte(input), &args); err != nil || !strings.EqualFold(strings.TrimSpace(args.Type), "tap_sequence") {
		return nil
	}
	var result mnk.TapSequenceResult
	if err := json.Unmarshal([]byte(actionOutput), &result); err != nil {
		return nil
	}
	executed := min(result.Executed, len(args.Points))
	markers := make([]touchGesturePostMarkerInfo, 0, executed)
	for _, point := range args.Points[:executed] {
		marker := touchGesturePostMarkerInfo{Type: "tap", X: point.X.Float64(), Y: point.Y.Float64()}
		if validTouchGesturePostMarker(marker) {
			markers = append(markers, marker)
		}
	}
	return markers
}

func validTouchMarkerCoordinateJSON(value json.RawMessage) bool {
	trimmed := strings.TrimSpace(string(value))
	return trimmed != "" && trimmed != "null"
}

func validTouchGesturePostMarker(marker touchGesturePostMarkerInfo) bool {
	switch marker.Type {
	case "tap", "double_tap", "long_press":
	default:
		return false
	}
	return finiteNormalizedCoordinate(marker.X) && finiteNormalizedCoordinate(marker.Y)
}

func finiteNormalizedCoordinate(value float64) bool {
	return !math.IsNaN(value) && !math.IsInf(value, 0) && value >= 0 && value <= 1000
}

func applyTouchGesturePostMarkers(result *screenshotResult, markers []touchGesturePostMarkerInfo) {
	if result == nil || strings.TrimSpace(result.Data) == "" {
		return
	}
	format, ok := normalizeScreenshotFormat(result.Format)
	if !ok || format != "jpeg" {
		return
	}
	raw, err := base64.StdEncoding.DecodeString(result.Data)
	if err != nil {
		return
	}
	marked, err := drawTouchGesturePostMarkers(raw, markers)
	if err != nil {
		return
	}
	result.Data = base64.StdEncoding.EncodeToString(marked)
	result.Size = len(marked)
}

func drawTouchGesturePostMarkers(jpegData []byte, markers []touchGesturePostMarkerInfo) ([]byte, error) {
	img, err := jpeg.Decode(bytes.NewReader(jpegData))
	if err != nil {
		return nil, fmt.Errorf("decode screenshot image: %w", err)
	}
	bounds := img.Bounds()
	width := bounds.Dx()
	height := bounds.Dy()
	if width <= 0 || height <= 0 {
		return nil, fmt.Errorf("invalid screenshot dimensions %dx%d", width, height)
	}

	marked := image.NewRGBA(image.Rect(0, 0, width, height))
	draw.Draw(marked, marked.Bounds(), img, bounds.Min, draw.Src)
	for _, marker := range markers {
		x := int(math.Round(marker.X / 1000 * float64(max(width-1, 0))))
		y := int(math.Round(marker.Y / 1000 * float64(max(height-1, 0))))
		ring := color.RGBA{R: 255, G: 32, B: 32, A: 255}
		if marker.Type == touchMarkerMirror {
			ring = color.RGBA{R: 32, G: 128, B: 255, A: 255}
		}
		drawTouchMarker(marked, x, y, ring)
	}

	var output bytes.Buffer
	if err := jpeg.Encode(&output, marked, &jpeg.Options{Quality: screenshotJPEGQuality}); err != nil {
		return nil, fmt.Errorf("encode marked screenshot image: %w", err)
	}
	return output.Bytes(), nil
}

// touchMarkerMirror marks where an unconfirmed landscape touch lands if the
// phone is turned the other way.
const touchMarkerMirror = "mirror"

// turnCheckPoint returns the point a direction check is judged at: the point
// of a single touch or the last point of a tap_sequence.
func turnCheckPoint(input string) (touchGesturePostMarkerInfo, bool) {
	if marker, ok := parseTouchGesturePostMarker(input); ok {
		return marker, true
	}
	return lastTapSequencePoint(input)
}

// lastTapSequencePoint returns the last point of a tap_sequence input.
func lastTapSequencePoint(input string) (touchGesturePostMarkerInfo, bool) {
	points, ok := tapSequenceInput(input)
	if !ok {
		return touchGesturePostMarkerInfo{}, false
	}
	last := points[len(points)-1]
	marker := touchGesturePostMarkerInfo{Type: "tap", X: last.X, Y: last.Y}
	return marker, validTouchGesturePostMarker(marker)
}

// turnCheckTouchInput reports whether input is a mirror_ok point touch, the
// form a landscape direction check takes.
func turnCheckTouchInput(input string) bool {
	var args struct {
		Type     string `json:"type"`
		MirrorOK bool   `json:"mirror_ok"`
	}
	if json.Unmarshal([]byte(input), &args) != nil || !args.MirrorOK {
		return false
	}
	switch strings.ToLower(strings.TrimSpace(args.Type)) {
	case "tap", "double_tap", "long_press", "tap_sequence":
		return true
	}
	return false
}

// landscapeTurnChecker is implemented by touch_gesture on the iOS touchpad.
type landscapeTurnChecker interface {
	landscapeTurnCheck(input string) bool
}

func drawTouchMarker(img *image.RGBA, x, y int, ring color.Color) {
	if img == nil {
		return
	}
	minDimension := min(img.Bounds().Dx(), img.Bounds().Dy())
	radius := max(10, min(24, minDimension/28))
	outer := radius + 3
	drawMarkerRing(img, x, y, outer, 3, color.RGBA{R: 255, G: 255, B: 255, A: 255})
	drawMarkerRing(img, x, y, radius, 3, ring)
}

func drawMarkerRing(img *image.RGBA, centerX, centerY, radius, thickness int, c color.Color) {
	outerSquared := radius * radius
	innerRadius := max(radius-thickness, 0)
	innerSquared := innerRadius * innerRadius
	for y := centerY - radius; y <= centerY+radius; y++ {
		for x := centerX - radius; x <= centerX+radius; x++ {
			dx := x - centerX
			dy := y - centerY
			distanceSquared := dx*dx + dy*dy
			if distanceSquared <= outerSquared && distanceSquared >= innerSquared && image.Pt(x, y).In(img.Bounds()) {
				img.Set(x, y, c)
			}
		}
	}
}

type baselineCaptureKey struct{}

func (t *postActionScreenshotTool) captureBaseline(ctx context.Context) (string, []byte) {
	baselineCtx, _ := WithToolError(context.WithValue(ctx, baselineCaptureKey{}, true))
	touchscreenRCALogf("post_action baseline start inner=%q", t.inner.Name())
	output, err := t.screenshot.Call(baselineCtx, "{}")
	if err != nil {
		touchscreenRCALogf("post_action baseline unavailable inner=%q err_type=%T", t.inner.Name(), err)
		return "", nil
	}
	if te := ToolErrorFromContext(baselineCtx); te != nil {
		touchscreenRCALogf("post_action baseline unavailable inner=%q code=%q category=%q", t.inner.Name(), te.Code, te.Category)
		return "", nil
	}
	encoded, ok := extractScreenshotData(output)
	plain, err := base64.StdEncoding.DecodeString(encoded)
	if !ok || err != nil || len(plain) == 0 {
		touchscreenRCALogf("post_action baseline unavailable inner=%q reason=invalid_screenshot", t.inner.Name())
		return "", nil
	}
	touchscreenRCALogf("post_action baseline completed inner=%q", t.inner.Name())
	return output, plain
}

// releasesHeldContact reports whether input ends a contact that drag_start
// left down. Such a call must still run after the screen turned: holding it
// back would leave the contact pressed and block every other pointer action.
func releasesHeldContact(toolName, input string) bool {
	if toolName != "touch_gesture" {
		return false
	}
	var args struct {
		Type string `json:"type"`
	}
	return json.Unmarshal([]byte(input), &args) == nil && strings.EqualFold(strings.TrimSpace(args.Type), "drag_release")
}

// turnedScreenResult returns the pre-action screenshot without sending the
// action: its coordinates were chosen on a screen that has since turned
// between portrait and landscape, so they point somewhere else now.
func (t *postActionScreenshotTool) turnedScreenResult(ctx context.Context, seenWidth, seenHeight int, now image.Rectangle, baselineOutput string) string {
	logging.Infof("agent", "tools_post_action_screenshot", "screen turned before action: tool=%s seen=%dx%d now=%dx%d; action not sent", t.inner.Name(), seenWidth, seenHeight, now.Dx(), now.Dy())
	var result screenshotResult
	_ = json.Unmarshal([]byte(baselineOutput), &result)
	changed := true
	payload := postActionScreenshotResult{
		screenshotResult: result,
		ActionOutput: fmt.Sprintf("not sent: the screen turned from %dx%d to %dx%d after the screenshot these coordinates were chosen on, so they no longer point at the same target. Choose the target again on this screenshot.",
			seenWidth, seenHeight, now.Dx(), now.Dy()),
		ScreenChanged: &changed,
	}
	SetToolError(ctx, NewToolErrorWithDetails(CodeStepExpectationUnmet, payload.ActionOutput, map[string]any{actionDispatchedDetail: false}))
	out, _ := json.Marshal(payload)
	return string(out)
}

func wrapPostActionSubtoolError(ctx context.Context, te *ToolError, format string, args ...any) string {
	details := make(map[string]any, len(te.Details)+1)
	for key, value := range te.Details {
		details[key] = value
	}
	details[postActionCompletedDetail] = true
	wrapped := NewToolErrorWithDetails(te.Code, fmt.Sprintf(format, args...), details)
	SetToolError(ctx, wrapped)
	return toolErrorString(wrapped)
}

func postActionErrorResultf(ctx context.Context, code string, format string, args ...any) string {
	toolErr := NewToolErrorWithDetails(code, fmt.Sprintf(format, args...), map[string]any{postActionCompletedDetail: true})
	SetToolError(ctx, toolErr)
	return toolErrorString(toolErr)
}

func postActionErrorCode(err error) string {
	switch {
	case errors.Is(err, context.Canceled):
		return CodeCanceled
	case errors.Is(err, context.DeadlineExceeded):
		return CodeDeadlineExceeded
	default:
		return CodeToolExecutionFailed
	}
}

// withPointerTracker shares an absolute-mode pointer tracker with this tool.
func (t *postActionScreenshotTool) withPointerTracker(pointer *pointerTracker) *postActionScreenshotTool {
	t.pointer = pointer
	return t
}

// withTurnedScreenGuard stops a pointer action whose screenshot was taken
// before the screen turned between portrait and landscape.
func (t *postActionScreenshotTool) withTurnedScreenGuard(screenState *screen.ScreenState) *postActionScreenshotTool {
	t.screen = screenState
	return t
}

func (t *postActionScreenshotTool) SetDeviceTypeFunc(fn func() string) {
	type deviceTypeConfigurable interface {
		SetDeviceTypeFunc(func() string)
	}
	if tool, ok := t.inner.(deviceTypeConfigurable); ok {
		tool.SetDeviceTypeFunc(fn)
	}
}
