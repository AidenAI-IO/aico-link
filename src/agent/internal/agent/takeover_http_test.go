package agent

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"aico-agent/internal/agenttask"
	"aico-agent/internal/eventqueue"
)

type takeoverHTTPRunner struct {
	declared agenttask.Takeover
	goals    chan string
}

// The first run hands over; every continuation finishes.
func (r takeoverHTTPRunner) Run(ctx context.Context, task agenttask.Task, goal string) (string, error) {
	r.goals <- goal
	if goal == "clean up" {
		agenttask.TakeoverRecorderFromContext(ctx)(r.declared)
		return "Found two folders.", nil
	}
	return "Done.", nil
}

func TestTakeoverAnswersOverHTTP(t *testing.T) {
	choice := agenttask.Takeover{Type: agenttask.TakeoverChoice, Reason: "ambiguous_situation", Instruction: "Which folder?",
		Options: []agenttask.TakeoverOption{{ID: "1", Label: "Photos"}, {ID: "2", Label: "Videos"}}}
	approval := agenttask.Takeover{Type: agenttask.TakeoverApproval, Reason: "sensitive_operation", Instruction: "Delete it?"}
	action := agenttask.Takeover{Type: agenttask.TakeoverUserAction, Reason: "authentication", Instruction: "Sign in."}
	for name, tc := range map[string]struct {
		declared agenttask.Takeover
		option   string
		status   int
		// continues is what the follow-up goal must say; empty starts no work.
		continues string
	}{
		"choice":         {choice, "2", http.StatusOK, "The user chose: Videos"},
		"approve":        {approval, "approve", http.StatusOK, "The user approved"},
		"decline":        {approval, "reject", http.StatusOK, ""},
		"unknown option": {choice, "3", http.StatusBadRequest, ""},
		"no done button": {action, "approve", http.StatusBadRequest, ""},
	} {
		t.Run(name, func(t *testing.T) {
			q, err := eventqueue.Open("")
			if err != nil {
				t.Fatal(err)
			}
			runner := takeoverHTTPRunner{declared: tc.declared, goals: make(chan string, 8)}
			tasks := agenttask.NewManager(runner)
			t.Cleanup(tasks.Close)
			if err := tasks.SetDeliveryQueue(q); err != nil {
				t.Fatal(err)
			}
			server := &Server{}
			server.SetAgentTasks(tasks)
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			first, err := tasks.Create("clean up")
			if err != nil {
				t.Fatal(err)
			}
			if _, err := tasks.Wait(ctx, first.ID); err != nil {
				t.Fatal(err)
			}
			<-runner.goals

			listed := httptest.NewRecorder()
			server.handleAgentTasks(listed, httptest.NewRequest(http.MethodGet, "/api/agent-tasks", nil))
			var list agentTaskListResponse
			if err := json.Unmarshal(listed.Body.Bytes(), &list); err != nil || len(list.Takeovers) != 1 {
				t.Fatalf("list = %s, err = %v", listed.Body, err)
			}
			if options := list.Takeovers[0].Takeover.Options; (len(options) == 0) != (tc.declared.Type == agenttask.TakeoverUserAction) {
				t.Fatalf("options = %+v", options)
			}

			// A decline from the task list can arrive before the explanation.
			early := tc.option == agenttask.TakeoverReject
			row := func(status string) *MessageTakeover {
				t.Helper()
				for {
					w := httptest.NewRecorder()
					server.handleConversation(w, httptest.NewRequest(http.MethodGet, "/api/conversation", nil))
					var page conversationPage
					if err := json.Unmarshal(w.Body.Bytes(), &page); err != nil {
						t.Fatal(err)
					}
					index := 1
					if early {
						index = 0
					}
					if len(page.Messages) == index+1 && page.Messages[index].Type == messageTypeTakeover && page.Messages[index].Status == status {
						return page.Messages[index].Takeover
					}
					if ctx.Err() != nil {
						t.Fatalf("conversation = %s, want a reply, then one %s row", w.Body, status)
					}
					time.Sleep(5 * time.Millisecond)
				}
			}
			// The card follows the reply that tells the result, even when the
			// voice model received the result before it spoke.
			if err := q.Ack(agenttask.FinishedEventID(first.ID)); err != nil {
				t.Fatal(err)
			}
			if !early {
				time.Sleep(20 * time.Millisecond)
				server.rawConversation().appendMessage(Message{Type: "assistant", Content: "Found two folders."})
				row(takeoverWaiting)
			}

			// A double tap, or two clients, must start the work once.
			post := func() *httptest.ResponseRecorder {
				w := httptest.NewRecorder()
				server.handleAgentTasks(w, httptest.NewRequest(http.MethodPost, "/api/agent-tasks/"+first.ID+"/takeover",
					strings.NewReader(`{"option_id":"`+tc.option+`"}`)))
				return w
			}
			var replies [2]*httptest.ResponseRecorder
			var wg sync.WaitGroup
			for i := range replies {
				wg.Go(func() { replies[i] = post() })
			}
			wg.Wait()
			if replies[0].Code != tc.status {
				replies[0], replies[1] = replies[1], replies[0]
			}
			second := http.StatusConflict
			if tc.status != http.StatusOK {
				second = tc.status
			}
			if replies[0].Code != tc.status || replies[1].Code != second {
				t.Fatalf("statuses = %d, %d; want %d, %d", replies[0].Code, replies[1].Code, tc.status, second)
			}
			if tc.status != http.StatusOK {
				if len(tasks.Takeovers()) != 1 {
					t.Fatal("a rejected answer settled the takeover")
				}
				// The user can still dismiss it with the stop button.
				w := httptest.NewRecorder()
				server.handleChatCancel(w, httptest.NewRequest(http.MethodPost, "/api/chat/cancel", strings.NewReader(`{"request_id":"`+first.ID+`"}`)))
				if w.Code != http.StatusOK {
					t.Fatalf("stop = %d %s", w.Code, w.Body)
				}
				row(takeoverClosed)
				return
			}
			if len(tasks.Takeovers()) != 0 {
				t.Fatal("takeover still pending")
			}
			if settled := row(takeoverAnswered); settled.Answer != tc.option {
				t.Fatalf("row = %+v", settled)
			}
			// The foreground learns the answer once.
			note, settle := TakeoverAnswerNote(tasks)
			if !strings.Contains(note, tc.declared.Instruction) {
				t.Fatalf("note = %q", note)
			}
			settle()
			if note, _ := TakeoverAnswerNote(tasks); note != "" {
				t.Fatalf("note repeated: %q", note)
			}
			var reply takeoverResponse
			if err := json.Unmarshal(replies[0].Body.Bytes(), &reply); err != nil {
				t.Fatal(err)
			}
			if tc.continues == "" {
				if reply.Task != nil || len(tasks.Active()) != 0 || len(runner.goals) != 0 {
					t.Fatalf("declining started work: %+v", reply.Task)
				}
				return
			}
			if reply.Task == nil {
				t.Fatal("no follow-up task")
			}
			if _, err := tasks.Wait(ctx, reply.Task.ID); err != nil {
				t.Fatal(err)
			}
			if goal := <-runner.goals; reply.Task.Prompt != "clean up" || !strings.Contains(goal, tc.continues) {
				t.Fatalf("goal = %q", goal)
			}
			if len(runner.goals) != 0 {
				t.Fatal("the work ran twice")
			}
		})
	}
}

func TestTakeoverAnswerAfterHistoryReset(t *testing.T) {
	store := newConversationStore("", nil)
	before := store.sessionID
	if err := store.reset(); err != nil {
		t.Fatal(err)
	}
	store.answerTakeover(before, agenttask.Task{ID: "old", Takeover: &agenttask.Takeover{}}, "1")
	if len(store.messages) != 0 {
		t.Fatal("late answer restored cleared history")
	}
}
