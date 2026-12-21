package main

import (
	"context"
	"testing"

	"aico-agent/internal/agent"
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
