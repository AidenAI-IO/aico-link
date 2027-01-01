package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"image"
	"image/color"
	"image/draw"
	"image/jpeg"
	"math"
	"strconv"
	"time"

	"aico-agent/internal/agent/screenprovider"
	"aico-agent/internal/logging"
)

// uiGroundingElement is one Set-of-Mark element reported to the model. The
// screenshot tool reports it in touch_gesture's native normalized 0-1000
// coordinates; under the visual coordinate protocol it is converted to
// screenshot pixels, as touch_gesture's own arguments are.
type uiGroundingElement = screenprovider.GroundedElement

// screenshotGrounding is the grounding field of a screenshot result. It is
// set only when grounding was requested: either the marked elements or the
// reason detection failed.
type screenshotGrounding struct {
	Elements []uiGroundingElement `json:"elements"`
	Error    string               `json:"error,omitempty"`
}

var somColors = []color.RGBA{
	{0x00, 0xE5, 0xFF, 0xFF},
	{0xFF, 0xD7, 0x40, 0xFF},
	{0xFF, 0x6B, 0xD6, 0xFF},
	{0x80, 0xFF, 0x72, 0xFF},
}

// groundScreenshot detects interface components on a JPEG screenshot and
// returns the JPEG with numbered Set-of-Mark boxes drawn on it, plus the
// elements in the same pixel space and numbering.
func groundScreenshot(ctx context.Context, grounder uiGrounder, renderer *screenprovider.Fallback, jpegData []byte) ([]byte, []uiGroundingElement, error) {
	start := time.Now()
	cfg, err := jpeg.DecodeConfig(bytes.NewReader(jpegData))
	if err != nil {
		return nil, nil, fmt.Errorf("decode screenshot: %w", err)
	}
	width, height := cfg.Width, cfg.Height
	bounds := image.Rect(0, 0, width, height)
	var canvas *image.RGBA
	decode := func() error {
		img, err := jpeg.Decode(bytes.NewReader(jpegData))
		if err != nil {
			return fmt.Errorf("decode screenshot: %w", err)
		}
		canvas = image.NewRGBA(bounds)
		draw.Draw(canvas, bounds, img, img.Bounds().Min, draw.Src)
		return nil
	}
	var boxes []uiElementBox
	err = errGroundingRGBOnly
	nativeSize := width <= 2048 && height <= 2048 && width*height <= 1920*1080 && len(jpegData) <= 4<<20
	if helper, ok := grounder.(*helperUIGrounder); ok && nativeSize {
		boxes, err = helper.detect(ctx, jpegData, width, height, true)
	}
	if err == errGroundingRGBOnly {
		if err := decode(); err != nil {
			return nil, nil, err
		}
		rgb := make([]byte, width*height*3)
		for i, j := 0, 0; i < len(canvas.Pix); i, j = i+4, j+3 {
			copy(rgb[j:j+3], canvas.Pix[i:i+3])
		}
		boxes, err = grounder.Detect(ctx, rgb, width, height)
	}
	if err != nil {
		return nil, nil, err
	}
	detected := time.Now()
	nativeRender := false
	defer func() {
		logging.Infof("agent", "ui_grounding", "grounding_timing: detect_ms=%d render_ms=%d native_render=%t total_ms=%d",
			detected.Sub(start).Milliseconds(), time.Since(detected).Milliseconds(), nativeRender, time.Since(start).Milliseconds())
	}()
	boxes = dropScreenSizedBoxes(boxes, width, height)

	elements := make([]uiGroundingElement, len(boxes))
	rects := make([]image.Rectangle, len(boxes))
	for i, box := range boxes {
		rect := image.Rect(
			int(math.Floor(box.X1)), int(math.Floor(box.Y1)),
			int(math.Ceil(box.X2)), int(math.Ceil(box.Y2)),
		).Intersect(bounds)
		rects[i] = rect
		elements[i] = uiGroundingElement{
			ID:     i + 1,
			Center: [2]float64{math.Round((box.X1 + box.X2) / 2), math.Round((box.Y1 + box.Y2) / 2)},
			Box:    [4]float64{float64(rect.Min.X), float64(rect.Min.Y), float64(rect.Max.X), float64(rect.Max.Y)},
		}
	}
	var ops []screenprovider.GroundingRect
	fill := func(rect image.Rectangle, c color.RGBA) {
		if rect = rect.Intersect(bounds); !rect.Empty() {
			ops = append(ops, screenprovider.GroundingRect{Bounds: rect, Color: c})
		}
	}
	// Outlines first, then tags, so later outlines do not cross earlier labels.
	for i, rect := range rects {
		drawSoMOutline(fill, rect, somColors[i%len(somColors)])
	}
	for i, rect := range rects {
		drawSoMTag(fill, bounds, rect, strconv.Itoa(i+1), somColors[i%len(somColors)])
	}
	if len(ops) == 0 {
		return jpegData, elements, nil
	}
	if renderer != nil && nativeSize {
		marked, err := renderer.RenderGrounding(ctx, jpegData, width, height, ops)
		if err == nil {
			nativeRender = true
			return marked, elements, nil
		}
		if ctx.Err() != nil {
			return nil, nil, ctx.Err()
		}
		logging.Warnf("agent", "ui_grounding", "render locally: %v", err)
	}
	if canvas == nil {
		if err := decode(); err != nil {
			return nil, nil, err
		}
	}
	for _, op := range ops {
		draw.Draw(canvas, op.Bounds, image.NewUniform(op.Color), image.Point{}, draw.Src)
	}
	var out bytes.Buffer
	if err := jpeg.Encode(&out, canvas, &jpeg.Options{Quality: screenshotJPEGQuality}); err != nil {
		return nil, nil, fmt.Errorf("encode grounded screenshot: %w", err)
	}
	return out.Bytes(), elements, nil
}

