package agent

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"image"
	"image/jpeg"
	"math"
	"time"

	"aico-agent/internal/logging"

	langtools "github.com/tmc/langchaingo/tools"
)

type changeWaitResult struct {
	Changed   bool   `json:"changed"`
	Stable    bool   `json:"stable"`
	TimedOut  bool   `json:"timed_out"`
	ElapsedMs int64  `json:"elapsed_ms"`
	Samples   int    `json:"samples"`
	Reason    string `json:"reason,omitempty"`
}

// Keep only the last unmarked observation for this runtime. A worker shares
// hardware tools with other workers, but not their model observations.
type waitReference struct {
	waiter     *WaitStableScreenTool
	generation uint64
	sample     progressSample
}

func (r *Runtime) rememberWaitReference(tools *ToolSet, sample progressSample, plain []byte) {
	tool, _ := tools.Get("wait_for_stable_screen")
	waiter, ok := tool.(*WaitStableScreenTool)
	if !ok {
		return
	}
	if sample.data != nil {
		// The suffix otherwise retains both JPEGs in the transport buffer.
		sample.data = bytes.Clone(sample.data[:progressGridBytes])
	} else {
		sample.plain = plain
	}
	r.waitReference.Store(&waitReference{waiter, waiter.screen.ScreenshotGeneration(), sample})
}

// Convert progress_v1's Y sums to the same means as a compact polling grid.
// Decode the unmarked JPEG once, only on older or non-DMA backends.
func (s progressSample) waitMeans() (lumaBlockMeans, image.Rectangle) {
	if s.data == nil {
		img, err := jpeg.Decode(bytes.NewReader(s.plain))
		if err != nil {
			return lumaBlockMeans{}, image.Rectangle{}
		}
		return sampleLumaBlocks(imageLuma(img), screenshotProgressBounds(img.Bounds())), img.Bounds()
	}
	const cols, rows = screenshotProgressGridColumns, screenshotProgressGridRows
	bounds := screenshotProgressBounds(s.bounds)
	means := make([]float64, cols*rows)
	for i := range means {
		x, y := i%cols, i/cols
		w := bounds.Dx()*(x+1)/cols - bounds.Dx()*x/cols
		h := bounds.Dy()*(y+1)/rows - bounds.Dy()*y/rows
		count := ((w + 1) / 2) * ((h + 1) / 2)
		means[i] = float64(binary.LittleEndian.Uint32(s.data[12*i:])) / float64(count)
	}
	return lumaBlockMeans{columns: cols, rows: rows, means: means}, s.bounds
}

func (c *deviceCLICapture) waitForChange(ctx context.Context, r *Runtime, budget time.Duration) (changeWaitResult, error) {
	if !c.deferObservation {
		// Standalone requests don't have the foreground shell's device lease.
		release, _, _ := r.devicePermission.tryAcquire("")
		if release == nil {
			return changeWaitResult{}, fmt.Errorf("device_busy: device is in use")
		}
		defer release()
	}
	tool, _ := r.toolSnapshot().Get("wait_for_stable_screen")
	waiter, ok := tool.(*WaitStableScreenTool)
	if !ok || len(benchmarkHeadlessTools(r.ConfigSnapshot(), []langtools.Tool{tool})) == 0 {
		return changeWaitResult{}, fmt.Errorf("screen change polling is unavailable")
	}
	var baseline progressSample
	if c.deferObservation {
		if len(c.progress.baselineJPEG) != 0 {
			baseline = c.progress.baseline
			baseline.plain = c.progress.baselineJPEG
		} else if ref := r.waitReference.Load(); ref != nil && ref.waiter == waiter && ref.generation == waiter.screen.ScreenshotGeneration() {
			baseline = ref.sample
		}
	}
	return waiter.waitChange(ctx, budget, baseline, c.progress.pointerBefore)
}

