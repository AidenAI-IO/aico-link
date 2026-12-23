package agent

import (
	"aico-agent/internal/agent/screen"
	"aico-agent/internal/agent/screenprovider"
	"aico-agent/internal/logging"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"strings"
	"time"
)

const (
	defaultStableWaitTimeoutMs = 2000
	defaultStableDurationMs    = 250
	defaultDiffThreshold       = 6.0
	// stableWaitMinPollInterval paces frame polling for providers that
	// return frames faster than the board's frame service.
	stableWaitMinPollInterval = 150 * time.Millisecond
)

type ScreenStableDefaults struct {
	TimeoutMs     int
	StableMs      int
	DiffThreshold float64
}

func (d ScreenStableDefaults) Resolved() ScreenStableDefaults {
	timeout := d.TimeoutMs
	if timeout <= 0 {
		timeout = defaultStableWaitTimeoutMs
	}
	stable := d.StableMs
	if stable <= 0 {
		stable = defaultStableDurationMs
	}
	if stable > timeout {
		stable = timeout
	}
	diffThreshold := d.DiffThreshold
	if diffThreshold <= 0 {
		diffThreshold = defaultDiffThreshold
	}
	return ScreenStableDefaults{
		TimeoutMs:     timeout,
		StableMs:      stable,
		DiffThreshold: diffThreshold,
	}
}

func (d ScreenStableDefaults) InputJSON() string {
	resolved := d.Resolved()
	return fmt.Sprintf(
		`{"timeout_ms":%d,"stable_ms":%d,"diff_threshold":%g}`,
		resolved.TimeoutMs,
		resolved.StableMs,
		resolved.DiffThreshold,
	)
}

type WaitStableScreenTool struct {
	client       screenprovider.Provider
	defaults     ScreenStableDefaults
	screen       *screen.ScreenState
	pointer      *pointerTracker
	deviceTypeFn func() string
}

func (t *WaitStableScreenTool) SetDeviceTypeFunc(fn func() string) {
	if t != nil {
		t.deviceTypeFn = fn
	}
}

func (t *WaitStableScreenTool) cropBlack() bool {
	if t == nil {
		return cropBlackForDeviceType(nil)
	}
	return cropBlackForDeviceType(t.deviceTypeFn)
}

type waitStableScreenResult struct {
	OK        bool   `json:"ok"`
	Stable    bool   `json:"stable"`
	ElapsedMs int64  `json:"elapsed_ms"`
	Reason    string `json:"reason,omitempty"`
	// FramesDiffered reports any frame-to-frame change during the wait. It is
	// not the post-action screen_changed before/after signal.
	FramesDiffered *bool `json:"frames_differed,omitempty"`
	// IgnoredMotionBlocks counts grid blocks of continuous motion (video,
	// carousel, clock) left out of the final stability decision.
	IgnoredMotionBlocks int `json:"ignored_motion_blocks,omitempty"`
	// LastDiff is the share of grid blocks, outside ignored motion, that
	// changed in the last frame comparison.
	LastDiff *float64 `json:"last_diff,omitempty"`
}

type waitStableScreenObservationResult struct {
	screenshotResult
	ActionOutput string `json:"action_output"`
	OK           bool   `json:"ok"`
	Stable       bool   `json:"stable"`
	ElapsedMs    int64  `json:"elapsed_ms"`
	Reason       string `json:"reason,omitempty"`
	ScreenStable *bool  `json:"screen_stable,omitempty"`
	StableWaitMs *int64 `json:"stable_wait_ms,omitempty"`
	// FramesDiffered and IgnoredMotionBlocks are described on
	// waitStableScreenResult.
	FramesDiffered      *bool    `json:"frames_differed,omitempty"`
	IgnoredMotionBlocks int      `json:"ignored_motion_blocks,omitempty"`
	LastDiff            *float64 `json:"last_diff,omitempty"`
}

func NewWaitStableScreenTool(provider screenprovider.Provider, defaults ScreenStableDefaults, screens ...*screen.ScreenState) *WaitStableScreenTool {
	var screen *screen.ScreenState
	if len(screens) > 0 {
		screen = screens[0]
	}
	return &WaitStableScreenTool{
		client:   provider,
		defaults: defaults,
		screen:   screen,
	}
}

func (t *WaitStableScreenTool) Name() string { return "wait_for_stable_screen" }

func (t *WaitStableScreenTool) ReturnsVisualObservation() bool { return true }

func (t *WaitStableScreenTool) DynamicExampleInput() string {
	return "{}"
}

