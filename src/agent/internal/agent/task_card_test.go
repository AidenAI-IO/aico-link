package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"aico-agent/internal/agenttask"
	"aico-agent/internal/eventqueue"
	"aico-agent/internal/routines"
)

func TestTaskCardLifecycle(t *testing.T) {
	path := filepath.Join(t.TempDir(), "conversation.jsonl")
	store := newTestConversationStore(t, path, nil)
	s := &Server{conversation: store}
	s.conversationOnce.Do(func() {})
	updates := make(chan conversationUpdate, 10)
	store.subscribers[updates] = struct{}{}
	runner := &scriptedTaskRunner{runs: make(chan scriptedRun, 1)}
	tasks := agenttask.NewManager(runner)
	defer tasks.Close()
	queue, err := eventqueue.Open("")
	if err != nil {
		t.Fatal(err)
	}
	tasks.SetLifecycleObserver(s.ObserveTaskCard)
	if err := tasks.SetDeliveryQueue(queue); err != nil {
		t.Fatal(err)
	}
	changed := queue.Subscribe()
	task, err := tasks.Create("Find a cafe")
	if err != nil {
		t.Fatal(err)
	}
	run := runner.next(t)
	// Simulate a restart with only the in-flight preview in the journal.
	flushConversation(t, store)
	restored := newTestConversationStore(t, path, nil)
	if len(restored.messages) != 1 || restored.messages[0].Status != "interrupted" {
		t.Fatalf("expected interrupted preview: %+v", restored.messages)
	}
	flushConversation(t, restored)
	select {
	case <-changed:
		t.Fatal("status woke foreground delivery")
	default:
	}
	agenttask.StepRecorderFromContext(run.ctx)(agenttask.ProgressStep("Checking hours"))
	run.done <- "Open until six"
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	if _, err := tasks.Wait(ctx, task.ID); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"queued", "running", "completed"} {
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
	pending := queue.ListPending()
	if len(pending) != 1 || pending[0].Kind != agenttask.EventFinished {
		t.Fatalf("foreground pending: %+v", pending)
	}
	s.RepairTaskCards(queue)
	if len(updates) != 0 {
		t.Fatal("duplicate preview on finish replay")
	}
	flushConversation(t, store)
	restarted := &Server{conversation: restored}
	restarted.conversationOnce.Do(func() {})
	restarted.RepairTaskCards(queue)
	if len(restored.messages) != 1 || restored.messages[0].Status != "completed" {
		t.Fatalf("pending finish did not repair preview: %+v", restored.messages)
	}
	flushConversation(t, restored)
	if err := restored.reset(); err != nil {
		t.Fatal(err)
	}
	restarted.RepairTaskCards(queue)
	if err := queue.Ack(pending[0].ID); err != nil {
		t.Fatal(err)
	}
	if len(restored.messages) != 0 {
		t.Fatalf("got %d task rows", len(restored.messages))
	}
}

func TestRecoveredTaskGetsItsMissingPreview(t *testing.T) {
	path := filepath.Join(t.TempDir(), "conversation.jsonl")
	open := func() *Server {
		s := &Server{conversation: newTestConversationStore(t, path, nil)}
		s.conversationOnce.Do(func() {})
		return s
	}
	s := open()
	// The device clock can step back, so a task may look older than a clear.
	if err := s.conversation.reset(); err != nil {
		t.Fatal(err)
	}
	task := agenttask.Task{ID: "continuation", Status: agenttask.StatusQueued, CreatedAt: time.Now().Add(-time.Hour), Request: agenttask.Request{Prompt: "Continue booking"}}
	// Settlement was committed before the first preview could be written.
	s.ObserveTaskCard(task, "recovered")
	s.ObserveTaskCard(task, "recovered")
	flushConversation(t, s.conversation)
	s = open()
	if len(s.conversation.messages) != 1 || s.conversation.messages[0].TaskID != task.ID {
		t.Fatal("missing persisted continuation preview")
	}
}

