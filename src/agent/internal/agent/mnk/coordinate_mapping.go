package mnk

import (
	"context"

	"aico-agent/internal/agent/screen"
)

// CoordinateMapping pins a displayed frame's geometry for one input operation.
// It does not replace the shared screenshot calibration.
type CoordinateMapping struct {
	Width        int                     `json:"source_width"`
	Height       int                     `json:"source_height"`
	Active       screen.ScreenActiveArea `json:"active_area"`
	TouchpadTurn *TouchpadTurn           `json:"touchpad_turn,omitempty"`
}

type coordinateMappingKey struct{}

func WithCoordinateMapping(ctx context.Context, mapping CoordinateMapping) context.Context {
	if mapping.TouchpadTurn != nil {
		turn := *mapping.TouchpadTurn
		mapping.TouchpadTurn = &turn
	}
	return context.WithValue(ctx, coordinateMappingKey{}, mapping)
}
