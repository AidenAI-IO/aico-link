package screenprovider

import (
	"context"
	"fmt"
	"sync"
	"time"
)

const adbFallbackStickyDuration = 10 * time.Second
const frameServiceFreshFrameMaxAgeMs = 2000
const frameServiceStartupWaitTimeout = 5 * time.Second

type captureInfoProvider interface {
	LastCaptureInfo() CaptureInfo
}

type healthSource interface {
	Health() (*HealthResult, error)
}

type readySource interface {
	WaitUntilReady(timeout time.Duration) (*HealthResult, error)
}

// Fallback prefers frame_service and falls back to adb when the frame socket
// is unavailable or stale. After a successful adb capture, it stays on adb
// briefly so stable-screen polling does not bounce between unrelated sequence counters.
type Fallback struct {
	// Exclusive returns a live wireless source or nil for the wired path. Set before use.
	Exclusive func() Source
	primary   Source
	fallback  Source

	captureSlot         chan struct{} // serialize source selection, with cancellable admission
	mu                  sync.Mutex
	preferFallbackUntil time.Time
}

func NewFallback(socketPath string) *Fallback {
	return NewFallbackFromSources(NewFrameService(socketPath), NewADB())
}

func NewFallbackFromSources(primary, fallback Source) *Fallback {
	return &Fallback{
		primary:     primary,
		fallback:    fallback,
		captureSlot: make(chan struct{}, 1),
	}
}

func (c *Fallback) LatestFrame() (*FrameMetadata, []byte, CaptureInfo, error) {
	return c.captureWithFallback(false, func(source Source) (*FrameMetadata, []byte, error) {
		return source.LatestFrame()
	})
}

// BeginStabilityCapture keeps HDMI up across the samples and final screenshot.
// When requested, let a cold receiver lock before the short motion window.
// Older services and ADB must still work if session admission fails.
func (c *Fallback) BeginStabilityCapture(ctx context.Context, warm bool) func() {
	service, ok := c.primary.(*FrameService)
	if !ok || c.shouldPreferFallback() || (c.Exclusive != nil && c.Exclusive() != nil) {
		return func() {}
	}
	admit, cancel := context.WithTimeout(ctx, frameServiceReadyProbeTimeout)
	conn := service.openCapture(admit)
	cancel()
	if conn == nil {
		return func() {}
	}
	if warm {
		ready, cancel := context.WithTimeout(ctx, 10*time.Second)
		_, _, _ = service.stabilityFrame(ready, LumaGrid{Columns: 1, Rows: 1, Step: 16})
		cancel()
	}
	return func() { _ = conn.Close() }
}

// StabilityFrameContext uses the same source selection and freshness checks as a
// screenshot. ADB and older Frame Services can still return a full image.
func (c *Fallback) StabilityFrameContext(ctx context.Context, grid LumaGrid) (*FrameMetadata, []byte, CaptureInfo, error) {
	return c.captureWithFallbackContext(ctx, false, func(source Source) (*FrameMetadata, []byte, error) {
		if service, ok := source.(*FrameService); ok {
			return service.stabilityFrame(ctx, grid)
		}
		if adb, ok := source.(*ADB); ok {
			return adb.capture(ctx, "raw", 0)
		}
		return source.LatestFrameWithFormat("raw", 0, false, CropHint{})
	})
}

func (c *Fallback) LatestFrameWithFormat(format string, quality int, cropBlack bool, hint CropHint) (*FrameMetadata, []byte, CaptureInfo, error) {
	return c.captureWithFallback(false, func(source Source) (*FrameMetadata, []byte, error) {
		return source.LatestFrameWithFormat(format, quality, cropBlack, hint)
	})
}

func (c *Fallback) LatestFrameWithFormatWhenReady(format string, quality int, cropBlack bool, hint CropHint) (*FrameMetadata, []byte, CaptureInfo, error) {
	return c.captureWithFallback(true, func(source Source) (*FrameMetadata, []byte, error) {
		return source.LatestFrameWithFormat(format, quality, cropBlack, hint)
	})
}

func (c *Fallback) captureWithFallback(waitForReady bool, call func(Source) (*FrameMetadata, []byte, error)) (*FrameMetadata, []byte, CaptureInfo, error) {
	return c.captureWithFallbackContext(context.Background(), waitForReady, call)
}

func (c *Fallback) captureWithFallbackContext(ctx context.Context, waitForReady bool, call func(Source) (*FrameMetadata, []byte, error)) (*FrameMetadata, []byte, CaptureInfo, error) {
	if c == nil || c.captureSlot == nil {
		return nil, nil, CaptureInfo{}, fmt.Errorf("screen capture client not configured")
	}
	select {
	case c.captureSlot <- struct{}{}:
		defer func() { <-c.captureSlot }()
	case <-ctx.Done():
		return nil, nil, CaptureInfo{}, ctx.Err()
	}

	if c.Exclusive != nil {
		if source := c.Exclusive(); source != nil {
			return c.captureFromSource(ctx, source, false, call)
		}
	}
	var fallbackMeta *FrameMetadata
	var fallbackFrame []byte
	var fallbackInfo CaptureInfo
	var fallbackErr error
	fallbackTried := false
	if c.shouldPreferFallback() {
		fallbackMeta, fallbackFrame, fallbackInfo, fallbackErr = c.captureFromSource(ctx, c.fallback, false, call)
		fallbackTried = true
		if fallbackErr == nil {
			c.markFallbackPreferred()
			return fallbackMeta, fallbackFrame, fallbackInfo, nil
		}
	}

	primaryMeta, primaryFrame, primaryInfo, primaryErr := c.captureFromSource(ctx, c.primary, waitForReady, call)
	if primaryErr == nil {
		c.clearFallbackPreference()
		return primaryMeta, primaryFrame, primaryInfo, nil
	}

	if !fallbackTried {
		fallbackMeta, fallbackFrame, fallbackInfo, fallbackErr = c.captureFromSource(ctx, c.fallback, false, call)
		fallbackTried = true
	}
	if fallbackTried && fallbackErr == nil {
		c.markFallbackPreferred()
		return fallbackMeta, fallbackFrame, fallbackInfo, nil
	}

	return nil, nil, CaptureInfo{}, primaryErr
}

