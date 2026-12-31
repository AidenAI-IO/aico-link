package main

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"

	"aico-agent/internal/agent"
	"aico-agent/internal/agent/realtimevoice"
	"aico-agent/internal/agenttask"
	"aico-agent/internal/eventqueue"
)

// Answering by voice ends the wait exactly like a button does; other
// requests leave it alone.
func TestDelegationSettlesWaitingTakeover(t *testing.T) {
	step := &agenttask.DeviceStep{Command: "device-cli back"}
	create := agent.DelegationAction{Action: "create", Kind: "gui", Task: "The user approved.", Step: step}
	for name, tc := range map[string]struct {
		plan     func(id string) agent.DelegationAction
		tapped   bool // A button answered while the router was deciding.
		err      error
		waiting  int
		active   int
		wantStep bool
	}{
		"continue":                     {plan: func(id string) agent.DelegationAction { a := create; a.Continues = id; return a }, active: 1},
		"native cancel after delivery": {},
		"native cancel after answer":   {tapped: true},
		"targeted replacement":         {},
		"independent transcript":       {},
		"drop":                         {plan: func(id string) agent.DelegationAction { return agent.DelegationAction{Action: "cancel", TaskID: id} }},
		"unrelated":                    {plan: func(string) agent.DelegationAction { return create }, waiting: 1, active: 1, wantStep: true},
		"update": {plan: func(id string) agent.DelegationAction {
			return agent.DelegationAction{Action: "update", TaskID: id, Task: "carry on"}
		}, err: errInvalidDelegationPlan, waiting: 1},
		"unknown":        {plan: func(string) agent.DelegationAction { a := create; a.Continues = "other"; return a }, err: errInvalidDelegationPlan, waiting: 1},
		"already tapped": {plan: func(id string) agent.DelegationAction { a := create; a.Continues = id; return a }, tapped: true, err: agenttask.ErrTakeoverSettled},
	} {
		t.Run(name, func(t *testing.T) {
			q, err := eventqueue.Open("")
			if err != nil {
				t.Fatal(err)
			}
			tasks := agenttask.NewManager(userAgentRunnerFunc(func(ctx context.Context, prompt string) (string, error) {
				if prompt != "clean up" {
					<-ctx.Done()
					return "", ctx.Err()
				}
				agenttask.TakeoverRecorderFromContext(ctx)(agenttask.Takeover{Type: agenttask.TakeoverApproval, Reason: "sensitive_operation", Instruction: "Delete it?"})
				return "Ready to delete.", nil
			}))
			defer tasks.Close()
			if err := tasks.SetDeliveryQueue(q); err != nil {
				t.Fatal(err)
			}
			first, err := tasks.CreateKind(agenttask.KindGUI, "clean up")
			if err != nil {
				t.Fatal(err)
			}
			if _, err := tasks.Wait(t.Context(), first.ID); err != nil {
				t.Fatal(err)
			}
			cfg := agent.DefaultConfig()
			cfg.ConfigDir = t.TempDir()
			tools := agent.NewBuiltinToolSetFromConfig(cfg, agent.ProxyConfig{})
			tools.RegisterEnterTextTool(delegationTestModel{}, cfg.DeviceTypeOrDefault)
			rt := agent.NewRuntimeWithDeps(cfg, nil, nil, tools, agent.NewSkillIndex())
			defer rt.Close()
			if _, ok := rt.MatchVoiceTranscript("返回"); !ok {
				t.Fatal("expected local transcript rule to match when idle")
			}
			executor := realtimeVoiceToolExecutor{tasks: tasks, runtime: rt}
			checkWaiting := func(want bool) {
				t.Helper()
				task, ok := tasks.Query(first.ID)
				if !ok || task.Takeover == nil {
					t.Fatal("missing historical takeover")
				}
				query := executor.call(t.Context(), realtimeQueryTaskTool, `{"task_id":"`+first.ID+`"}`)
				line := formatRealtimeTaskLine(tasks, task)
				if strings.Contains(query, `"waiting_for_user":"Delete it?"`) != want || strings.Contains(line, `waiting_for_user="Delete it?"`) != want {
					t.Fatalf("want waiting=%t: query=%s line=%s", want, query, line)
				}
			}
			checkWaiting(true)
			d := newRealtimeDelegations(&delegationTestSession{}, executor)
			// Takeover replies (including commands like "返回" that could answer
			// "Go back or delete?") must never match a local transcript shortcut,
			// so they always reach the helper to continue or settle the takeover.
			for _, reply := range []string{"返回", "继续", "好的", "我弄好了", "取消", "算了"} {
				d.startTranscriptStep(t.Context(), realtimevoice.Event{
					Kind: realtimevoice.EventTranscriptFinal, Final: true, Role: "user", TextSource: "audio", ItemID: "u-" + reply, Text: reply,
				})
			}
			if len(tasks.Active()) != 0 {
				t.Fatalf("takeover reply triggered local transcript shortcut: %+v", tasks.Active())
			}
			if name == "independent transcript" {
				d.startTranscriptStep(t.Context(), realtimevoice.Event{
					Kind: realtimevoice.EventTranscriptFinal, Final: true, Role: "user", TextSource: "audio", ItemID: "launch", Text: "打开支付宝。",
				})
				active := tasks.Active()
				if len(active) != 1 || active[0].Cause.ItemID != "launch" || !strings.Contains(active[0].Prompt, "打开支付宝") {
					t.Fatalf("waiting for a deletion decision blocked a separate launch: %+v", active)
				}
				if d.matchTranscriptStep(realtimevoice.Event{Kind: realtimevoice.EventDelegationCreated,
					Delegation: &realtimevoice.Delegation{ID: "echo", Objective: "Open Alipay"}}) == "" || d.boundTaskID("echo") != active[0].ID {
					t.Fatal("the provider echo did not reuse the independent task")
				}
				checkWaiting(true)
				return
			}
			if tc.tapped {
				if _, err := tasks.ResolveTakeover(first.ID, agenttask.TakeoverReject, nil); err != nil {
					t.Fatal(err)
				}
			}
			event := realtimevoice.Event{Kind: realtimevoice.EventDelegationCreated, Delegation: &realtimevoice.Delegation{ID: "d", Objective: "go on"}}
			var dispatched agenttask.Task
			if tc.plan == nil {
				task, _ := tasks.Query(first.ID)
				d.byTask[first.ID] = "d"
				d.seen["d"] = true
				if _, err := d.report(t.Context(), task, "en"); err != nil {
					t.Fatal(err)
				}
				if err := tasks.AckDelivery(q, agenttask.FinishedEventID(first.ID)); err != nil {
					t.Fatal(err)
				}
				if name == "targeted replacement" {
					// Another GUI goal started while the first one waited for an
					// answer. Restarting the first must not change the second.
					other, err := tasks.Create("other goal")
					if err != nil {
						t.Fatal(err)
					}
					d.byTask[other.ID] = "other"
					event.Delegation = &realtimevoice.Delegation{ID: "retry", TargetID: "d", Objective: "restart cleanup"}
					result := &delegationResult{candidates: d.candidates(event), actions: []agent.DelegationAction{
						{Action: "cancel", TaskID: first.ID},
						{Action: "create", Kind: "gui", Task: "restart cleanup"},
					}}
					next, err := d.dispatch(t.Context(), event, result)
					if err != nil {
						t.Fatal(err)
					}
					if err := d.bind(t.Context(), event, result.actions, next); err != nil {
						t.Fatal(err)
					}
					current, _ := tasks.Query(other.ID)
					if next.ID == other.ID || current.Prompt != other.Prompt || d.byTask[other.ID] != "other" ||
						d.byTask[next.ID] != "retry" || d.boundTaskID("d") != "" {
						t.Fatalf("replacement changed unrelated work: %+v, bindings=%v", current, d.byTask)
					}
					checkWaiting(false)
					return
				}
				event.Kind = realtimevoice.EventDelegationCancel
				event.Delegation.Objective = ""
				var wg sync.WaitGroup
				d.enqueue(t.Context(), &wg, event)
				if tc.tapped {
					if len(d.pending) != 0 {
						t.Fatal("routed a cancel with nothing left to stop")
					}
					return
				}
				if len(d.pending) == 0 {
					t.Fatal("cancel ignored")
				}
				result := <-d.results
				wg.Wait()
				// Supply the router decision, retaining the actual candidate snapshot.
				result.err = nil
				result.actions = []agent.DelegationAction{{Action: "cancel", TaskID: first.ID}}
				_, _, err = d.apply(&wg, result)
				wg.Wait()
			} else {
				dispatched, err = d.dispatch(t.Context(), event, &delegationResult{
					actions:    []agent.DelegationAction{tc.plan(first.ID)},
					candidates: []agent.DelegationCandidate{{ID: first.ID, Status: agent.DelegationWaiting, Kind: agenttask.KindGUI}},
				})
			}
			if !errors.Is(err, tc.err) || len(tasks.Takeovers()) != tc.waiting || len(tasks.Active()) != tc.active {
				t.Fatalf("err = %v, waiting = %d, active = %d", err, len(tasks.Takeovers()), len(tasks.Active()))
			}
			checkWaiting(tc.waiting != 0)
			if tc.active == 1 {
				if (dispatched.FirstStep != nil) != tc.wantStep {
					t.Fatalf("firstStep = %+v, wantStep=%t", dispatched.FirstStep, tc.wantStep)
				}
				next := tasks.Active()[0]
				// The router cannot put an approval in the user's mouth.
				if name == "continue" {
					if next.Prompt != "clean up" || next.Resume == nil || next.Resume.TaskID != first.ID ||
						strings.Contains(next.Resume.Answer, "approved") || !strings.Contains(next.Resume.Answer, `"go on"`) {
						t.Fatalf("task = %+v, resume = %+v", next, next.Resume)
					}
				}
			}
		})
	}
}

