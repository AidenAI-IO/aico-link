package agent

import (
	"context"
	"errors"
	"strings"

	"aico-agent/internal/agenttask"
	"github.com/tmc/langchaingo/agents"
)

var errSilentTaskUnconfirmed = errors.New("silent task returned without confirming completion")

// silentTaskFailedDefinitively reports a failure that the same material is
// likely to repeat. Producers count these and give up on the material after a
// few runs. Outages, cancellation and queue contention are retried freely. A
// model that keeps returning neither a tool call nor an answer has not done
// the work: a silent task must end with DONE even when nothing changes.
func silentTaskFailedDefinitively(err error) bool {
	for _, definitive := range []error{errWorkerIncomplete, errModelOutputTruncated, errSilentTaskUnconfirmed, agents.ErrAgentNoReturn} {
		if errors.Is(err, definitive) {
			return true
		}
	}
	return false
}

// silentTaskConfirmed accepts a final answer that is the word DONE on its own,
// ignoring case, surrounding spaces, Markdown emphasis and closing punctuation,
// as in "Done." or "**DONE!**". A question, a refusal or any further text is not
// a confirmation.
func silentTaskConfirmed(answer string) bool {
	answer = strings.TrimSpace(answer)
	answer = strings.Trim(answer, "*_`\"' ")
	answer = strings.TrimRight(answer, ".!。！")
	answer = strings.Trim(answer, "*_`\"' ")
	return strings.EqualFold(answer, "DONE")
}

// A producer can only commit the working copy owned by its own submission.
func submitSilentTask(ctx context.Context, manager *agenttask.Manager, req agenttask.Request, onlyIfIdle bool) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	req.Silent = true
	req.SystemPrompt += "\nCall one tool at a time. After all work is complete, reply with DONE."
	submit := manager.Submit
	if onlyIfIdle {
		submit = manager.SubmitIfIdle
	}
	task, err := submit(req)
	if err != nil {
		return err
	}
	result, err := manager.Wait(ctx, task.ID)
	if err != nil {
		_, _, _ = manager.Cancel(task.ID)
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	switch result.Status {
	case agenttask.StatusCancelled:
		return context.Canceled
	case agenttask.StatusCompleted:
		if silentTaskConfirmed(result.Result) {
			return nil
		}
		return errSilentTaskUnconfirmed
	default:
		if result.Err != nil {
			return result.Err
		}
		return errors.New(result.Error)
	}
}
