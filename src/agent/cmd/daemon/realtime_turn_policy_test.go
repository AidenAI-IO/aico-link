package main

import (
	"context"
	"strings"
	"testing"

	"aico-agent/internal/agent"
	"aico-agent/internal/agenttask"
)

func TestRealtimeUserTranscriptIsEmpty(t *testing.T) {
	t.Parallel()
	cases := []struct {
		text string
		want bool
	}{
		{"", true},
		{"   ", true},
		{"\n\t", true},
		{"退下", false},
		{"hello", false},
	}
	for _, tc := range cases {
		if got := realtimeUserTranscriptIsEmpty(tc.text); got != tc.want {
			t.Fatalf("realtimeUserTranscriptIsEmpty(%q) = %t, want %t", tc.text, got, tc.want)
		}
	}
}

func TestRealtimeConversationExitIntent(t *testing.T) {
	t.Parallel()
	cases := []struct {
		text string
		want bool
	}{
		{"退下", true},
		{"退下。", true},
		{"退一下吧", true},
		{" 退下吧！ ", true},
		{"再见", true},
		{"goodbye", true},
		{"Good Bye!", true},
		{"stop listening", true},
		{"go idle", true},
		{"您好", false},
		{"退下之后帮我开门", false},
		{"我想睡觉了但先别退下", false},
		{"不用了", false},
		{"没有了", false},
		{"没事了", false},
		{"先这样", false},
		{"sleep", false},
		{"", false},
		{"谁抢？", false},
		{"はいはい", false},
	}
	for _, tc := range cases {
		if got := realtimeConversationExitIntent(tc.text); got != tc.want {
			t.Fatalf("realtimeConversationExitIntent(%q) = %t, want %t", tc.text, got, tc.want)
		}
	}
}

func TestRealtimeShouldSuppressUnverifiedOutcome(t *testing.T) {
	t.Parallel()
	queued := []agenttask.Task{{ID: "wechat", Status: agenttask.StatusQueued}}
	running := []agenttask.Task{{ID: "wechat", Status: agenttask.StatusRunning}}
	completed := []agenttask.Task{{ID: "wechat", Status: agenttask.StatusCompleted}}
	cancelled := []agenttask.Task{{ID: "wechat", Status: agenttask.StatusCancelled}}
	failed := []agenttask.Task{{ID: "wechat", Status: agenttask.StatusFailed}}

	for _, tasks := range [][]agenttask.Task{queued, running} {
		if !realtimeShouldSuppressUnverifiedOutcome(tasks) {
			t.Fatalf("touched unfinished must suppress: tasks=%+v", tasks)
		}
	}
	for _, tasks := range [][]agenttask.Task{nil, completed, cancelled, failed} {
		if realtimeShouldSuppressUnverifiedOutcome(tasks) {
			t.Fatalf("touched terminal/empty must not suppress: tasks=%+v", tasks)
		}
	}
	alipayQueued := []agenttask.Task{{ID: "alipay", Status: agenttask.StatusQueued}}
	if !realtimeShouldSuppressUnverifiedOutcome(alipayQueued) {
		t.Fatal("touched alipay unfinished must suppress")
	}
	if realtimeShouldSuppressUnverifiedOutcome(nil) {
		t.Fatal("no touched tasks must not suppress")
	}
}

