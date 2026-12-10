package agent

import (
	"context"
	"strings"

	"aico-agent/internal/agenttask"
)

// TaskManager is shared by every producer using this runtime, including idle
// maintenance that may start before the daemon attaches its observers.
func (r *Runtime) TaskManager() *agenttask.Manager {
	r.taskManagerMu.Lock()
	defer r.taskManagerMu.Unlock()
	if r.taskManager == nil {
		r.taskManager = agenttask.NewManager(runtimeWorker{r})
	}
	return r.taskManager
}

type runtimeWorker struct{ runtime *Runtime }

func (w runtimeWorker) Run(ctx context.Context, task agenttask.Task, input string) (string, error) {
	result, err := w.runtime.RunWorker(ctx, task.ID, RunRequest{
		Worker: &task.Request, Input: WorkerUserMessage(task.Prompt, input),
		WaitForIdle: true, TaskCreatedAt: task.CreatedAt,
	})
	return result.Output, err
}

func taskInput(description, material string) string {
	if material == "" {
		return description
	}
	return description + "\n\n" + material
}

// WakeMemoryMaintenance asks the idle memory worker to look again, so a
// finished recap can publish a follow-up task when work remains.
func (r *Runtime) WakeMemoryMaintenance() {
	if r == nil {
		return
	}
	plane, ok := r.memoryPlane.(*FilesystemMemoryPlane)
	if !ok || plane == nil {
		return
	}
	plane.memoryWorkerMu.RLock()
	worker := plane.memoryWorker
	plane.memoryWorkerMu.RUnlock()
	if worker != nil {
		worker.Notify()
	}
}

// WorkerUserMessage is the user message for one fresh worker run. A follow-up that
// does not already include the task goal is appended to that goal.
func WorkerUserMessage(goal, prompt string) string {
	goal = strings.TrimSpace(goal)
	prompt = strings.TrimSpace(prompt)
	if goal == "" || prompt == "" || prompt == goal || strings.Contains(prompt, goal) {
		return prompt
	}
	return goal + "\n\n" + prompt
}
