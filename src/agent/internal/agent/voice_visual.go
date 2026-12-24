package agent

import (
	"bytes"
	"context"
	"fmt"
	"image"
	"image/jpeg"
	"math"
	"reflect"
	"time"

	"aico-agent/internal/logging"
	"github.com/tmc/langchaingo/llms"
)

// A box number is valid only in the observation supplied to this request.
// Keep the unmarked JPEG for a last check under the Worker's device lease.
type voiceFrame struct {
	shot     screenshotResult
	plain    []byte
	at       time.Time
	tools    *ToolSet
	phone    string
	platform string
}

func (r *Runtime) voiceObservation(ctx context.Context) *voiceFrame {
	release, _, _ := r.devicePermission.tryAcquire("")
	if release == nil {
		return nil
	}
	defer release()
	if !r.workerOperations.TryRLock() {
		return nil
	}
	defer r.workerOperations.RUnlock()
	tools := r.toolSnapshot()
	tool, ok := tools.Get("screenshot")
	if !ok || tool == nil {
		return nil
	}
	phone, platform := tools.phoneBridge.HIDConnectionPhoneID(), r.devicePlatformFromState()
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	if tools.UIGroundingEnabled() {
		ctx = context.WithValue(ctx, deferredGroundingKey{}, &deferredGrounding{})
	}
	at := time.Now()
	raw, err := readDeviceScreenshot(ctx, tool, false)
	if err != nil {
		return nil
	}
	v, ok := parseScreenshotObservation(raw)
	if !ok || v.MIMEType != "image/jpeg" {
		return nil
	}
	shot := v.Result.screenshotResult
	if grounder, ok := tool.(screenshotResultGrounder); ok && tools.UIGroundingEnabled() {
		grounder.groundResult(ctx, &shot)
	}
	if ctx.Err() != nil || phone != tools.phoneBridge.HIDConnectionPhoneID() || platform != r.devicePlatformFromState() {
		return nil
	}
	return &voiceFrame{shot: shot, plain: v.ImageBytes, at: at, tools: tools, phone: phone, platform: platform}
}

func (f *voiceFrame) attach(msg *llms.MessageContent) {
	if caption := screenshotGroundingCaption(f.shot.Grounding, "normalized 0-1000"); caption != "" {
		msg.Parts = append(msg.Parts, llms.TextPart(caption))
	}
	msg.Parts = append(msg.Parts, llms.ImageURLPart("data:image/jpeg;base64,"+f.shot.Data))
	f.shot.Data = "" // Only the unmarked JPEG is needed after routing.
}

func (f *voiceFrame) target(op voiceOperation) (int, int, bool) {
	if f == nil || (op.ElementID == nil) == (op.Point == nil) {
		return 0, 0, false
	}
	if p := op.Point; p != nil {
		if p.X == nil || p.Y == nil || *p.X < 0 || *p.X > 1000 || *p.Y < 0 || *p.Y > 1000 {
			return 0, 0, false
		}
		return *p.X, *p.Y, true
	}
	if g := f.shot.Grounding; g != nil && g.Error == "" {
		for _, e := range g.Elements {
			if e.ID == *op.ElementID && e.ID > 0 {
				x, y := int(math.Round(e.Center[0])), int(math.Round(e.Center[1]))
				return x, y, x >= 0 && y >= 0 && x <= 1000 && y <= 1000
			}
		}
	}
	return 0, 0, false
}

func (f *voiceFrame) unchanged(ctx context.Context, x, y int) bool {
	deadline := f.at.Add(6 * time.Second)
	if time.Now().After(deadline) || f.phone != f.tools.phoneBridge.HIDConnectionPhoneID() {
		return false
	}
	tool, ok := f.tools.Get("screenshot")
	if !ok {
		return false
	}
	ctx, cancel := context.WithDeadline(ctx, deadline)
	defer cancel()
	raw, err := readDeviceScreenshot(ctx, tool, false)
	if err != nil {
		return false
	}
	v, ok := parseScreenshotObservation(raw)
	a, b := f.shot, v.Result
	if !ok || a.Width != b.Width || a.Height != b.Height || a.SourceWidth != b.SourceWidth || a.SourceHeight != b.SourceHeight ||
		a.CaptureBackend != b.CaptureBackend || !reflect.DeepEqual(a.ActiveArea, b.ActiveArea) || !reflect.DeepEqual(a.ADBDevice, b.ADBDevice) {
		return false
	}
	before, err := jpeg.Decode(bytes.NewReader(f.plain))
	if err != nil {
		return false
	}
	after, err := jpeg.Decode(bytes.NewReader(v.ImageBytes))
	if err != nil || before.Bounds() != image.Rect(0, 0, a.Width, a.Height) {
		return false
	}
	old, now := imageLuma(before), imageLuma(after)
	change, ok := tapSequenceFrameChange(old, now, before.Bounds())
	if !ok || change > 0.05 {
		return false
	}
	center := image.Pt((x*(a.Width-1)+500)/1000, (y*(a.Height-1)+500)/1000)
	radius := max(4, int(float64(a.Width)*tapSequenceTargetPatchFraction+0.5))
	return lumaPatchDiff(old, now, center, radius, tapSequenceTargetShiftPixels) <= tapSequenceTargetChangeThreshold &&
		ctx.Err() == nil && f.phone == f.tools.phoneBridge.HIDConnectionPhoneID()
}

func (f *voiceFrame) gesture(op voiceOperation) (string, func(context.Context) bool) {
	x, y, ok := f.target(op)
	if !ok {
		return "", nil
	}
	verb := "tap"
	if op.Type == "long_press" {
		verb = "long-press"
	}
	return fmt.Sprintf("%s %d %d", verb, x, y), func(ctx context.Context) bool {
		if !f.unchanged(ctx, x, y) {
			logging.Infof("agent", "realtime", "delegation_guard reason=visual_unverified")
			return false
		}
		return true
	}
}