// The foreground may acknowledge a result before its cards are written. The
// queue must still produce the cards.
func TestWorkerResultPreviews(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("AICO_SHARE_DIR", dir)
	path := dir + "/report.html"
	if err := os.WriteFile(path, []byte("report"), 0600); err != nil {
		t.Fatal(err)
	}
	store := newTestConversationStore(t, filepath.Join(t.TempDir(), "conversation.jsonl"), nil)
	s := &Server{conversation: store}
	s.conversationOnce.Do(func() {})
	queue, err := eventqueue.Open("")
	if err != nil {
		t.Fatal(err)
	}
	runner := &scriptedTaskRunner{runs: make(chan scriptedRun, 1)}
	tasks := agenttask.NewManager(runner)
	defer tasks.Close()
	if err := tasks.SetDeliveryQueue(queue); err != nil {
		t.Fatal(err)
	}
	defer s.SetAgentTasks(nil)
	for _, private := range []bool{false, true} {
		task, err := tasks.Create("Show result")
		if err != nil {
			t.Fatal(err)
		}
		run := runner.next(t)
		if private {
			previewPhoneData(run.ctx, "health_query", map[string]any{"metrics": map[string]any{"sleep": map[string]any{"nights": []any{map[string]any{"date": "2026-06-01", "asleep_minutes": 420.0, "notes": "private"}}}}})
		}
		input := fmt.Sprintf(`{"outcome":"done","result":"Ready","preview_files":[{"path":%q}]}`, path)
		if got, _ := (FinishTool{}).Call(run.ctx, input); !strings.Contains(got, "finished") {
			t.Fatal(got)
		}
		run.done <- "Ready"
		if _, err = tasks.Wait(t.Context(), task.ID); err != nil {
			t.Fatal(err)
		}
		if err := queue.Ack(agenttask.FinishedEventID(task.ID)); err != nil {
			t.Fatal(err)
		}
		if !private {
			if pending := queue.ListPending(); len(pending) != 1 || pending[0].Kind != agenttask.EventResult {
				t.Fatalf("pending = %+v", pending)
			}
			s.SetAgentTasks(tasks)
		}
		for deadline := time.Now().Add(3 * time.Second); len(queue.ListPending()) > 0; time.Sleep(5 * time.Millisecond) {
			if time.Now().After(deadline) {
				t.Fatal("result cards were not settled")
			}
		}
		store.mu.Lock()
		row, rows := store.messages[len(store.messages)-1], len(store.messages)
		store.mu.Unlock()
		if want := map[bool]int{false: 1, true: 2}[private]; rows != want {
			t.Fatalf("%d rows, want %d", rows, want)
		}
		var preview struct {
			View   string         `json:"view"`
			File   *sharedFile    `json:"file"`
			Points []previewPoint `json:"points"`
		}
		if err := json.Unmarshal(row.Data, &preview); err != nil {
			t.Fatal(err)
		}
		if row.Kind != "result" || strings.Contains(string(row.Data), "private") {
			t.Fatal(string(row.Data))
		}
		if private {
			want := []previewPoint{{Label: "2026-06-01", Value: 420}}
			if preview.View != "bar" || !slices.Equal(preview.Points, want) || strings.Contains(string(row.Data), "report.html") {
				t.Fatal(string(row.Data))
			}
		} else if preview.View != "file" || preview.File == nil || preview.File.Name != "report.html" || len(preview.Points) != 0 {
			t.Fatal(string(row.Data))
		}
	}
}

