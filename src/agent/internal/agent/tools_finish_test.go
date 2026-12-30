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

func TestPhoneUnlockRequiresCurrentUSBPhone(t *testing.T) {
	connected, known := true, true
	pb := &PhoneBridge{platform: "ios", hidConnectionState: func() (bool, bool) { return connected, known }}
	pb.refreshHIDConnectionNow()
	pb.updateHIDConnectionPhoneLocked("phone")
	if pb.phoneUnlockBlocker("android") == "" {
		t.Fatal("accepted platform mismatch")
	}
	known = false
	if pb.phoneUnlockBlocker("ios") == "" {
		t.Fatal("accepted cached connection on unknown USB state")
	}
	connected, known = false, true
	if pb.phoneUnlockBlocker("ios") == "" {
		t.Fatal("accepted disconnected phone")
	}
	connected = true
	if pb.phoneUnlockBlocker("ios") == "" {
		t.Fatal("reused phone identity for a new USB host")
	}
}

func TestPhoneUnlockWorkerHandoff(t *testing.T) {
	for _, device := range []string{"iOS", "Android"} {
		t.Run(device, func(t *testing.T) {
			cfg := withTestConfigDir(t, Config{Model: ModelConfig{Provider: "fake"}, Device: DeviceConfig{DeviceType: device, AllowUnlockRequests: true}})
			model := &scriptedModel{responses: []*llms.ContentResponse{toolCallResponse("call-1", toolRequestPhoneUnlock, `{}`), contentResponse("unexpected continuation")}}
			rt := NewRuntimeWithDeps(cfg, &testModelResolver{model: model}, NewMemoryManager(""), &ToolSet{tools: map[string]langtools.Tool{}}, NewSkillIndex())
			t.Cleanup(func() { _ = rt.Close() })
			rt.phoneBridge = NewPhoneBridge(nil)
			pb := rt.PhoneBridge()
			pb.mu.Lock()
			pb.hidConnectionState = func() (bool, bool) { return true, true }
			pb.applyHIDConnectionStateLocked(true, true)
			pb.platform = cfg.DevicePlatformOrDefault()
			pb.updateHIDConnectionPhoneLocked("phone")
			pb.mu.Unlock()
			tasks := rt.TaskManager()
			q, err := eventqueue.Open("")
			if err != nil {
				t.Fatal(err)
			}
			if err := tasks.SetDeliveryQueue(q); err != nil {
				t.Fatal(err)
			}
			task, err := tasks.Submit(agenttask.Request{Kind: agenttask.KindGUI, SystemPrompt: "Work.", Prompt: "Check the phone"})
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			task, err = tasks.Wait(ctx, task.ID)
			if err != nil || task.Takeover == nil || task.Takeover.Type != agenttask.TakeoverUserAction || task.Takeover.Reason != "authentication" || len(model.messages) != 1 {
				t.Fatalf("task=%+v err=%v", task, err)
			}
		})
	}
}
