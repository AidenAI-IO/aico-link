package agent

import (
	"bytes"
	"context"
	"encoding/binary"
	"image"
	"image/jpeg"

	"aico-agent/internal/agent/screenprovider"
)

// The optional suffix belongs to this one capture, never to the screen
// cache or the model-facing screenshot. The JPEG remains the fallback for
// old services, ADB, recropped images and chains ending at a different tap.
type progressSampleKey struct{}
type progressSample struct {
	request screenprovider.ProgressRequest
	bounds  image.Rectangle
	data    []byte
	plain   []byte // unmarked fallback for providers without a progress grid
	seq     uint64
}

func withProgressSample(ctx context.Context, sample *progressSample, tap *normalizedPoint) context.Context {
	sample.request = screenprovider.ProgressRequest{TapX: -1, TapY: -1}
	if tap != nil {
		sample.request = screenprovider.ProgressRequest{TapX: int(tap.X), TapY: int(tap.Y)}
	}
	return context.WithValue(ctx, progressSampleKey{}, sample)
}

const progressGridBytes = screenshotProgressGridColumns * screenshotProgressGridRows * 12

func (s *progressSample) set(w, h int, data []byte) {
	bounds := image.Rect(0, 0, w, h)
	if w < screenshotProgressGridColumns || screenshotProgressBounds(bounds).Dy() < screenshotProgressGridRows ||
		w > 2048 || h > 2048 || len(data) < progressGridBytes {
		return
	}
	want := progressGridBytes
	if t := s.request; t.TapX >= 0 && t.TapY >= 0 {
		x, y := (t.TapX*(w-1)+500)/1000, (t.TapY*(h-1)+500)/1000
		area := func(r int) int {
			rect := image.Rect(x-r, y-r, x+r+1, y+r+1).Intersect(bounds)
			return rect.Dx() * rect.Dy()
		}
		want += area((w*5+50)/100) - area((w*3+50)/100)
	}
	if len(data) == want {
		s.bounds, s.data = bounds, data
	}
}

type progressFrame struct {
	jpeg   []byte
	sample progressSample
}

func (p *deviceCLIProgress) compare(before *progressFrame) (ratio, feedback float64, ok bool) {
	if len(p.baselineJPEG) != 0 {
		before = &progressFrame{p.baselineJPEG, p.baseline}
	}
	if before == nil {
		return 0, 0, false
	}
	b, a := before.sample, p.final
	if b.data != nil && a.data != nil && (p.tap == nil || b.request == a.request) {
		if b.bounds != a.bounds {
			return 1, 0, true
		}
		excluded := pointerExclusionRects(a.bounds, p.pointerBefore, p.pointerAfter)
		ratio = progressGridRatio(b.data, a.data, screenshotProgressBounds(a.bounds), excluded)
		if p.tap != nil && len(a.data) > progressGridBytes {
			sum := 0
			for i := progressGridBytes; i < len(a.data); i++ {
				sum += absInt(int(b.data[i]) - int(a.data[i]))
			}
			feedback = float64(sum) / float64(len(a.data)-progressGridBytes)
		}
		return ratio, feedback, true
	}
	old, err := jpeg.Decode(bytes.NewReader(before.jpeg))
	if err != nil {
		return 0, 0, false
	}
	current, err := jpeg.Decode(bytes.NewReader(p.finalJPEG))
	if err != nil {
		return 0, 0, false
	}
	excluded := pointerExclusionRects(current.Bounds(), p.pointerBefore, p.pointerAfter)
	ratio, ok = screenshotProgressChangeRatio(old, current, excluded)
	feedback, _ = tapFeedbackDiff(old, current, p.tap)
	return ratio, feedback, ok
}

func progressGridRatio(before, after []byte, bounds image.Rectangle, excluded []image.Rectangle) float64 {
	const cols, rows = screenshotProgressGridColumns, screenshotProgressGridRows
	changed := 0
	for row := 0; row < rows; row++ {
		y0, y1 := bounds.Min.Y+bounds.Dy()*row/rows, bounds.Min.Y+bounds.Dy()*(row+1)/rows
		for col := 0; col < cols; col++ {
			x0, x1 := bounds.Dx()*col/cols, bounds.Dx()*(col+1)/cols
			if rectanglesOverlap(image.Rect(x0, y0, x1, y1), excluded) {
				continue
			}
			count := ((x1 - x0 + 1) / 2) * ((y1 - y0 + 1) / 2)
			for c := 0; c < 3; c++ {
				offset := ((row*cols+col)*3 + c) * 4
				b := binary.LittleEndian.Uint32(before[offset:])
				a := binary.LittleEndian.Uint32(after[offset:])
				if max(a, b)-min(a, b) > uint32(count*screenshotProgressBlockChannelThreshold) {
					changed++
					break
				}
			}
		}
	}
	return float64(changed) / (cols * rows)
}