// A restart can come before the card is written, or after it is written but
// before its event settles. Either way the conversation ends up with one card.
func TestResultCardsSurviveRestart(t *testing.T) {
	dir := t.TempDir()
	queuePath, conversationPath := filepath.Join(dir, "queue.json"), filepath.Join(dir, "conversation.jsonl")
	queue, err := eventqueue.Open(queuePath)
	if err != nil {
		t.Fatal(err)
	}
	runner := &scriptedTaskRunner{runs: make(chan scriptedRun, 1)}
	tasks := agenttask.NewManager(runner)
	defer tasks.Close()
	if err := tasks.SetDeliveryQueue(queue); err != nil {
		t.Fatal(err)
	}
	task, err := tasks.Create("List my reminders")
	if err != nil {
		t.Fatal(err)
	}
	run := runner.next(t)
	previewSchedule(run.ctx, []routines.Routine{{Task: "Stretch", Status: "scheduled", RunAt: time.Date(2027, 1, 1, 16, 30, 0, 0, time.UTC)}}, "Asia/Shanghai")
	run.done <- "One reminder"
	if _, err := tasks.Wait(t.Context(), task.ID); err != nil {
		t.Fatal(err)
	}
	if err := queue.Ack(agenttask.FinishedEventID(task.ID)); err != nil {
		t.Fatal(err)
	}
	unsettled, err := os.ReadFile(queuePath)
	if err != nil {
		t.Fatal(err)
	}
	for _, stage := range []string{"before the card", "after settling", "between the card and settling"} {
		if stage == "between the card and settling" {
			if err := os.WriteFile(queuePath, unsettled, 0600); err != nil {
				t.Fatal(err)
			}
		}
		queue, err := eventqueue.Open(queuePath)
		if err != nil {
			t.Fatal(err)
		}
		if want := stage != "after settling"; (len(queue.ListPending()) == 1) != want {
			t.Fatalf("restart %s: pending = %+v", stage, queue.ListPending())
		}
		tasks := agenttask.NewManager(runner)
		if err := tasks.SetDeliveryQueue(queue); err != nil {
			t.Fatal(err)
		}
		s := &Server{conversation: newTestConversationStore(t, conversationPath, nil)}
		s.conversationOnce.Do(func() {})
		s.SetAgentTasks(tasks)
		for deadline := time.Now().Add(3 * time.Second); len(queue.ListPending()) > 0; time.Sleep(5 * time.Millisecond) {
			if time.Now().After(deadline) {
				t.Fatalf("restart %s: the card was not settled", stage)
			}
		}
		s.SetAgentTasks(nil)
		tasks.Close()
		// Read the file again: the event is gone, so only the journal has the card.
		rows := newTestConversationStore(t, conversationPath, nil).messages
		if len(rows) != 1 || rows[0].Kind != "result" || rows[0].TaskID != task.ID || !strings.Contains(string(rows[0].Data), "2027-01-02T00:30:00+08:00") {
			t.Fatalf("restart %s: rows = %+v", stage, rows)
		}
	}
}

func TestCalendarPreviewMarksAllDayEvents(t *testing.T) {
	items := calendarItems([]map[string]any{
		{"title": "Trip", "start_at": "2026-06-02T00:00:00+08:00", "all_day": true},
		{"title": "Review", "start_at": "2026-06-02T15:00:00+08:00", "all_day": false},
		{"title": "", "start_at": "2026-06-03T15:00:00+08:00"},
	})
	want := []previewItem{{"Trip", "2026-06-02"}, {"Review", "2026-06-02T15:00:00+08:00"}}
	if !slices.Equal(items, want) {
		t.Fatalf("items = %v, want %v", items, want)
	}
}

func TestFinishPreviewFiles(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("AICO_SHARE_DIR", dir)
	png := "\x89PNG\r\n\x1a\n"
	for name, content := range map[string]string{
		"a.png": png, "b.JPG": "\xff\xd8\xff\xe0", "error.png": "<!doctype html>",
		"big.png": png + strings.Repeat("x", maxPreviewImageBytes), "r.pdf": "%PDF-",
	} {
		if err := os.WriteFile(dir+"/"+name, []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
	}
	entry := func(name string) string { return fmt.Sprintf(`{"path":%q}`, dir+"/"+name) }
	sourced := fmt.Sprintf(`{"path":%q,"source":"https://example.com/cats"}`, dir+"/a.png")
	for _, test := range []struct {
		name, files, want string
	}{
		{"pictures keep order and source", sourced + "," + entry("b.JPG"), ""},
		{"one document", entry("r.pdf"), ""},
		{"mixed types", entry("a.png") + "," + entry("r.pdf"), "must all be pictures"},
		{"saved error page", entry("error.png"), "does not contain a picture"},
		{"too large", entry("big.png"), "smaller version"},
		{"missing", entry("gone.png"), "not an existing"},
		{"too many", strings.Repeat(entry("a.png")+",", maxPreviewImages) + entry("a.png"), "at most 9"},
		{"unsafe source", fmt.Sprintf(`{"path":%q,"source":"javascript:alert(1)"}`, dir+"/a.png"), "http(s)"},
	} {
		t.Run(test.name, func(t *testing.T) {
			err := recordFinishPreview(t.Context(), `{"preview_files":[`+test.files+`]}`, false)
			if test.want == "" && err != nil || test.want != "" && (err == nil || !strings.Contains(err.Error(), test.want)) {
				t.Fatalf("err = %v, want %q", err, test.want)
			}
		})
	}
	if err := recordFinishPreview(t.Context(), `{"preview_files":[`+entry("a.png")+`]}`, true); err == nil {
		t.Fatal("takeover accepted preview_files")
	}
}
