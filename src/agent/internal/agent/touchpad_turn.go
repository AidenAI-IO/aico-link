package agent

import (
	"context"
	"fmt"
	"image"
	"sync"
	"time"

	"aico-agent/internal/agent/mnk"
	"aico-agent/internal/agent/screen"
	"aico-agent/internal/agent/screenprovider"
	"aico-agent/internal/logging"
)

// The iOS touchpad reports in the phone panel's own coordinates, like a
// finger on the glass. The HDMI picture is always upright, so in landscape a
// point chosen on the screenshot lands turned by a quarter, in a direction set
// by which way the phone is turned. The screenshot cannot tell the two
// landscape directions apart. A landscape screen starts from the direction
// apps that force landscape were seen to use; it stays unconfirmed until the
// model sees where a touch reacted and calls orientation_set, which can also
// flip a confirmed direction when a later touch reacts at its mirror.
const (
	// touchpadDefaultLandscapeTurn is the direction measured with an app
	// forcing landscape on an upright iPhone.
	touchpadDefaultLandscapeTurn = mnk.TouchpadTurnedRight
	// touchpadTurnPendingObserveDelay replaces the stable-screen wait after
	// an unconfirmed touch: the reaction that shows the direction, such as
	// video controls, can fade before a moving screen settles.
	touchpadTurnPendingObserveDelay = 300 * time.Millisecond
	// touchpadTurnProbeHold keeps the probe contact down long enough for the
	// pressed control to draw its highlight before the frame is captured.
	touchpadTurnProbeHold = 250 * time.Millisecond
	// touchpadTurnProbeMinDiff is the smallest patch change that counts as a
	// press highlight. A pressed key changes its patch by tens of luma steps;
	// an untouched area stays within a few.
	touchpadTurnProbeMinDiff = 6.0
	// touchpadTurnProbeMargin is how much more one candidate must change than
	// the other before the probe trusts the result.
	touchpadTurnProbeMargin = 2.0
)

// touchpadTurnCorrector keeps the touchpad turn in step with the screen.
type touchpadTurnCorrector struct {
	provider mnk.TouchpadTurnProvider
	capture  frameCapturer
	screen   *screen.ScreenState
	// orientation reports whether a fresh capture's phone picture is wider
	// than tall.
	orientation func() (bool, error)

	mu sync.Mutex
	// landscapeTurn is the landscape direction in use; upright while the
	// screen has not been landscape since it was last portrait.
	landscapeTurn mnk.TouchpadTurn
	// confirmed reports that a touch was seen landing with landscapeTurn.
	confirmed bool
	// Capture timestamps order observations across independent video subscriptions.
	lastVideoTS uint64
}

func newTouchpadTurnCorrector(provider mnk.Provider, capture frameCapturer, screenState *screen.ScreenState) *touchpadTurnCorrector {
	turnProvider, ok := provider.(mnk.TouchpadTurnProvider)
	if !ok || capture == nil || screenState == nil {
		return nil
	}
	c := &touchpadTurnCorrector{provider: turnProvider, capture: capture, screen: screenState}
	screenState.SetScreenshotObserver(c.observeScreenshot)
	return c
}

// observeScreenshot ends the landscape turn on any portrait screenshot, not
// only one a touch reads: the phone may come back turned the other way.
func (c *touchpadTurnCorrector) observeScreenshot(width, height int) {
	if height >= width {
		c.mu.Lock()
		defer c.mu.Unlock()
		c.resetLocked()
	}
}

func (c *touchpadTurnCorrector) resetLocked() {
	// The provider is written under the lock, as in prepare, so a landscape
	// prepare cannot slip between the state change and this write.
	if c.landscapeTurn != mnk.TouchpadUpright {
		c.provider.SetTouchpadTurn(mnk.TouchpadUpright)
	}
	c.landscapeTurn = mnk.TouchpadUpright
	c.confirmed = false
}

// currentlyLandscape reads the phone picture's orientation from a fresh
// capture, the same crop geometry a screenshot gets, without stored screen
// state, which may predate a turn.
func (c *touchpadTurnCorrector) currentlyLandscape(ctx context.Context) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if c.orientation == nil {
		return false, fmt.Errorf("no screen capture for the orientation")
	}
	return c.orientation()
}

// landscape reports whether the latest screenshot is wider than tall.
func (c *touchpadTurnCorrector) landscape() (bool, bool) {
	width, height, ok := c.screen.ScreenshotDimensions()
	if !ok {
		return false, false
	}
	return width > height, true
}

// prepare sets the provider's turn for an action on the latest screenshot and
// reports whether that turn is still an unconfirmed landscape guess.
func (c *touchpadTurnCorrector) prepare() (pending bool) {
	if c == nil {
		return false
	}
	landscape, ok := c.landscape()
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.prepareOrientationLocked(landscape, ok)
}

// Both preview and Skydive can reset a turn. Even an apparently matching
// orientation needs the lease: a Classic contact can change it concurrently.
func (r *Runtime) observeVideoTurn(meta *screenprovider.FrameMetadata, prepare bool) {
	if meta.ActiveCached {
		return
	}
	tools := r.toolSnapshot()
	if tools == nil || tools.touchpadTurn == nil {
		return
	}
	release, _, _ := r.devicePermission.tryAcquire("")
	if release == nil {
		return
	}
	defer release()
	c := tools.touchpadTurn
	c.mu.Lock()
	defer c.mu.Unlock()
	if meta.CaptureTSNS < c.lastVideoTS {
		return
	}
	c.lastVideoTS = meta.CaptureTSNS
	landscape := meta.ActiveWidth > meta.ActiveHeight
	if prepare && landscape != (c.provider.TouchpadTurn() != mnk.TouchpadUpright) {
		c.prepareOrientationLocked(landscape, true)
	} else if !landscape {
		c.resetLocked()
	}
}