func (t *WaitStableScreenTool) Description() string {
	resolved := t.defaults.Resolved()
	return fmt.Sprintf(
		`Wait until the connected display stops changing before judging UI result. `+
			`Use only while operating a visible target UI, after a UI action or known UI transition that may animate, navigate, or load; do not call for text-only reasoning, arithmetic, comparison, or memory lookup. `+
			`Input: {} for defaults, or set timeout_ms (1–30000). Configured defaults: timeout_ms=%d, stable_ms=%d, diff_threshold=%g. `+
			`Consecutive frames are compared on a grid of screen blocks; a block changes when its mean brightness moves more than diff_threshold. The screen is stable when no more than 1%% of blocks change for stable_ms. Small areas that keep moving in every frame (video, carousel, clock) are ignored after a few frames and reported as ignored_motion_blocks; large changes such as a page transition are always waited out. `+
			`Returns {"ok":true,"stable":true/false,"elapsed_ms":N,"frames_differed":true/false,...} and provides the screenshot as a visual observation. `+
			`frames_differed reports whether any frame-to-frame change was observed during this wait window; it is not a before/after action-success signal. Inspect the returned screenshot to judge the preceding action. `+
			`stable=false means stability was not confirmed before timeout. If no fresh frames could be compared, reason="capture_unavailable" and frames_differed is omitted. The screenshot is still captured as a best-effort observation.`,
		resolved.TimeoutMs,
		resolved.StableMs,
		resolved.DiffThreshold,
	)
}

func (t *WaitStableScreenTool) ArgsSchema() map[string]any {
	return objectArgsSchema(map[string]any{
		"timeout_ms": rangedIntegerArgSchema("Maximum stability polling time in milliseconds. Omit to use the configured default.", 1, 30000),
	})
}

// Scope local HDMI demand to the operation, including its final observation.
// HTTP and ADB providers do not need an HDMI lease.
func beginStabilityCapture(ctx context.Context, provider screenprovider.Provider, warm bool) func() {
	if local, ok := provider.(*screenprovider.Fallback); ok {
		return local.BeginStabilityCapture(ctx, warm)
	}
	return func() {}
}

func (t *WaitStableScreenTool) Call(ctx context.Context, input string) (string, error) {
	timeout, err := parseStableTimeout(input)
	if err != nil {
		return toolErrorResultf(ctx, CodeToolExecutionFailed, "%v", err), nil
	}
	defer beginStabilityCapture(ctx, t.client, timeout == nil)()
	result, err := t.poll(ctx, timeout)
	if err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return "", err
		}
		return toolErrorResultf(ctx, CodeToolExecutionFailed, "%v", err), nil
	}
	screenshot, err := t.captureScreenshot(ctx)
	if err != nil {
		return toolErrorResultf(ctx, CodeToolExecutionFailed, "stable-screen wait completed with stable=%v elapsed_ms=%d, but screenshot failed: %v", result.Stable, result.ElapsedMs, err), nil
	}
	stable := result.Stable
	elapsed := result.ElapsedMs
	actionOutput, err := json.Marshal(result)
	if err != nil {
		return "", fmt.Errorf("marshal stable-screen result: %w", err)
	}
	out, err := json.Marshal(waitStableScreenObservationResult{
		screenshotResult:    screenshot,
		ActionOutput:        string(actionOutput),
		OK:                  result.OK,
		Stable:              result.Stable,
		ElapsedMs:           result.ElapsedMs,
		Reason:              result.Reason,
		ScreenStable:        &stable,
		StableWaitMs:        &elapsed,
		FramesDiffered:      result.FramesDiffered,
		IgnoredMotionBlocks: result.IgnoredMotionBlocks,
		LastDiff:            result.LastDiff,
	})
	if err != nil {
		return "", fmt.Errorf("marshal stable-screen screenshot observation: %w", err)
	}
	return string(out), nil
}

