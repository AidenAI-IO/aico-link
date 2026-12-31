package agent

import (
	"bytes"
	"context"
	"fmt"
	"image"
	"image/jpeg"
	"math"
	"reflect"
	"sync"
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

const voiceFrameTTL = 6 * time.Second

// The pre-input check compares a fresh capture against the routed frame, so
// the routed frame may be older than the preview reuse window. Speech, routing
// and Worker startup must not consume the check's own capture budget.
const (
	voiceFrameMaxAge    = 15 * time.Second
	voiceCheckCaptureIn = 2 * time.Second
)

// VoicePreview is a single-use, session-owned screenshot. Nothing is sent
// to a model until a new visual delegation passes the normal routing checks.
type VoicePreview struct {
	frame  chan *voiceFrame
	cancel context.CancelFunc
}

func (p *VoicePreview) Cancel() {
	if p != nil && p.cancel != nil {
		p.cancel()
	}
}

// Only explicit visual requests can consume a preview. A launch, navigation
// command, question or unfinished verb should not occupy the phone.
func (r *Runtime) CanPrewarmVoice(text string) bool {
	phrase := voicePhrase(text)
	if prefix, _ := voiceSummary(phrase); prefix != "" {
		return false
	}
	return isVoiceVisualCue(phrase) && voiceSingleClause(phrase) && r.canUseVoiceRules(text)
}

func (r *Runtime) PrewarmVoice(ctx context.Context, wg *sync.WaitGroup) *VoicePreview {
	ctx, cancel := context.WithTimeout(ctx, voiceFrameTTL)
	p := &VoicePreview{frame: make(chan *voiceFrame, 1), cancel: cancel}
	wg.Go(func() {
		defer close(p.frame)
		defer cancel()
		// Capture only plain pixels while the caller is still speaking; run
		// UI Grounding later only if a visual delegation consumes this frame.
		if frame := r.captureVoiceFrame(ctx, false); frame != nil {
			select {
			case p.frame <- frame:
			case <-ctx.Done():
			}
		}
	})
	return p
}

func (r *Runtime) visualDelegationFrame(ctx context.Context, preview *VoicePreview) *voiceFrame {
	if preview != nil {
		select {
		case <-ctx.Done():
			return nil
		case f := <-preview.frame:
			if f != nil && time.Since(f.at) < voiceFrameTTL && f.tools == r.toolSnapshot() &&
				!voicePhoneChanged(f.phone, f.tools.phoneBridge) && f.platform == r.devicePlatformFromState() &&
				r.groundVoiceFrame(ctx, f) {
				logging.Infof("agent", "realtime", "delegation_preview reused=true age_ms=%d", time.Since(f.at).Milliseconds())
				return f
			}
		}
	}
	return r.voiceObservation(ctx)
}

func (r *Runtime) voiceObservation(ctx context.Context) *voiceFrame {
	return r.captureVoiceFrame(ctx, true)
}

func (r *Runtime) captureVoiceFrame(ctx context.Context, ground bool) *voiceFrame {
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
	budget := 2 * time.Second
	if tools.wda != nil {
		budget = 26 * time.Second
	}
	ctx, cancel := context.WithTimeout(ctx, budget)
	defer cancel()
	wantGround := ground && tools.UIGroundingEnabled()
	if wantGround {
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
	if grounder, ok := tool.(screenshotResultGrounder); ok && wantGround {
		grounder.groundResult(ctx, &shot)
	}
	if ctx.Err() != nil || voicePhoneChanged(phone, tools.phoneBridge) || platform != r.devicePlatformFromState() {
		return nil
	}
	return &voiceFrame{shot: shot, plain: v.ImageBytes, at: at, tools: tools, phone: phone, platform: platform}
}

func (r *Runtime) groundVoiceFrame(ctx context.Context, f *voiceFrame) bool {
	if f == nil {
		return false
	}
	if f.shot.Grounding != nil || !f.tools.UIGroundingEnabled() {
		return ctx.Err() == nil
	}
	if !r.workerOperations.TryRLock() {
		return false
	}
	defer r.workerOperations.RUnlock()
	tool, ok := f.tools.Get("screenshot")
	if !ok || tool == nil {
		return false
	}
	if grounder, ok := tool.(screenshotResultGrounder); ok {
		gCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
		defer cancel()
		grounder.groundResult(gCtx, &f.shot)
		if gCtx.Err() != nil {
			return false
		}
	}
	return ctx.Err() == nil && f.tools == r.toolSnapshot() &&
		!voicePhoneChanged(f.phone, f.tools.phoneBridge) && f.platform == r.devicePlatformFromState()
}

func (f *voiceFrame) attach(msg *llms.MessageContent) {
	if caption := f.shot.IOSAlert.caption(); caption != "" {
		msg.Parts = append(msg.Parts, llms.TextPart(caption))
	}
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
	if f.shot.IOSAlert != nil || time.Since(f.at) > voiceFrameMaxAge || voicePhoneChanged(f.phone, f.tools.phoneBridge) {
		return false
	}
	tool, ok := f.tools.Get("screenshot")
	if !ok {
		return false
	}
	ctx, cancel := context.WithTimeout(ctx, voiceCheckCaptureIn)
	defer cancel()
	// This check compares pixels only. The WDA bridge independently checks
	// for a hidden alert immediately before dispatching any input.
	raw, err := readDeviceScreenshot(context.WithValue(ctx, baselineCaptureKey{}, true), tool, false)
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
		ctx.Err() == nil && !voicePhoneChanged(f.phone, f.tools.phoneBridge)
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
