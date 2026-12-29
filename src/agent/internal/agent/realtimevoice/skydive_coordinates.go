package realtimevoice

import (
	"math"

	"aico-agent/internal/logging"
)

// SkydivePointerTrace captures the exact frame and cursor used by Execute,
// before a failed action resets the cursor or the next video frame arrives.
type SkydivePointerTrace struct {
	FrameSeq, TouchpadTurn    string
	FrameAgeMS                int64
	Width, Height             int
	ActiveX, ActiveY          int
	ActiveWidth, ActiveHeight int
	CursorX, CursorY          float64
	From, Target              *SkydiveMappedPoint
	ScrollX, ScrollY          int
}

type SkydiveMappedPoint struct {
	PixelX, PixelY           float64
	NormalizedX, NormalizedY float64
	Valid                    bool
}

const (
	skydiveEdgeToleranceX = 32
	skydiveEdgeToleranceY = 48
)

// Dark borders can put the intended swipe origin just past the detected
// screen. Keep larger misses unchanged so normal coordinate validation fails.
func skydiveEdge(pixel float64, origin, size, tolerance int) (adjusted, overflow float64) {
	edge := min(max(pixel, float64(origin)), float64(origin+size-1))
	overflow = pixel - edge
	if math.Abs(overflow) > float64(tolerance) {
		return pixel, overflow
	}
	return edge, overflow
}

// EdgePosition returns the cursor to use for input and subsequent relative
// moves. PixelX and PixelY retain the original rounded request for the log.
func (p SkydiveMappedPoint) EdgePosition(x, y, width, height int) (float64, float64) {
	px, _ := skydiveEdge(p.PixelX, x, width, skydiveEdgeToleranceX)
	py, _ := skydiveEdge(p.PixelY, y, height, skydiveEdgeToleranceY)
	return px, py
}

// Include the numeric request even for a skipped step, but only report
// resolved points the executor actually evaluated. No keys or command text.
func (cmd SkydiveCommand) appendPointerFields(fields []logging.Field) []logging.Field {
	t := cmd.PointerTrace
	add := func(key string, value any) {
		fields = append(fields, logging.Field{Key: key, Value: value})
	}
	if t.FrameSeq != "" {
		add("frame_seq", t.FrameSeq)
		add("frame_age_ms", t.FrameAgeMS)
		add("frame_width", t.Width)
		add("frame_height", t.Height)
		add("active_x", t.ActiveX)
		add("active_y", t.ActiveY)
		add("active_width", t.ActiveWidth)
		add("active_height", t.ActiveHeight)
		orientation := "portrait"
		if t.ActiveWidth > t.ActiveHeight {
			orientation = "landscape"
		}
		add("orientation", orientation)
		if t.TouchpadTurn != "" {
			add("touchpad_turn", t.TouchpadTurn)
		}
		add("cursor_x", t.CursorX)
		add("cursor_y", t.CursorY)
	}
	if cmd.Type == "computer.scroll" {
		if cmd.DX != nil {
			add("raw_dx", *cmd.DX)
		} else if cmd.DeltaX != nil {
			add("raw_dx", *cmd.DeltaX)
		}
		if cmd.DY != nil {
			add("raw_dy", *cmd.DY)
		} else if cmd.DeltaY != nil {
			add("raw_dy", *cmd.DeltaY)
		} else if cmd.Y != nil {
			mode, y := skydiveAxis(cmd.Y)
			add("y_mode", mode)
			if mode != "invalid" {
				add("raw_dy", y)
			}
		}
		if t.ScrollX != 0 || t.ScrollY != 0 {
			add("ticks_x", t.ScrollX)
			add("ticks_y", t.ScrollY)
		}
		return fields
	}
	point := func(prefix string, request SkydivePoint, mapped *SkydiveMappedPoint) {
		axis := func(name string, mode string, raw, pixel, normalized float64, origin, size, tolerance int) {
			add(prefix+name+"_mode", mode)
			switch mode {
			case "absolute", "relative":
				add(prefix+"raw_"+name, raw)
			case "invalid":
				add(prefix+name+"_error", "malformed")
			}
			if mapped == nil {
				return
			}
			add(prefix+"pixel_"+name, pixel)
			adjusted, overflow := skydiveEdge(pixel, origin, size, tolerance)
			if overflow != 0 {
				add(prefix+"overflow_"+name, overflow)
				if adjusted == pixel {
					add(prefix+name+"_error", "out_of_bounds")
				} else if mapped.Valid {
					add(prefix+"clamped_"+name, adjusted)
				}
			}
			if mapped.Valid {
				add(prefix+"normalized_"+name, math.Round(normalized*1000)/1000)
			}
		}
		xMode, x := skydiveAxis(request.X)
		yMode, y := skydiveAxis(request.Y)
		var p SkydiveMappedPoint
		if mapped != nil {
			p = *mapped
		}
		axis("x", xMode, x, p.PixelX, p.NormalizedX, t.ActiveX, t.ActiveWidth, skydiveEdgeToleranceX)
		axis("y", yMode, y, p.PixelY, p.NormalizedY, t.ActiveY, t.ActiveHeight, skydiveEdgeToleranceY)
	}
	target := cmd.SkydivePoint
	if cmd.Type == "computer.drag" {
		var origin SkydivePoint
		if cmd.From != nil {
			origin = *cmd.From
		}
		point("from_", origin, t.From)
		if cmd.To != nil {
			target = *cmd.To
		}
	}
	point("", target, t.Target)
	return fields
}