func (t *WaitStableScreenTool) captureScreenshot(ctx context.Context) (screenshotResult, error) {
	cropBlack := t.cropBlack()
	shot := ScreenshotTool{client: t.client, screen: t.screen}
	meta, jpegData, captureInfo, err := shot.captureJPEG(ctx, false, cropBlack, false, nil)
	if err != nil {
		return screenshotResult{}, err
	}
	if meta.Stale {
		return screenshotResult{}, fmt.Errorf("frame service: STALE_FRAME")
	}
	if meta.PixelFormat != "jpeg" {
		return screenshotResult{}, fmt.Errorf("screen capture returned an unsupported frame")
	}
	if touchscreenRCADebugEnabledCached() {
		touchscreenRCALogf("wait_stable.captureScreenshot frame meta=%s capture_backend=%q mapping_before={%s}", formatTouchscreenRCAMetadata(meta), captureInfo.Backend, t.screen.Format())
	}
	active := screen.ScreenActiveArea{}
	sourceWidth := int(meta.Width)
	sourceHeight := int(meta.Height)
	alreadyCropped := false
	if fullWidth, fullHeight, sourceActive, ok := frameMetadataSourceActiveArea(meta); ok {
		sourceWidth = fullWidth
		sourceHeight = fullHeight
		active = sourceActive
		alreadyCropped = true
	} else if cropBlack {
		active = detectScreenshotActiveAreaForScreen(t.screen, jpegData, int(meta.Width), int(meta.Height))
	} else {
		active = screen.ScreenActiveArea{X: 0, Y: 0, Width: sourceWidth, Height: sourceHeight, Valid: true}
	}
	if touchscreenRCADebugEnabledCached() {
		touchscreenRCALogf(
			"wait_stable.captureScreenshot resolved active_area source=%dx%d active=%s already_cropped=%v jpeg_dimensions=%dx%d mapping_before_update={%s}",
			sourceWidth,
			sourceHeight,
			active.Format(),
			alreadyCropped,
			meta.Width,
			meta.Height,
			t.screen.Format(),
		)
	}
	if t.screen != nil {
		t.screen.UpdateActiveArea(sourceWidth, sourceHeight, active)
	}
	displayWidth := int(meta.Width)
	displayHeight := int(meta.Height)
	displayData := jpegData
	if cropBlack && !alreadyCropped && active.Valid && (active.X != 0 || active.Y != 0 || active.Width != displayWidth || active.Height != displayHeight) {
		croppedData, croppedWidth, croppedHeight, err := cropJPEGToActiveArea(jpegData, active, screenshotJPEGQuality)
		if err != nil {
			return screenshotResult{}, fmt.Errorf("crop screenshot to active area: %w", err)
		}
		displayWidth = croppedWidth
		displayHeight = croppedHeight
		displayData = croppedData
	}
	if t.screen != nil {
		t.screen.UpdateScreenshot(displayData, displayWidth, displayHeight)
	}
	result := screenshotResult{
		Width:        displayWidth,
		Height:       displayHeight,
		SourceWidth:  sourceWidth,
		SourceHeight: sourceHeight,
		ActiveArea:   &active,
		ActiveWidth:  active.Width,
		ActiveHeight: active.Height,
		Format:       "jpeg",
		Size:         len(displayData),
		Data:         base64.StdEncoding.EncodeToString(displayData),
	}
	applyScreenCaptureInfo(&result, captureInfo)
	if touchscreenRCADebugEnabledCached() {
		touchscreenRCALogf(
			"wait_stable.captureScreenshot result display=%dx%d size=%d capture_backend=%q mapping_after={%s}",
			displayWidth,
			displayHeight,
			len(displayData),
			result.CaptureBackend,
			t.screen.Format(),
		)
	}
	return result, nil
}

func (t *WaitStableScreenTool) captureWaitFrame(ctx context.Context) (*frameMetadata, []byte, screenCaptureInfo, error) {
	if t == nil || t.client == nil {
		return nil, nil, screenCaptureInfo{}, fmt.Errorf("screen capture client not configured")
	}
	hint := screenprovider.CropHint{}
	if t.cropBlack() {
		hint = screenshotCropHint(t.screen)
	}
	if local, ok := t.client.(*screenprovider.Fallback); ok {
		return local.ObservationJPEG(ctx, false, t.cropBlack(), hint, screenprovider.ObservationOptions{})
	}
	if remote, ok := t.client.(*screenprovider.HTTP); ok {
		return remote.LatestFrameWithFormatContext(ctx, "jpeg", screenshotJPEGQuality, t.cropBlack(), hint)
	}
	return t.client.LatestFrameWithFormat("jpeg", screenshotJPEGQuality, t.cropBlack(), hint)
}

func parseStableTimeout(input string) (*int, error) {
	var args struct {
		TimeoutMs *int `json:"timeout_ms"`
	}
	if trimmed := strings.TrimSpace(input); trimmed != "" {
		if err := json.Unmarshal([]byte(input), &args); err != nil {
			return nil, fmt.Errorf("invalid input: %w", err)
		}
	}
	if args.TimeoutMs != nil && (*args.TimeoutMs < 1 || *args.TimeoutMs > 30000) {
		return nil, fmt.Errorf("timeout_ms must be 1–30000")
	}
	return args.TimeoutMs, nil
}

