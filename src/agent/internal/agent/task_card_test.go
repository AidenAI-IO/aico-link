package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"slices"
	"strings"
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

func TestWorkerResultPreviews(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("AICO_SHARE_DIR", dir)
	path := dir + "/report.html"
	if err := os.WriteFile(path, []byte("report"), 0600); err != nil {
		t.Fatal(err)
	}
	s := &Server{}
	store := s.rawConversation()
	runner := &scriptedTaskRunner{runs: make(chan scriptedRun, 1)}
	tasks := agenttask.NewManager(runner)
	defer tasks.Close()
	tasks.SetCardSink(s.PublishTaskCard)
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
		row := store.messages[len(store.messages)-1]
		data := string(row.Data)
		if row.Kind != "result" || strings.Contains(data, "private") || strings.Contains(data, "report.html") == private || strings.Contains(data, "420") != private {
			t.Fatal(data)
		}
	}
	if len(store.messages) != 4 {
		t.Fatal(len(store.messages))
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