func TestRealtimeMutateTaskIDAndResolve(t *testing.T) {
	t.Parallel()
	id, ok := realtimeMutateTaskID(realtimeCreateTaskTool, `{}`, `{"id":"t-create","status":"queued"}`, false)
	if !ok || id != "t-create" {
		t.Fatalf("create id = %q ok=%t", id, ok)
	}
	id, ok = realtimeMutateTaskID(realtimeCancelTaskTool, `{"task_id":"t-cancel"}`, `{"status":"cancelled"}`, false)
	if !ok || id != "t-cancel" {
		t.Fatalf("cancel id = %q ok=%t", id, ok)
	}
	if _, ok := realtimeMutateTaskID(realtimeCreateTaskTool, `{}`, `{"id":"t"}`, true); ok {
		t.Fatal("error create must not count as touch")
	}
	if _, ok := realtimeMutateTaskID(realtimeQueryTaskTool, `{"task_id":"t"}`, `{}`, false); ok {
		t.Fatal("query must not count as mutate touch")
	}

	store := map[string]agenttask.Task{
		"wechat": {ID: "wechat", Status: agenttask.StatusRunning},
		"alipay": {ID: "alipay", Status: agenttask.StatusQueued},
	}
	query := func(id string) (agenttask.Task, bool) {
		task, ok := store[id]
		return task, ok
	}
	touched := realtimeResolveTouchedTasks([]string{"alipay", "missing", "alipay"}, query)
	if len(touched) != 1 || touched[0].ID != "alipay" || touched[0].Status != agenttask.StatusQueued {
		t.Fatalf("resolve = %+v", touched)
	}
}

func TestRealtimeMutateResultMatchesInputTurn(t *testing.T) {
	t.Parallel()
	cases := []struct {
		toolSeq, current uint64
		speech           bool
		want             bool
	}{
		{0, 1, false, false},
		{1, 1, false, true},
		{1, 2, true, true},   // barge-in may still be turn_invalid
		{1, 2, false, false}, // accepted newer chat/speech
		{1, 3, true, false},
		{2, 1, true, false},
	}
	for _, tc := range cases {
		if got := realtimeMutateResultMatchesInputTurn(tc.toolSeq, tc.current, tc.speech); got != tc.want {
			t.Fatalf("tool=%d current=%d speech=%t -> %t, want %t", tc.toolSeq, tc.current, tc.speech, got, tc.want)
		}
	}
}

func TestRealtimeGatedFinalMayBePreLatchAck(t *testing.T) {
	t.Parallel()
	cases := []struct {
		final, history string
		anonymous      bool
		want           bool
	}{
		{"resp-1", "resp-1", false, true},
		{"resp-2", "resp-1", false, false},
		{"", "resp-1", false, false},
		{"", "", true, true},
		{"", "", false, false},
		{"resp-1", "", true, false},
	}
	for _, tc := range cases {
		if got := realtimeGatedFinalMayBePreLatchAck(tc.final, tc.history, tc.anonymous); got != tc.want {
			t.Fatalf("final=%q history=%q anon=%t -> %t, want %t", tc.final, tc.history, tc.anonymous, got, tc.want)
		}
	}
}

func TestRealtimeGatedFinalRetainForHistory(t *testing.T) {
	t.Parallel()
	if !realtimeGatedFinalRetainForHistory(true, false, true, "好的，已安排") {
		t.Fatal("delayed ack with no post-latch output must retain")
	}
	if realtimeGatedFinalRetainForHistory(true, true, true, "已经完成了") {
		t.Fatal("final after suppressed post-latch output must not retain")
	}
	if realtimeGatedFinalRetainForHistory(false, false, true, "已经完成了") {
		t.Fatal("non-ack response must not retain")
	}
	if realtimeGatedFinalRetainForHistory(true, false, false, "已经完成了") {
		t.Fatal("non-empty transcript already holds pre-latch text")
	}
	if realtimeGatedFinalRetainForHistory(true, false, true, "  ") {
		t.Fatal("blank final must not retain")
	}
}