func (t *WaitStableScreenTool) wait(ctx context.Context, input string) (waitStableScreenResult, error) {
	timeout, err := parseStableTimeout(input)
	if err != nil {
		return waitStableScreenResult{}, err
	}
	return t.poll(ctx, timeout)
}

func (t *WaitStableScreenTool) poll(ctx context.Context, override *int) (waitStableScreenResult, error) {
	resolvedDefaults := t.defaults.Resolved()
	timeoutMs := resolvedDefaults.TimeoutMs
	if override != nil {
		timeoutMs = *override
	}
	timeout := time.Duration(timeoutMs) * time.Millisecond
	stableFor := time.Duration(resolvedDefaults.StableMs) * time.Millisecond
	if stableFor > timeout {
		stableFor = timeout
	}
	diffThreshold := resolvedDefaults.DiffThreshold
	if touchscreenRCADebugEnabledCached() {
		touchscreenRCALogf(
			"wait_stable.wait start timeout_ms=%d stable_ms=%d diff_threshold=%.3f mapping_before={%s}",
			timeout.Milliseconds(),
			stableFor.Milliseconds(),
			diffThreshold,
			t.screen.Format(),
		)
	}

	start := time.Now()
	deadline := start.Add(timeout)
	pollCtx, cancel := context.WithDeadline(ctx, deadline)
	defer cancel()
	capture := t.waitFrameCapture(pollCtx, false)
	quietSeen := false
	framesDiffered := false
	tracker := stableMotionTracker{threshold: diffThreshold}
	var last stableMotionComparison
	var lastDiff *float64
	samples := 0
	var sampling time.Duration

	finish := func(stable bool) waitStableScreenResult {
		result := waitStableScreenResult{
			OK:        true,
			Stable:    stable,
			ElapsedMs: time.Since(start).Milliseconds(),
			LastDiff:  lastDiff,
		}
		if lastDiff == nil {
			// HDMI negotiation can consume the entire polling budget.
			result.Reason = "capture_unavailable"
		} else {
			result.FramesDiffered = waitStableBoolPtr(framesDiffered)
		}
		if stable {
			result.IgnoredMotionBlocks = last.ignored
		}
		logging.Infof("agent", "wait_stable", "wait done: stable=%v elapsed_ms=%d frames_differed=%v ignored_motion_blocks=%d last_changed_blocks=%d samples=%d sampling_ms=%d", result.Stable, result.ElapsedMs, framesDiffered, last.ignored, last.changed, samples, sampling.Milliseconds())
		return result
	}

	// Expiring the polling budget is a normal unstable result. Cancellation
	// by the caller must instead stop the action, including its final capture.
	captureFailure := func(err error) (waitStableScreenResult, error) {
		if ctx.Err() != nil {
			return waitStableScreenResult{}, ctx.Err()
		}
		if pollCtx.Err() != nil || !time.Now().Before(deadline) || errors.Is(err, context.DeadlineExceeded) {
			return finish(false), nil
		}
		return waitStableScreenResult{}, err
	}
	prevMeta, prevMeans, err := capture()
	if err != nil {
		return captureFailure(err)
	}
	captureTook := time.Since(start)
	samples, sampling = 1, captureTook
	prevSeq := prevMeta.Seq
	stableSince := time.Now()

	for {
		// Slow captures skip the pacing sleep, so check cancellation here too.
		if err := ctx.Err(); err != nil {
			return waitStableScreenResult{}, err
		}
		now := time.Now()
		if quietSeen && now.Sub(stableSince) >= stableFor {
			return finish(true), nil
		}
		if !now.Before(deadline) {
			return finish(false), nil
		}

		// Start another capture only when at least half of it fits before
		// the deadline, so the wait ends within about half a capture of the
		// configured timeout instead of overrunning it by a whole capture.
		if captureTook > 0 && time.Until(deadline) < captureTook/2 {
			return finish(false), nil
		}
		polled := time.Now()
		meta, means, err := capture()
		if err != nil {
			return captureFailure(err)
		}
		captureTook = time.Since(polled)
		samples++
		sampling += captureTook
		// Pace small grids more closely during transitions. A quiet sample
		// need not wait out a full extra poll once the stability window ends.
		interval := stableWaitMinPollInterval
		if meta.PixelFormat == "luma_grid" {
			interval = min(interval, max(80*time.Millisecond, stableFor/3))
		}
		if pause := interval - captureTook; pause > 0 {
			if quietSeen {
				pause = min(pause, time.Until(stableSince.Add(stableFor)))
			}
			if err := sleepWithContext(ctx, min(pause, max(time.Until(deadline), 0))); err != nil {
				return waitStableScreenResult{}, err
			}
		}
		if meta.Stale || meta.Seq <= prevSeq {
			continue
		}
		prevSeq = meta.Seq

		comparison := tracker.compare(prevMeans, means)
		prevMeans = means
		last = comparison
		ratio := comparison.changedRatio()
		lastDiff = &ratio
		if comparison.anyChanged || !comparison.comparable {
			framesDiffered = true
		}
		if comparison.quiet() {
			quietSeen = true
		} else {
			quietSeen = false
			stableSince = time.Now()
		}
		if touchscreenRCADebugEnabledCached() {
			touchscreenRCALogf("wait_stable.wait frame seq=%d changed_blocks=%d ignored_blocks=%d total=%d quiet=%v stable_for_ms=%d", meta.Seq, comparison.changed, comparison.ignored, comparison.total, comparison.quiet(), time.Since(stableSince).Milliseconds())
		}
	}
}

