package main

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"aico-agent/internal/agent"
	"aico-agent/internal/agent/realtimevoice"
	"aico-agent/internal/agenttask"
)

const testPhotoPath = "/share/photo.jpg"

func sendTestPhoto(t *testing.T, s *busyTestSession, bridge *realtimeChatBridge, done <-chan error) <-chan agent.RealtimeChatEvent {
	t.Helper()
	events, err := bridge.Handle(t.Context(), agent.RealtimeChatRequest{RequestID: "photo", Message: "what is this?", Attachments: []agent.InputAttachment{
		{Kind: agent.AttachmentKindImage, Name: "photo.jpg", MIMEType: "image/jpeg", Path: testPhotoPath, Data: []byte("jpeg")},
	}})
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-s.created:
	case err := <-done:
		t.Fatalf("session exited: %v", err)
	case <-time.After(2 * time.Second):
		t.Fatal("no response requested")
	}
	return events
}

func TestRealtimeImageGoesToAVoiceModelThatAcceptsImages(t *testing.T) {
	setup := busySessionSetup{model: "gemini-3.8-live", capabilities: realtimevoice.Capabilities{EmitsSpeechEvents: true}}
	s, bridge, done := setup.start(t, 5*time.Second)
	chat := sendTestPhoto(t, s, bridge, done)
	images := s.sentImages()
	if len(images) != 1 || string(images[0].Data) != "jpeg" || images[0].MIMEType != "image/jpeg" {
		t.Fatalf("images = %+v", images)
	}
	if text := s.lastText(); !strings.Contains(text, testPhotoPath) || strings.Contains(text, "cannot see") {
		t.Fatalf("text = %q", text)
	}
	s.events <- realtimevoice.Event{Kind: realtimevoice.EventResponseDone, Status: "completed"}
	requireBusyEvent(t, chat, agent.RealtimeChatEventDone)
}

// A model without image input is told to delegate. The Worker gets the path even
// though neither the voice model nor the helper repeated it.
func TestRealtimeImageGoesToAWorkerWhenTheVoiceModelCannotSee(t *testing.T) {
	tasks := agenttask.NewManager(staticTaskRunner{})
	tasks.Suspend()
	t.Cleanup(tasks.Close)
	busyTestTasks = tasks
	t.Cleanup(func() { busyTestTasks = nil })
	router := &delegationTestModel{answer: func(input string) string {
		var state struct {
			Request realtimevoice.Delegation `json:"request"`
		}
		if err := json.Unmarshal([]byte(input), &state); err != nil {
			t.Error(err)
		}
		// A follow-up still offers the photo to the helper.
		if len(state.Request.Attachments) != 1 || state.Request.Attachments[0].Path != testPhotoPath {
			t.Errorf("helper input = %s", input)
		}
		return `{"actions":[{"action":"create","kind":"background","task":"` + state.Request.Objective + `"}]}`
	}}
	s, bridge, done := startBusyTestSessionWithRouter(t, 5*time.Second, false, nil, 0,
		realtimevoice.Capabilities{ExplicitToolContinuation: true}, router)
	delegate := func(response, objective string) {
		t.Helper()
		s.events <- realtimevoice.Event{Kind: realtimevoice.EventResponseStarted, ResponseID: response}
		s.events <- realtimevoice.Event{Kind: realtimevoice.EventToolCall, ResponseID: response, CallID: "call-" + response,
			Name: "delegate", Arguments: `{"objective":"` + objective + `"}`}
		s.events <- realtimevoice.Event{Kind: realtimevoice.EventResponseDone, ResponseID: response}
		for _, wait := range []chan struct{}{s.toolResults, s.created} {
			select {
			case <-wait:
			case <-time.After(2 * time.Second):
				t.Fatal("delegation was not accepted")
			}
		}
		s.events <- realtimevoice.Event{Kind: realtimevoice.EventResponseStarted, ResponseID: response + "-reply"}
		s.events <- realtimevoice.Event{Kind: realtimevoice.EventResponseDone, ResponseID: response + "-reply"}
	}

	chat := sendTestPhoto(t, s, bridge, done)
	if len(s.sentImages()) != 0 {
		t.Fatal("sent an image to a model that cannot see it")
	}
	if text := s.lastText(); !strings.Contains(text, testPhotoPath) || !strings.Contains(text, "delegate") {
		t.Fatalf("text = %q", text)
	}
	delegate("first", "describe it")
	requireBusyEvent(t, chat, agent.RealtimeChatEventDone)

	chat = busyTestRequest(t, s, bridge, done, "follow-up")
	delegate("second", "check the weather")
	requireBusyEvent(t, chat, agent.RealtimeChatEventDone)

	prompts := map[string]bool{}
	for _, task := range tasks.Outstanding() {
		prompts[task.Prompt] = true
	}
	if len(prompts) != 2 || !prompts["describe it\n\nFiles the user sent with this request:\n- "+testPhotoPath] || !prompts["check the weather"] {
		t.Fatalf("tasks = %v", prompts)
	}
}

// A request keeps its own files while it waits behind an earlier decision, even
// when a newer message brings others.
func TestRealtimeDelegationKeepsItsAttachmentsWhileQueued(t *testing.T) {
	file := func(path string) []realtimevoice.DelegationAttachment {
		return []realtimevoice.DelegationAttachment{{Path: path}}
	}
	d := newRealtimeDelegations(nil, realtimeVoiceToolExecutor{})
	waiting := realtimevoice.Event{Kind: realtimevoice.EventDelegationCreated, Delegation: &realtimevoice.Delegation{ID: "earlier"}}
	d.pending = []pendingDelegation{{waiting, t.Context()}} // Its decision is still running.
	d.attachments, d.attachmentTurn = file("/share/report.csv"), "first"
	queued := &realtimevoice.Delegation{ID: "queued", TurnID: "first", Objective: "summarize"}
	d.enqueue(t.Context(), nil, realtimevoice.Event{Kind: realtimevoice.EventDelegationCreated, Delegation: queued})
	d.attachments, d.attachmentTurn = file("/share/new.jpg"), "second"
	followUp := &realtimevoice.Delegation{ID: "follow-up", TurnID: "third", Objective: "describe it"}
	d.enqueue(t.Context(), nil, realtimevoice.Event{Kind: realtimevoice.EventDelegationCreated, Delegation: followUp})

	if !queued.AttachmentsInTurn || len(queued.Attachments) != 1 || queued.Attachments[0].Path != "/share/report.csv" {
		t.Fatalf("queued request = %+v", queued)
	}
	if followUp.AttachmentsInTurn || len(followUp.Attachments) != 1 || followUp.Attachments[0].Path != "/share/new.jpg" {
		t.Fatalf("follow-up = %+v", followUp)
	}
	// A longer name in the goal must not hide the attached file.
	goal := withAttachmentPaths("compare with /share/report.csv.old", queued.Attachments)
	if !strings.HasSuffix(goal, "\n- /share/report.csv") {
		t.Fatalf("goal = %q", goal)
	}
}