// Compare to the original observation for change, and to the immediately
// preceding sample for quiet. A still loading screen must not finish early.
func (t *WaitStableScreenTool) waitChange(ctx context.Context, budget time.Duration, baseline progressSample, pointerBefore *normalizedPoint) (changeWaitResult, error) {
	start := time.Now()
	deadline := start.Add(budget)
	pollCtx, cancel := context.WithDeadline(ctx, deadline)
	defer cancel()
	defaults := t.defaults.Resolved()
	quietFor := time.Duration(defaults.StableMs) * time.Millisecond
	capture := t.waitFrameCapture(pollCtx, true)
	tracker := stableMotionTracker{threshold: defaults.DiffThreshold}
	result := changeWaitResult{TimedOut: true}
	var previous, reference lumaBlockMeans
	var bounds image.Rectangle
	var quietSince time.Time
	seq := baseline.seq
	if budget > 0 {
		reference, bounds = baseline.waitMeans()
	}
	for pollCtx.Err() == nil && time.Now().Before(deadline) {
		polled := time.Now()
		meta, current, err := capture()
		now := time.Now()
		if pollCtx.Err() != nil || !now.Before(deadline) {
			break
		}
		if err != nil {
			return changeWaitResult{}, err
		}
		if !meta.Stale && meta.Seq > seq && len(current.means) > 0 {
			seq = meta.Seq
			result.Samples++
			if !reference.comparable(current) {
				reference = current
				bounds = image.Rect(0, 0, int(meta.Width), int(meta.Height))
				if t.screen != nil {
					if _, _, area, _, valid := t.screen.ActiveAreaWithAge(); valid && area.Valid {
						bounds = image.Rect(0, 0, area.Width, area.Height)
					}
				}
				previous = lumaBlockMeans{}
			}
			motion := tracker.compare(previous, current)
			if !motion.quiet() {
				quietSince = now
			}
			previous = current
			excluded := pointerExclusionRects(bounds, pointerBefore, t.pointer.current())
			result.Changed = tracker.changedSince(reference, current, motion, bounds, excluded)
			result.Stable = motion.quiet() && now.Sub(quietSince) >= quietFor
			if result.Changed && result.Stable {
				result.TimedOut = false
				break
			}
		}
		interval := stableWaitMinPollInterval
		if meta.PixelFormat == "luma_grid" {
			interval = min(interval, max(80*time.Millisecond, quietFor/3))
		}
		if sleepWithContext(pollCtx, interval-time.Since(polled)) != nil {
			break
		}
	}
	if err := ctx.Err(); err != nil {
		return changeWaitResult{}, err
	}
	result.ElapsedMs = time.Since(start).Milliseconds()
	if budget > 0 && result.Samples == 0 {
		result.Reason = "capture_unavailable"
	}
	logging.Infof("agent", "device_cli", "wait_change: changed=%t stable=%t timed_out=%t samples=%d elapsed_ms=%d",
		result.Changed, result.Stable, result.TimedOut, result.Samples, result.ElapsedMs)
	return result, nil
}

func (t *stableMotionTracker) changedSince(base, current lumaBlockMeans, motion stableMotionComparison, bounds image.Rectangle, excluded []image.Rectangle) bool {
	region := screenshotProgressBounds(bounds)
	changed := 0
	for i, value := range current.means {
		if math.Abs(value-base.means[i]) <= t.threshold || (motion.ignored > 0 && t.streaks[i] >= stableMotionPersistentComparisons) {
			continue
		}
		if len(excluded) != 0 {
			col, row := i%current.columns, i/current.columns
			block := image.Rect(region.Dx()*col/current.columns, region.Dy()*row/current.rows,
				region.Dx()*(col+1)/current.columns, region.Dy()*(row+1)/current.rows).Add(region.Min)
			if rectanglesOverlap(block, excluded) {
				continue
			}
		}
		changed++
	}
	return float64(changed) > stableQuietBlockRatio*float64(len(current.means))
}
