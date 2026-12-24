package agent

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"aico-agent/internal/agenttask"
	"aico-agent/internal/eventqueue"
	"github.com/tmc/langchaingo/llms"
	langtools "github.com/tmc/langchaingo/tools"
)

func TestParseFinishValidatesTakeover(t *testing.T) {
	const base = `{"result":"Need you.","outcome":"takeover","instruction":"Decide.",`
	for name, tc := range map[string]struct {
		input string
		valid bool
	}{
		"done":                {`{"result":"All set.","outcome":"done"}`, true},
		"no result":           {`{"result":" ","outcome":"done"}`, false},
		"approval":            {base + `"type":"approval","reason":"sensitive_operation"}`, true},
		"payment by user":     {base + `"type":"user_action","reason":"payment"}`, true},
		"payment approval":    {base + `"type":"approval","reason":"payment"}`, false},
		"payment choice":      {base + `"type":"choice","reason":"payment","options":["Pay","Cancel"]}`, false},
		"choice":              {base + `"type":"choice","reason":"ambiguous_situation","options":["A","B"]}`, true},
		"one option":          {base + `"type":"choice","reason":"ambiguous_situation","options":["A"]}`, false},
		"repeated option":     {base + `"type":"choice","reason":"ambiguous_situation","options":["A"," A "]}`, false},
		"unknown reason":      {base + `"type":"user_action","reason":"bored"}`, false},
		"missing type":        {base + `"reason":"stuck"}`, false},
		"missing instruction": {`{"result":"Need you.","outcome":"takeover","type":"user_action","reason":"stuck"}`, false},
	} {
		if _, _, err := parseFinish(tc.input); (err == nil) != tc.valid {
			t.Errorf("%s: err = %v, want valid = %t", name, err, tc.valid)
		}
	}
}

// Both kinds of Worker end on finish, and a rejected call leaves the run
// going so the model can correct it.
func TestWorkerFinishHandsOverToTheUser(t *testing.T) {
	for _, kind := range []agenttask.Kind{agenttask.KindGUI, agenttask.KindBackground} {
		t.Run(string(kind), func(t *testing.T) {
			cfg := withTestConfigDir(t, Config{Model: ModelConfig{Provider: "fake"}, Instruction: "Answer directly."})
			model := &scriptedModel{responses: []*llms.ContentResponse{
				toolCallResponse("call-1", toolFinish, `{"result":"Ready to pay.","outcome":"takeover","type":"approval","reason":"payment","instruction":"Pay?"}`),
				toolCallResponse("call-2", toolFinish, `{"result":"Two contacts match.","outcome":"takeover","type":"choice","reason":"ambiguous_situation","instruction":"Which one?","options":["Work","School"]}`),
				contentResponse("Called Alex at school."),
			}}
			rt := NewRuntimeWithDeps(cfg, &testModelResolver{model: model}, NewMemoryManager(""), &ToolSet{tools: map[string]langtools.Tool{}}, NewSkillIndex())
			t.Cleanup(func() { _ = rt.Close() })
			tasks := rt.TaskManager()
			q, err := eventqueue.Open("")
			if err != nil {
				t.Fatal(err)
			}
			if err := tasks.SetDeliveryQueue(q); err != nil {
				t.Fatal(err)
			}
			task, err := tasks.Submit(agenttask.Request{Kind: kind, SystemPrompt: "Work.", Prompt: "call Alex"})
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			task, err = tasks.Wait(ctx, task.ID)
			if err != nil || task.Status != agenttask.StatusCompleted || task.Result != "Two contacts match." {
				t.Fatalf("task = %+v, err = %v", task, err)
			}
			want := []agenttask.TakeoverOption{{ID: "1", Label: "Work"}, {ID: "2", Label: "School"}}
			if task.Takeover == nil || task.Takeover.Type != agenttask.TakeoverChoice || !slices.Equal(task.Takeover.Options, want) {
				t.Fatalf("takeover = %+v", task.Takeover)
			}
			if len(model.messages) != 2 {
				t.Fatalf("model turns = %d, want 2", len(model.messages))
			}
			// The answer continues the same conversation as a new task.
			next, err := tasks.ResolveTakeover(task.ID, "2", func(kind agenttask.Kind, goal string) agenttask.Request {
				return agenttask.Request{Kind: kind, SystemPrompt: "Work.", Prompt: goal}
			})
			if err != nil {
				t.Fatal(err)
			}
			if done, err := tasks.Wait(ctx, next.ID); err != nil || done.Result != "Called Alex at school." || done.Prompt != "call Alex" {
				t.Fatalf("continued task = %+v, err = %v", done, err)
			}
			asked, answered, goals := -1, -1, 0
			for i, message := range model.messages[2] {
				text := fmt.Sprint(message.Parts)
				if message.Role == llms.ChatMessageTypeTool && strings.Contains(text, "waiting_for_user") {
					asked = i
				}
				if strings.Contains(text, "The user chose: School") {
					answered = i
				}
				if message.Role == llms.ChatMessageTypeHuman && strings.Contains(text, "call Alex") {
					goals++
				}
			}
			if asked < 0 || answered <= asked || goals != 1 {
				t.Fatalf("asked = %d, answered = %d, goals = %d in %+v", asked, answered, goals, model.messages[2])
			}
		})
	}
}