func (c *Fallback) captureFromSource(ctx context.Context, source Source, waitForReady bool, call func(Source) (*FrameMetadata, []byte, error)) (*FrameMetadata, []byte, CaptureInfo, error) {
	if err := ctx.Err(); err != nil {
		return nil, nil, CaptureInfo{}, err
	}
	if source == nil {
		return nil, nil, CaptureInfo{}, fmt.Errorf("screen capture source not configured")
	}
	var health *HealthResult
	if rs, ok := source.(readySource); waitForReady && ok {
		var healthErr error
		if service, ok := source.(*FrameService); ok {
			health, healthErr = service.waitUntilReady(ctx, frameServiceStartupWaitTimeout)
		} else {
			health, healthErr = rs.WaitUntilReady(frameServiceStartupWaitTimeout)
		}
		if healthErr != nil {
			return nil, nil, CaptureInfo{}, fmt.Errorf("frame service health: %w", healthErr)
		}
	} else if hs, ok := source.(healthSource); ok {
		var healthErr error
		if service, ok := source.(*FrameService); ok && ctx.Done() != nil {
			health, healthErr = service.healthContext(ctx, 5*time.Second)
		} else {
			health, healthErr = hs.Health()
		}
		if healthErr != nil {
			return nil, nil, CaptureInfo{}, fmt.Errorf("frame service health: %w", healthErr)
		}
	}
	if !frameServiceCaptureAllowed(health, waitForReady) {
		state := "UNKNOWN"
		captureMode := ""
		var age uint64
		if health != nil {
			state = health.State
			captureMode = health.CaptureMode
			age = health.FrameAgeMs
		}
		return nil, nil, CaptureInfo{}, fmt.Errorf(
			"frame service: STALE_FRAME (state=%s capture_mode=%s frame_age_ms=%d)",
			state, captureMode, age,
		)
	}
	if err := ctx.Err(); err != nil {
		return nil, nil, CaptureInfo{}, err
	}
	meta, frame, err := call(source)
	if ctx.Err() != nil {
		return nil, nil, CaptureInfo{}, ctx.Err()
	}
	if err != nil {
		return nil, nil, CaptureInfo{}, err
	}
	if meta == nil {
		return nil, nil, CaptureInfo{}, fmt.Errorf("screen capture returned no metadata")
	}
	if meta.Stale {
		return nil, nil, CaptureInfo{}, fmt.Errorf("frame service: STALE_FRAME")
	}
	if health != nil && health.LatestSeq > 0 && meta.Seq < health.LatestSeq {
		return nil, nil, CaptureInfo{}, fmt.Errorf("frame service: STALE_FRAME (frame_seq=%d health_latest_seq=%d)", meta.Seq, health.LatestSeq)
	}
	return meta, frame, c.captureInfoForSource(source), nil
}

func frameServiceCaptureAllowed(health *HealthResult, waitForReady bool) bool {
	if health == nil {
		return true
	}
	if health.CaptureMode == "on_demand" {
		if health.State == "RUNNING" || (health.State == "RECOVERING" && health.ActiveCaptureSessions > 0) {
			return true
		}
		return waitForReady && (health.State == "STARTING" || health.State == "RECOVERING")
	}
	return health.State == "RUNNING" && health.FrameAgeMs <= frameServiceFreshFrameMaxAgeMs
}

func (c *Fallback) shouldPreferFallback() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return time.Now().Before(c.preferFallbackUntil)
}

func (c *Fallback) markFallbackPreferred() {
	c.mu.Lock()
	defer c.mu.Unlock()

	now := time.Now()
	if now.Before(c.preferFallbackUntil) {
		return
	}
	c.preferFallbackUntil = now.Add(adbFallbackStickyDuration)
}

func (c *Fallback) clearFallbackPreference() {
	c.mu.Lock()
	c.preferFallbackUntil = time.Time{}
	c.mu.Unlock()
}

func (c *Fallback) captureInfoForSource(source Source) CaptureInfo {
	if provider, ok := source.(captureInfoProvider); ok {
		if info := provider.LastCaptureInfo(); info.Backend != "" || info.ADBDevice != nil {
			return CloneCaptureInfo(info)
		}
	}
	switch source.(type) {
	case *FrameService:
		return CaptureInfo{Backend: "frame_service"}
	case *ADB:
		return CaptureInfo{Backend: "adb"}
	default:
		return CaptureInfo{}
	}
}