func TestTranscriptShortcutDefersToWaitingChoiceOptionLabel(t *testing.T) {
	q, err := eventqueue.Open("")
	if err != nil {
		t.Fatal(err)
	}
	tasks := agenttask.NewManager(userAgentRunnerFunc(func(ctx context.Context, prompt string) (string, error) {
		if prompt != "browse" {
			<-ctx.Done()
			return "", ctx.Err()
		}
		agenttask.TakeoverRecorderFromContext(ctx)(agenttask.Takeover{
			Type:        agenttask.TakeoverChoice,
			Reason:      "ambiguous_situation",
			Instruction: "还要继续吗？",
			Options:     []agenttask.TakeoverOption{{ID: "next", Label: "下一页"}, {ID: "stop", Label: "停止"}},
		})
		return "Waiting for user choice.", nil
	}))
	defer tasks.Close()
	if err := tasks.SetDeliveryQueue(q); err != nil {
		t.Fatal(err)
	}
	first, err := tasks.CreateKind(agenttask.KindGUI, "browse")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tasks.Wait(t.Context(), first.ID); err != nil {
		t.Fatal(err)
	}
	cfg := agent.DefaultConfig()
	cfg.ConfigDir = t.TempDir()
	tools := agent.NewBuiltinToolSetFromConfig(cfg, agent.ProxyConfig{})
	tools.RegisterEnterTextTool(delegationTestModel{}, cfg.DeviceTypeOrDefault)
	rt := agent.NewRuntimeWithDeps(cfg, nil, nil, tools, agent.NewSkillIndex())
	defer rt.Close()
	d := newRealtimeDelegations(&delegationTestSession{}, realtimeVoiceToolExecutor{tasks: tasks, runtime: rt})
	d.startTranscriptStep(t.Context(), realtimevoice.Event{
		Kind: realtimevoice.EventTranscriptFinal, Final: true, Role: "user", TextSource: "audio", ItemID: "u-next", Text: "下一页",
	})
	if len(tasks.Active()) != 0 || len(tasks.Takeovers()) != 1 {
		t.Fatalf("choice option label triggered local swipe instead of deferring: active=%+v takeovers=%d", tasks.Active(), len(tasks.Takeovers()))
	}
}