func TestRealtimePruneTouchedTaskIDsDropsTerminal(t *testing.T) {
	t.Parallel()
	store := map[string]agenttask.Task{
		"delivery": {ID: "delivery", Status: agenttask.StatusRunning},
		"done":     {ID: "done", Status: agenttask.StatusCompleted},
	}
	query := func(id string) (agenttask.Task, bool) {
		task, ok := store[id]
		return task, ok
	}

	kept := realtimePruneTouchedTaskIDs([]string{"delivery", "done", "missing", "delivery"}, query)
	if len(kept) != 1 || kept[0] != "delivery" {
		t.Fatalf("prune = %v, want [delivery]", kept)
	}
	if !realtimeShouldSuppressUnverifiedOutcome(realtimeResolveTouchedTasks(kept, query)) {
		t.Fatal("unfinished touch must suppress on the mutate turn")
	}

	store["delivery"] = agenttask.Task{ID: "delivery", Status: agenttask.StatusCancelled}
	kept = realtimePruneTouchedTaskIDs(kept, query)
	if len(kept) != 0 {
		t.Fatalf("after terminal prune = %v, want empty", kept)
	}
	if realtimeShouldSuppressUnverifiedOutcome(realtimeResolveTouchedTasks(kept, query)) {
		t.Fatal("terminal touch must release the gate")
	}
}

func TestRealtimeEndConversationToolMentionsChineseExitPhrases(t *testing.T) {
	t.Parallel()
	var description string
	for _, tool := range realtimeVoiceToolDefinitions(agent.Config{}, nil) {
		if tool.Name == realtimeEndConversationTool {
			description = tool.Description
			break
		}
	}
	if description == "" {
		t.Fatal("end_conversation tool definition missing")
	}
	for _, phrase := range []string{"退下", "退一下", "再见", "goodbye"} {
		if !strings.Contains(description, phrase) {
			t.Fatalf("end_conversation description missing %q: %s", phrase, description)
		}
	}
}

func TestRealtimeEmptyTurnGuardScopesToTurn(t *testing.T) {
	t.Parallel()
	var guard realtimeEmptyTurnGuard
	if guard.shouldSuppressTurn(1) {
		t.Fatal("fresh guard should not suppress")
	}
	guard.suppressTurn(2)
	if guard.shouldSuppressTurn(1) {
		t.Fatal("guard suppressed the wrong turn")
	}
	if !guard.shouldSuppressTurn(2) {
		t.Fatal("suppressTurn() did not arm the expected turn")
	}
	guard.clear()
	if guard.shouldSuppressTurn(2) {
		t.Fatal("clear() left the guard armed")
	}
}

func TestCancelRealtimeOutputForPolicyNoopsWithoutActiveResponse(t *testing.T) {
	t.Parallel()
	cancelPending := false
	state := realtimeTurnState{}
	playback := realtimePlaybackState{}
	awaiting, err := cancelRealtimeOutputForPolicy(
		context.Background(),
		&state,
		&cancelPending,
		func() {},
		func(string) {},
		true,
		&fakeRealtimeResponseInterrupter{},
		&playback,
		&fakeRealtimePlaybackAudio{},
		agent.AudioFormat{SampleRate: 24000, Channels: 1, BitWidth: 16},
		nil,
		nil,
		"empty user transcript",
	)
	if err != nil {
		t.Fatalf("cancelRealtimeOutputForPolicy() error = %v", err)
	}
	if awaiting || cancelPending {
		t.Fatalf("awaiting=%t cancelPending=%t, want no provider wait", awaiting, cancelPending)
	}
}

func TestCancelRealtimeOutputForPolicyInterruptsActiveResponse(t *testing.T) {
	t.Parallel()
	cancelPending := false
	state := realtimeTurnState{responseActive: true, responseID: "resp-1"}
	playback := realtimePlaybackState{}
	interrupter := &fakeRealtimeResponseInterrupter{}
	audio := &fakeRealtimePlaybackAudio{}
	format := agent.AudioFormat{SampleRate: 24000, Channels: 1, BitWidth: 16}
	if err := playback.beginResponse(audio, format); err != nil {
		t.Fatalf("beginResponse: %v", err)
	}
	awaiting, err := cancelRealtimeOutputForPolicy(
		context.Background(),
		&state,
		&cancelPending,
		func() {},
		func(string) {},
		true,
		interrupter,
		&playback,
		audio,
		format,
		nil,
		&realtimeResponseWatchdog{},
		"local conversation-exit intent",
	)
	if err != nil {
		t.Fatalf("cancelRealtimeOutputForPolicy() error = %v", err)
	}
	if !awaiting || !cancelPending {
		t.Fatalf("awaiting=%t cancelPending=%t, want provider wait", awaiting, cancelPending)
	}
	if interrupter.calls != 1 {
		t.Fatalf("Interrupt calls = %d, want 1", interrupter.calls)
	}
	if state.responseActive {
		t.Fatal("responseInterrupted() did not clear responseActive")
	}
	if !state.responseTerminalPending {
		t.Fatal("responseTerminalPending was not set")
	}
	finished := state
	if !finished.responseFinished("resp-1") {
		t.Fatal("canceled response lost terminal ownership")
	}
}

