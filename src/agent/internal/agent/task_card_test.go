package agent

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"aico-agent/internal/agenttask"
)

func TestTaskCardLifecycle(t *testing.T) {
	s := &Server{}
	store := s.rawConversation()
	updates := make(chan conversationUpdate, 10)
	store.subscribers[updates] = struct{}{}
	runner := &scriptedTaskRunner{runs: make(chan scriptedRun, 1)}
	tasks := agenttask.NewManager(runner)
	defer tasks.Close()
	tasks.SetCardSink(s.PublishTaskCard)
	task, err := tasks.Create("Find a cafe")
	if err != nil {
		t.Fatal(err)
	}
	run := runner.next(t)
	agenttask.StepRecorderFromContext(run.ctx)(agenttask.ProgressStep("Checking hours"))
	run.done <- "Open until six"
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	if _, err := tasks.Wait(ctx, task.ID); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"queued", "running", "running", "completed"} {
		select {
		case update := <-updates:
			row := update.Message
			var data struct{ Summary string }
			if row.Card == nil || row.TaskID != task.ID || row.Status != want || row.Content != task.Prompt || json.Unmarshal(row.Card.Data, &data) != nil || data.Summary != task.Prompt {
				t.Fatalf("want %+v, got %+v", want, row)
			}
		default:
			t.Fatalf("missing update: %+v", want)
		}
	}
	if len(store.messages) != 1 {
		t.Fatalf("got %d task rows", len(store.messages))
	}
}