// somMaxAreaRatio drops boxes covering more than this share of the screen.
// Such boxes enclose a whole page or panel rather than a control, so they are
// not tap targets, and their tags sit on top of the controls inside them.
const somMaxAreaRatio = 0.5

// dropScreenSizedBoxes keeps the boxes no larger than somMaxAreaRatio of the
// width x height screen, in their original order.
func dropScreenSizedBoxes(boxes []uiElementBox, width, height int) []uiElementBox {
	limit := somMaxAreaRatio * float64(width) * float64(height)
	kept := boxes[:0:0]
	for _, box := range boxes {
		if (box.X2-box.X1)*(box.Y2-box.Y1) <= limit {
			kept = append(kept, box)
		}
	}
	return kept
}

// drawSoMOutline draws a two-pixel outline just inside rect.
func drawSoMOutline(fill func(image.Rectangle, color.RGBA), rect image.Rectangle, c color.RGBA) {
	const thickness = 2
	if rect.Empty() {
		return
	}
	for t := 0; t < thickness; t++ {
		inner := rect.Inset(t)
		if inner.Empty() {
			return
		}
		x0, y0, x1, y1 := inner.Min.X, inner.Min.Y, inner.Max.X, inner.Max.Y
		fill(image.Rect(x0, y0, x1, y0+1), c)
		fill(image.Rect(x0, y1-1, x1, y1), c)
		fill(image.Rect(x0, y0, x0+1, y1), c)
		fill(image.Rect(x1-1, y0, x1, y1), c)
	}
}

// somDigits is a 3x5 bitmap font; each row's three low bits are its pixels.
var somDigits = [10][5]uint8{
	{7, 5, 5, 5, 7}, {2, 6, 2, 2, 7}, {7, 1, 7, 4, 7}, {7, 1, 7, 1, 7}, {5, 5, 7, 1, 1},
	{7, 4, 7, 1, 7}, {7, 4, 7, 5, 7}, {7, 1, 1, 1, 1}, {7, 5, 7, 5, 7}, {7, 5, 7, 1, 7},
}