func TestWorkerResultCards(t *testing.T) {
	cfg := withTestConfigDir(t, Config{Model: ModelConfig{Provider: "fake"}, Instruction: "Answer directly."})
	model := &scriptedModel{responses: []*llms.ContentResponse{
		toolCallResponse("health", toolBridgeHealth, `{"metrics":["steps"]}`),
		toolCallResponse("calendar", toolBridgeCalendar, `{"action":"query"}`),
		toolCallResponse("done", toolFinish, `{"result":"12345 steps","outcome":"done","present":["health","calendar","calendar","unknown"]}`),
	}}
	rt := NewRuntimeWithDeps(cfg, &testModelResolver{model: model}, NewMemoryManager(""), &ToolSet{tools: map[string]langtools.Tool{}}, NewSkillIndex())
	t.Cleanup(func() { _ = rt.Close() })
	tasks := rt.TaskManager()
	q, err := eventqueue.Open("")
	if err != nil {
		t.Fatal(err)
	}
	s := &Server{}
	path := t.TempDir() + "/messages.jsonl"
	s.conversationOnce.Do(func() { s.conversation = newTestConversationStore(t, path, func(err error) { t.Error(err) }) })
	tasks.SetCardSink(s.PublishCards)
	if err := tasks.SetDeliveryQueue(q); err != nil {
		t.Fatal(err)
	}
	task, err := tasks.Submit(agenttask.Request{Kind: agenttask.KindBackground, SystemPrompt: "Work.", Prompt: "Show steps and check calendar", Tools: []agenttask.Tool{
		agenttask.Bind(&staticTool{name: toolBridgeHealth, output: `{"ok":true,"metrics":{"steps":{"total":12345},"extra":"private"}}`}),
		agenttask.Bind(&staticTool{name: toolBridgeCalendar, output: `{"ok":true,"events":[{"title":"Review","notes":"private"}]}`}),
	}})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	done, err := tasks.Wait(ctx, task.ID)
	if err != nil || done.Result != "12345 steps" {
		t.Fatalf("done=%+v err=%v", done, err)
	}
	pending := q.ListPending()
	if len(pending) != 1 || pending[0].Version != 2 {
		t.Fatalf("pending=%v", pending)
	}
	voice, ok := agenttask.DecodeFinished(pending[0].Event)
	if !ok || voice.Result == "" || strings.Contains(voice.Result, "12345") {
		t.Fatalf("voice=%+v", voice)
	}
	if err := tasks.SetDeliveryQueue(q); err != nil {
		t.Fatal(err)
	}
	if err := s.conversation.persistence.flush(ctx); err != nil {
		t.Fatal(err)
	}
	store := newTestConversationStore(t, path, nil)
	if len(store.messages) != 2 || store.messages[0].Card == nil || store.messages[0].Kind != "task" || store.messages[0].Status != "completed" || store.messages[1].Card == nil {
		t.Fatalf("rows=%+v", store.messages)
	}
	row := store.messages[1]
	if row.Type != "card" || row.Kind != "calendar_events" || row.TaskID != task.ID || !strings.Contains(string(row.Data), "Review") || strings.Contains(string(row.Data), "private") {
		t.Errorf("card=%+v", row.Card)
	}
	if err := store.reset(); err != nil {
		t.Fatal(err)
	}
	restored := &Server{}
	restored.conversationOnce.Do(func() { restored.conversation = store })
	tasks.SetCardSink(restored.PublishCards)
	if err := tasks.SetDeliveryQueue(q); err != nil {
		t.Fatal(err)
	}
	if len(store.messages) != 0 || len(newTestConversationStore(t, path, nil).messages) != 0 {
		t.Fatal("card restored after clear")
	}
}

func TestResultCardDefaults(t *testing.T) {
	c := &resultCards{locale: "en-US"}
	ctx := context.WithValue(t.Context(), resultCardsKey{}, c)
	captureCard(ctx, "old", toolBridgeCalendar, `{"action":"query"}`, `{"ok":true,"events":[{"title":"old"}]}`)
	captureCard(ctx, "new", toolBridgeCalendar, `{"action":"query"}`, `{"ok":true,"events":[{"title":"new"}]}`)
	captureCard(ctx, "bad", toolBridgeCalendar, `{"action":"query"}`, `{"ok":false}`)
	cards := c.build("task", "Saved")
	if len(cards) != 1 || !strings.Contains(string(cards[0].Data), "new") {
		t.Fatalf("expected latest successful query: %+v", cards)
	}
	captureCard(ctx, "done", toolFinish, `{"outcome":"done","present":[]}`, "Saved")
	if got := c.build("task", "Saved"); len(got) != 0 {
		t.Fatalf("explicit empty selection produced %d cards", len(got))
	}
}

func TestTaskCardLifecycle(t *testing.T) {
	s := &Server{}
	store := s.rawConversation()
	updates := make(chan conversationUpdate, 10)
	store.subscribers[updates] = struct{}{}
	runner := &scriptedTaskRunner{runs: make(chan scriptedRun, 1)}
	tasks := agenttask.NewManager(runner)
	defer tasks.Close()
	tasks.SetCardSink(s.PublishCards)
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
	for _, want := range []struct{ status, content string }{{"queued", "Find a cafe"}, {"running", "Find a cafe"}, {"running", "Checking hours"}, {"completed", "Open until six"}} {
		select {
		case update := <-updates:
			row := update.Message
			if row.Card == nil || row.TaskID != task.ID || row.Status != want.status || !strings.Contains(row.Content, want.content) {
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
