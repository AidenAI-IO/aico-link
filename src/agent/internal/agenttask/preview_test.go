package agenttask

import (
	"context"
	"encoding/json"
	"testing"

	"aico-agent/internal/eventqueue"
)

type previewRunner func(context.Context, Task, string) (string, error)

func (f previewRunner) Run(ctx context.Context, task Task, prompt string) (string, error) {
	return f(ctx, task, prompt)
}

// A goal update can discard a run that read health data. The next run must
// still show no file, and none of the first run's cards.
func TestRerunKeepsSensitivityButNotPreviews(t *testing.T) {
	queue, err := eventqueue.Open("")
	if err != nil {
		t.Fatal(err)
	}
	var manager *Manager
	runs := 0
	manager = NewManager(previewRunner(func(ctx context.Context, task Task, _ string) (string, error) {
		runs++
		if runs == 1 {
			Previews(ctx).Record("health_query", true, Preview{Title: "sleep", Data: json.RawMessage(`{}`)})
			if _, err := manager.Update(task.ID, "Write a report"); err != nil {
				t.Error(err)
			}
			return "stale", nil
		}
		Previews(ctx).Record("schedule", false, Preview{Title: "schedule", Data: json.RawMessage(`{}`)})
		Previews(ctx).Record("finish", false, Preview{Title: "report.html", Data: json.RawMessage(`{}`)})
		return "done", nil
	}))
	defer manager.Close()
	if err := manager.SetDeliveryQueue(queue); err != nil {
		t.Fatal(err)
	}
	task, err := manager.Create("Check my sleep")
	if err != nil {
		t.Fatal(err)
	}
	waitForStatus(t, manager, task.ID, StatusCompleted)
	for _, pending := range queue.ListPending() {
		if result, ok := DecodeResult(pending.Event); ok {
			if runs != 2 || len(result.Previews) != 1 || result.Previews[0].Source != "schedule" {
				t.Fatalf("after %d runs, previews = %+v", runs, result.Previews)
			}
			return
		}
	}
	t.Fatal("no result event")
}