// Conditional waits compare against progress_v1, which rounds the status
// bar up. Ordinary stability waits keep their existing floor and cadence.
func (t *WaitStableScreenTool) waitFrameCapture(ctx context.Context, change bool) func() (*frameMetadata, lumaBlockMeans, error) {
	useJPEG := false
	return func() (*frameMetadata, lumaBlockMeans, error) {
		if err := ctx.Err(); err != nil {
			return nil, lumaBlockMeans{}, err
		}
		if t == nil || t.client == nil {
			return nil, lumaBlockMeans{}, fmt.Errorf("screen capture client not configured")
		}
		var meta *frameMetadata
		var data []byte
		var err error
		if !useJPEG {
			if client, ok := t.client.(*screenprovider.Fallback); ok {
				grid := screenprovider.LumaGrid{
					Columns: screenshotProgressGridColumns, Rows: screenshotProgressGridRows,
					Step: tapSequenceSampleStep, IgnoreTopPercent: int(100 * screenshotProgressIgnoreTopFraction),
				}
				if t.screen != nil {
					if w, h, area, _, valid := t.screen.ActiveAreaWithAge(); valid && area.Valid {
						grid.SourceWidth, grid.SourceHeight = w, h
						grid.X, grid.Y, grid.Width, grid.Height = area.X, area.Y, area.Width, area.Height
						if change {
							skip := screenshotProgressBounds(image.Rect(0, 0, area.Width, area.Height)).Min.Y
							grid.Y += skip
							grid.Height -= skip
							grid.IgnoreTopPercent = 0
						}
					}
				}
				meta, data, _, err = client.StabilityFrameContext(ctx, grid)
				if change && err != nil {
					return nil, lumaBlockMeans{}, err
				}
			} else if remote, ok := t.client.(*screenprovider.HTTP); ok {
				// Conditional waits compare with an existing full-resolution
				// sample. Never mix that reference or a cropped area with a
				// full-screen CSS grid.
				if !change && t.fullScreenWait() {
					meta, data, _, err = remote.StabilityFrameContext(ctx)
				} else {
					meta, data, _, err = remote.LatestFrameWithFormatContext(ctx, "raw", 0, false, screenprovider.CropHint{})
				}
			} else {
				meta, data, _, err = t.client.LatestFrameWithFormat("raw", 0, false, screenprovider.CropHint{})
			}
			if err != nil {
				if ctx.Err() != nil || errors.Is(err, context.DeadlineExceeded) {
					return nil, lumaBlockMeans{}, err
				}
				useJPEG = true
			}
		}
		if useJPEG {
			meta, data, _, err = t.captureWaitFrame(ctx)
			if err != nil {
				return nil, lumaBlockMeans{}, err
			}
		}
		if meta == nil {
			return nil, lumaBlockMeans{}, fmt.Errorf("frame service returned no metadata")
		}
		if meta.PixelFormat == "luma_grid" {
			means, err := decodeLumaGrid(meta, data)
			return meta, means, err
		}
		frame, err := frameLuma(meta, data)
		if err != nil {
			// An undecodable frame cannot be compared; it counts as change.
			return meta, lumaBlockMeans{}, nil
		}
		region := tapSequenceCompareRegion(t.screen, frame)
		if change {
			return meta, sampleLumaBlocks(frame, screenshotProgressBounds(region)), nil
		}
		return meta, newLumaBlockMeans(frame, region), nil
	}
}

func (t *WaitStableScreenTool) fullScreenWait() bool {
	if t.screen == nil {
		return true
	}
	w, h, area, _, ok := t.screen.ActiveAreaWithAge()
	return !ok || !area.Valid || (area.X == 0 && area.Y == 0 && area.Width == w && area.Height == h)
}

func waitStableBoolPtr(value bool) *bool {
	return &value
}