func TestCancelRealtimeOutputForPolicyWithoutInterruptDoesNotWait(t *testing.T) {
	t.Parallel()
	cancelPending := false
	state := realtimeTurnState{responseActive: true, responseID: "resp-1", responseRequestPending: true}
	playback := realtimePlaybackState{}
	audio := &fakeRealtimePlaybackAudio{}
	format := agent.AudioFormat{SampleRate: 24000, Channels: 1, BitWidth: 16}
	if err := playback.beginResponse(audio, format); err != nil {
		t.Fatalf("beginResponse: %v", err)
	}
	awaiting, err := cancelRealtimeOutputForPolicy(
		context.Background(),
		&state,
		&cancelPending,
		func() { t.Fatal("cancel ack timer must not start without provider interrupt") },
		func(string) {},
		false,
		nil,
		&playback,
		audio,
		format,
		nil,
		&realtimeResponseWatchdog{},
		"local conversation-exit intent",
	)
	if err != nil {
		t.Fatalf("cancelRealtimeOutputForPolicy() error = %v", err)
	}
	if awaiting || cancelPending {
		t.Fatalf("awaiting=%t cancelPending=%t, want local-only drop", awaiting, cancelPending)
	}
	if state.responseActive {
		t.Fatal("responseInterrupted() did not clear responseActive")
	}
}

func TestCancelRealtimeOutputForPolicySkipsAckWhenResponseAlreadyInactive(t *testing.T) {
	t.Parallel()
	cancelPending := false
	state := realtimeTurnState{
		responseActive:          false,
		responseTerminalPending: true,
		responseRequestPending:  true,
		responseID:              "resp-1",
	}
	playback := realtimePlaybackState{}
	interrupter := &fakeRealtimeResponseInterrupter{}
	audio := &fakeRealtimePlaybackAudio{}
	format := agent.AudioFormat{SampleRate: 24000, Channels: 1, BitWidth: 16}
	if err := playback.beginResponse(audio, format); err != nil {
		t.Fatalf("beginResponse: %v", err)
	}
	awaiting, err := cancelRealtimeOutputForPolicy(
		context.Background(),
		&state,
		&cancelPending,
		func() { t.Fatal("cancel ack timer must not start without a sent provider interrupt") },
		func(string) {},
		true,
		interrupter,
		&playback,
		audio,
		format,
		nil,
		&realtimeResponseWatchdog{},
		"local conversation-exit intent",
	)
	if err != nil {
		t.Fatalf("cancelRealtimeOutputForPolicy() error = %v", err)
	}
	if awaiting || cancelPending {
		t.Fatalf("awaiting=%t cancelPending=%t, want no provider wait", awaiting, cancelPending)
	}
	if interrupter.calls != 0 {
		t.Fatalf("Interrupt calls = %d, want 0", interrupter.calls)
	}
}

func TestRealtimeTurnStateResponseOwnerTurn(t *testing.T) {
	t.Parallel()
	state := realtimeTurnState{inputTurnSequence: 4, responseRequestPending: true, responseRequestTurn: 2}
	if got := state.responseOwnerTurn(); got != 2 {
		t.Fatalf("responseOwnerTurn() = %d, want request turn 2", got)
	}
	state.responseRequestPending = false
	if got := state.responseOwnerTurn(); got != 4 {
		t.Fatalf("responseOwnerTurn() = %d, want input turn 4", got)
	}
}