func (c *touchpadTurnCorrector) prepareOrientationLocked(landscape, ok bool) bool {
	switch {
	case !ok:
		// No screenshot since the last capture invalidation: the orientation
		// has not been seen to change, so keep the turn last applied.
	case !landscape:
		// The phone may come back turned the other way, so a landscape
		// direction only holds until the screen leaves landscape. The
		// screenshot observer normally did this already.
		c.landscapeTurn = mnk.TouchpadUpright
		c.confirmed = false
		c.provider.SetTouchpadTurn(mnk.TouchpadUpright)
	default:
		if c.landscapeTurn == mnk.TouchpadUpright {
			c.landscapeTurn = touchpadDefaultLandscapeTurn
		}
		c.provider.SetTouchpadTurn(c.landscapeTurn)
	}
	return c.landscapeTurn != mnk.TouchpadUpright && !c.confirmed
}

// landscapeActive reports whether a landscape turn is in use.
func (c *touchpadTurnCorrector) landscapeActive() bool {
	if c == nil {
		return false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.landscapeTurn != mnk.TouchpadUpright
}

// pending reports whether the landscape turn in use is still unconfirmed.
func (c *touchpadTurnCorrector) pending() bool {
	if c == nil {
		return false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.landscapeTurn != mnk.TouchpadUpright && !c.confirmed
}

// remember confirms turn as the landscape direction.
func (c *touchpadTurnCorrector) remember(turn mnk.TouchpadTurn) {
	c.mu.Lock()
	c.landscapeTurn = turn
	c.confirmed = turn != mnk.TouchpadUpright
	c.mu.Unlock()
	c.provider.SetTouchpadTurn(turn)
}

// confirm records where the model saw the last touch react: at its aimed
// point (mirrored=false) or at the mirror through the screen centre.
func (c *touchpadTurnCorrector) confirm(mirrored bool) (mnk.TouchpadTurn, error) {
	c.mu.Lock()
	turn := c.landscapeTurn
	c.mu.Unlock()
	if turn == mnk.TouchpadUpright {
		return turn, fmt.Errorf("the screen is not in landscape, so there is no direction to set")
	}
	if mirrored {
		turn = oppositeTouchpadTurn(turn)
	}
	c.remember(turn)
	return turn, nil
}

func oppositeTouchpadTurn(turn mnk.TouchpadTurn) mnk.TouchpadTurn {
	switch turn {
	case mnk.TouchpadTurnedLeft:
		return mnk.TouchpadTurnedRight
	case mnk.TouchpadTurnedRight:
		return mnk.TouchpadTurnedLeft
	default:
		return turn
	}
}

// probe learns the landscape direction with a press at point, which the
// model chose as a control whose press is harmless. Sent with TurnedLeft, the
// contact lands at point when the phone is TurnedLeft and at the mirror of
// point through the screen centre when it is TurnedRight. The frame is
// compared at both spots while the contact is held; the spot showing the
// press highlight is where it landed. The release completes a tap there.
func (c *touchpadTurnCorrector) probe(ctx context.Context, point normalizedPoint) (mnk.TouchpadTurn, error) {
	baseline, err := c.capture(ctx)
	if err != nil {
		return mnk.TouchpadUpright, fmt.Errorf("capture before probe: %w", err)
	}
	c.provider.SetTouchpadTurn(mnk.TouchpadTurnedLeft)
	var pressed lumaFrame
	err = c.provider.HoldTouch(ctx, point.X, point.Y, func() error {
		if err := sleepWithContext(ctx, touchpadTurnProbeHold); err != nil {
			return err
		}
		var captureErr error
		pressed, captureErr = c.capture(ctx)
		return captureErr
	})
	if err != nil {
		return mnk.TouchpadUpright, fmt.Errorf("probe touch: %w", err)
	}
	region := tapSequenceCompareRegion(c.screen, pressed)
	radius := max(4, int(float64(region.Dx())*tapSequenceTargetPatchFraction+0.5))
	locate := func(p normalizedPoint) image.Point {
		return image.Point{
			X: region.Min.X + int(p.X/1000*float64(region.Dx()-1)+0.5),
			Y: region.Min.Y + int(p.Y/1000*float64(region.Dy()-1)+0.5),
		}
	}
	atPoint := lumaPatchDiff(baseline, pressed, locate(point), radius, 0)
	mirror := normalizedPoint{X: 1000 - point.X, Y: 1000 - point.Y}
	atMirror := lumaPatchDiff(baseline, pressed, locate(mirror), radius, 0)
	logging.Infof("agent", "touchpad_turn", "probe point=(%.0f,%.0f) diff_point=%.1f diff_mirror=%.1f", point.X, point.Y, atPoint, atMirror)
	switch {
	case atPoint >= touchpadTurnProbeMinDiff && atPoint > atMirror+touchpadTurnProbeMargin:
		return mnk.TouchpadTurnedLeft, nil
	case atMirror >= touchpadTurnProbeMinDiff && atMirror > atPoint+touchpadTurnProbeMargin:
		return mnk.TouchpadTurnedRight, nil
	default:
		return mnk.TouchpadUpright, fmt.Errorf("probe at (%.0f,%.0f) showed no press highlight (change %.1f there, %.1f at its mirror)", point.X, point.Y, atPoint, atMirror)
	}
}
