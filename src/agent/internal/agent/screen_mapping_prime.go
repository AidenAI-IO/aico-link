package agent

import (
	"context"
	"fmt"
)

// PrimeScreenMapping captures one screenshot so shared screenState has current
// frame dimensions and active-area metadata before the first input action.
func (s *ToolSet) PrimeScreenMapping(ctx context.Context) error {
	if s == nil {
		return fmt.Errorf("tool set is not configured")
	}
	tool, ok := s.Get("screenshot")
	if !ok || tool == nil {
		return fmt.Errorf("screenshot tool is not available")
	}
	if _, err := tool.Call(ctx, "{}"); err != nil {
		return fmt.Errorf("capture screenshot: %w", err)
	}
	if s.screen == nil {
		return nil
	}
	width, height, active, _, ok := s.screen.ActiveAreaWithAge()
	if !ok || width <= 0 || height <= 0 || !active.Valid {
		return fmt.Errorf("screenshot did not establish screen mapping")
	}
	return nil
}
