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
	create := agent.DelegationAction{Action: "create", Kind: "background", Task: "The user approved."}
	for name, tc := range map[string]struct {
		plan    func(id string) agent.DelegationAction
		tapped  bool // A button answered while the router was deciding.
		err     error
		waiting int
		active  int
	}{
		"continue":                     {plan: func(id string) agent.DelegationAction { a := create; a.Continues = id; return a }, active: 1},
		"native cancel after delivery": {},
		"native cancel after answer":   {tapped: true},
		"drop":                         {plan: func(id string) agent.DelegationAction { return agent.DelegationAction{Action: "cancel", TaskID: id} }},
		"unrelated":                    {plan: func(string) agent.DelegationAction { return create }, waiting: 1, active: 1},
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
			first, err := tasks.CreateKind(agenttask.KindBackground, "clean up")
			if err != nil {
				t.Fatal(err)
			}
			if _, err := tasks.Wait(t.Context(), first.ID); err != nil {
				t.Fatal(err)
			}
			executor := realtimeVoiceToolExecutor{tasks: tasks}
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
			if tc.tapped {
				if _, err := tasks.ResolveTakeover(first.ID, agenttask.TakeoverReject, nil); err != nil {
					t.Fatal(err)
				}
			}
			d := newRealtimeDelegations(&delegationTestSession{}, executor)
			event := realtimevoice.Event{Kind: realtimevoice.EventDelegationCreated, Delegation: &realtimevoice.Delegation{ID: "d", Objective: "go on"}}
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
				_, err = d.dispatch(t.Context(), event, delegationResult{
					actions:    []agent.DelegationAction{tc.plan(first.ID)},
					candidates: []agent.DelegationCandidate{{ID: first.ID, Status: agent.DelegationWaiting}},
				})
			}
			if !errors.Is(err, tc.err) || len(tasks.Takeovers()) != tc.waiting || len(tasks.Active()) != tc.active {
				t.Fatalf("err = %v, waiting = %d, active = %d", err, len(tasks.Takeovers()), len(tasks.Active()))
			}
			checkWaiting(tc.waiting != 0)
			// The router cannot put an approval in the user's mouth.
			if name == "continue" {
				next := tasks.Active()[0]
				if next.Prompt != "clean up" || next.Resume == nil || next.Resume.TaskID != first.ID ||
					strings.Contains(next.Resume.Answer, "approved") || !strings.Contains(next.Resume.Answer, `"go on"`) {
					t.Fatalf("task = %+v, resume = %+v", next, next.Resume)
				}
			}
		})
	}
}
