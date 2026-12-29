package agent

import (
	"context"
	"errors"
	"time"

	"aico-agent/internal/agenttask"
)

var errMemoryEditsRejected = errors.New("memory validation rejected the staged edits")

// recapStepTimeout is the time a recap run is given per step after dispatch.
// A recap makes one tool call per step, so its execution timeout grows with
// its step budget.
const recapStepTimeout = 8 * time.Second

func memoryTaskFailedDefinitively(err error) bool {
	return errors.Is(err, errMemoryEditsRejected) || silentTaskFailedDefinitively(err)
}

func submitMemoryTask(ctx context.Context, manager *agenttask.Manager, req agenttask.Request) error {
	req.Kind = agenttask.KindRecap
	return submitSilentTask(ctx, manager, req, memoryMaintenanceIdle(ctx))
}
