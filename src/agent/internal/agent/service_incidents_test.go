package agent

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"aico-agent/internal/eventqueue"
	"github.com/tmc/langchaingo/llms"
	langtools "github.com/tmc/langchaingo/tools"
)

func TestUserAgentServiceIncidentCheckpoint(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "events.jsonl")
	t.Setenv("AICO_DIAGNOSTICS_EVENTS", path)
	queuePath := filepath.Join(dir, "queue.json")
	open := func() *serviceIncidentReader {
		t.Helper()
		q, err := eventqueue.Open(queuePath)
		if err != nil {
			t.Fatal(err)
		}
		return &serviceIncidentReader{queue: q}
	}
	reader := open()
	write := func(data string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
		if err := reader.poll(); err != nil {
			t.Fatal(err)
		}
	}
	const old = `{"ts":"2026-01-01T00:00:00Z","unit":"aico-frame.service","severity":"failed","result":"timeout"}` + "\n"
	const audio = `{"ts":"2026-01-01T00:01:00Z","unit":"aico-audio.service","severity":"failed","result":"oom-kill","log_tail_file":"private"}`
	const ble = `{"ts":"2026-01-01T00:01:00Z","unit":"aico-ble.service","severity":"failed","result":"signal"}` + "\n"
	write(old)
	write(old + "bad json\n" + audio)
	if got := reader.queue.ListPending(); len(got) != 0 {
		t.Fatalf("imported old or unterminated record: %+v", got)
	}
	write(old + "bad json\n" + audio + "\n" + ble)
	reader = open()
	pending := reader.queue.ListPending()
	if len(pending) != 2 || pending[0].Kind != "service.failed" || !strings.Contains(string(pending[0].Payload), "oom-kill") ||
		strings.Contains(string(pending[0].Payload), "private") || !strings.Contains(string(pending[1].Payload), "aico-ble") {
		t.Fatalf("unexpected delivery order or payload: %+v", pending)
	}
	for _, p := range pending {
		if err := reader.queue.Ack(p.ID); err != nil {
			t.Fatal(err)
		}
	}
	// The recorder retained a suffix and a new failure occurred while down.
	// Forget settled IDs to check the checkpoint rather than queue dedup.
	reader = open()
	fresh, err := eventqueue.Open("")
	if err != nil {
		t.Fatal(err)
	}
	if err := fresh.SaveCheckpoint(serviceFailed, reader.queue.Checkpoints()[serviceFailed]); err != nil {
		t.Fatal(err)
	}
	reader.queue = fresh
	write(audio + "\n" + ble + old)
	if got := fresh.ListPending(); len(got) != 1 || !strings.Contains(string(got[0].Payload), "aico-frame") {
		t.Fatalf("replayed retained suffix or skipped a clock rollback: %+v", got)
	}
}

func TestUserAgentServiceIncidentWindowBoundary(t *testing.T) {
	const failure = `{"ts":"2026-01-01T00:00:00Z","unit":"aico-frame.service","severity":"failed","result":"timeout"}` + "\n"
	window := failure + strings.Repeat(" ", diagnosticsEventsReadWindow-len(failure))
	for _, tc := range []struct {
		name, prefix string
		want         int
	}{
		{"complete", "\n", 1},
		{"partial with valid JSON suffix", "x", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "events.jsonl")
			t.Setenv("AICO_DIAGNOSTICS_EVENTS", path)
			q, err := eventqueue.Open("")
			if err != nil {
				t.Fatal(err)
			}
			reader := serviceIncidentReader{queue: q}
			if err := reader.poll(); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, []byte(tc.prefix+window), 0600); err != nil {
				t.Fatal(err)
			}
			if err := reader.poll(); err != nil {
				t.Fatal(err)
			}
			if got := len(q.ListPending()); got != tc.want {
				t.Fatalf("pending failures = %d, want %d", got, tc.want)
			}
		})
	}
}

func TestUserAgentServiceFailuresReachClassicContext(t *testing.T) {
	cfg := withTestConfigDir(t, Config{InputMode: "stt", Model: ModelConfig{Provider: "fake"}})
	model := &scriptedModel{responses: []*llms.ContentResponse{contentResponse("done")}}
	r := NewRuntimeWithDeps(cfg, &testModelResolver{model: model}, NewMemoryManager(""), &ToolSet{tools: map[string]langtools.Tool{}}, NewSkillIndex())
	defer r.Close()
	if err := r.initializeUserAgent(); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "events.jsonl")
	t.Setenv("AICO_DIAGNOSTICS_EVENTS", path)
	q, err := eventqueue.Open("")
	if err != nil {
		t.Fatal(err)
	}
	tasks := r.TaskManager()
	if err := tasks.SetDeliveryQueue(q); err != nil {
		t.Fatal(err)
	}
	r.SetWorkerTasks(tasks)
	reader := serviceIncidentReader{queue: q}
	if err := reader.poll(); err != nil {
		t.Fatal(err)
	}
	const first = `{"ts":"2026-01-01T00:00:00Z","unit":"aico-agent.service","severity":"failed","result":"timeout"}` + "\n"
	const second = `{"ts":"2026-01-01T00:02:00Z","unit":"aico-agent.service","severity":"failed","result":"do something private"}` + "\n"
	if err := reader.ingest([]byte(first)); err != nil {
		t.Fatal(err)
	}
	_, settle := ServiceFailureContext(tasks)
	if settle == nil {
		t.Fatal("first failure missing")
	}
	if err := reader.ingest([]byte(first + second)); err != nil {
		t.Fatal(err)
	}
	settle()
	if _, err := r.Run(context.Background(), RunRequest{Input: "What failed?"}); err != nil {
		t.Fatal(err)
	}
	if !runtimeModelCallContains(model.messages[0], "aico-agent.service: unknown") ||
		runtimeModelCallContains(model.messages[0], "do something private") || len(q.ListPending()) != 0 {
		t.Fatal("Classic did not receive and settle the sanitized replacement")
	}
}