// drawSoMTag draws the element number just above the box's top-left corner,
// outside the box, so it does not cover the control's own text or icon.
// At the top edge of the screen, where there is no room above, it goes
// inside the corner instead.
func drawSoMTag(fill func(image.Rectangle, color.RGBA), bounds, rect image.Rectangle, label string, c color.RGBA) {
	if rect.Empty() {
		return
	}
	const padding = 1
	// About 1.5% of the shorter side per digit height: 10 px on a 497 px
	// wide phone, 15 px or more on a full-resolution one.
	scale := max(2, min(bounds.Dx(), bounds.Dy())/330)
	w, h := len(label)*4*scale-scale+2*padding, 5*scale+2*padding
	origin := image.Pt(rect.Min.X, rect.Min.Y-h)
	if origin.Y < bounds.Min.Y {
		origin = rect.Min
	}
	origin.X = min(max(origin.X, bounds.Min.X), bounds.Max.X-w)
	origin.Y = min(max(origin.Y, bounds.Min.Y), bounds.Max.Y-h)
	tag := image.Rect(origin.X, origin.Y, origin.X+w, origin.Y+h).Intersect(bounds)
	fill(tag, c)

	ink := color.RGBA{0x11, 0x11, 0x11, 0xFF}
	x := origin.X + padding
	for _, r := range label {
		glyph := somDigits[r-'0']
		for row := 0; row < 5; row++ {
			for col := 0; col < 3; col++ {
				if glyph[row]&(4>>col) == 0 {
					continue
				}
				dot := image.Rect(x+col*scale, origin.Y+padding+row*scale, x+(col+1)*scale, origin.Y+padding+(row+1)*scale)
				fill(dot, ink)
			}
		}
		x += 4 * scale
	}
}

// normalizeGroundingAxis maps a screenshot pixel position to touch_gesture's
// 0-1000 scale, the inverse of the visual coordinate protocol's conversion.
// One decimal keeps the round trip back to pixels exact.
func normalizeGroundingAxis(pixel float64, size int) float64 {
	return min(1000, max(0, math.Round(pixel/float64(max(1, size-1))*10000)/10))
}

// normalizeGroundingElements converts pixel elements to 0-1000 coordinates.
func normalizeGroundingElements(elements []uiGroundingElement, width, height int) []uiGroundingElement {
	out := make([]uiGroundingElement, len(elements))
	for i, e := range elements {
		out[i] = uiGroundingElement{
			ID:     e.ID,
			Center: [2]float64{normalizeGroundingAxis(e.Center[0], width), normalizeGroundingAxis(e.Center[1], height)},
			Box: [4]float64{
				normalizeGroundingAxis(e.Box[0], width), normalizeGroundingAxis(e.Box[1], height),
				normalizeGroundingAxis(e.Box[2], width), normalizeGroundingAxis(e.Box[3], height),
			},
		}
	}
	return out
}

// newScreenshotGrounding builds the grounding field: the elements, or an empty
// list and the error when detection failed.
func newScreenshotGrounding(elements []uiGroundingElement, groundingErr error) *screenshotGrounding {
	grounding := &screenshotGrounding{Elements: elements}
	if grounding.Elements == nil {
		grounding.Elements = []uiGroundingElement{}
	}
	if groundingErr != nil {
		grounding.Error = groundingErr.Error()
	}
	return grounding
}

const deviceCLIGroundingCoordinates = "normalized device-cli coordinates (0–1000)"

// screenshotGroundingCaption is the grounding text added to the state
// message that carries a grounded screenshot, so the element list travels
// with the image it describes and leaves the tool result unchanged.
func screenshotGroundingCaption(grounding *screenshotGrounding, coordinates string) string {
	if grounding == nil {
		return ""
	}
	if grounding.Error != "" {
		return "UI grounding failed, so this screenshot has no numbered boxes: " + grounding.Error
	}
	data, _ := json.Marshal(grounding)
	return "UI grounding: the numbered boxes in this image are these elements, with center and box in " + coordinates + ": " + string(data)
}
