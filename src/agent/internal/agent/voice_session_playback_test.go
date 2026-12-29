package agent

import (
	"bytes"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"aico-agent/internal/agent/tts"
)

// scriptedRecording returns the queued chunks, then empty reads.
type scriptedRecording struct {
	mu      sync.Mutex
	chunks  [][]byte
	started int
}

func (r *scriptedRecording) StartRecording(AudioFormat) (*RecordStartResult, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.started++
	return &RecordStartResult{SessionID: 1}, nil
}

func (r *scriptedRecording) ReadRecordChunk(uint64, uint32) (*AudioChunkResult, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.chunks) == 0 {
		return &AudioChunkResult{}, nil
	}
	chunk := r.chunks[0]
	r.chunks = r.chunks[1:]
	return &AudioChunkResult{PCM: chunk}, nil
}

func (r *scriptedRecording) StopRecording(uint64) error { return nil }

type recordedPlayback struct {
	mu     sync.Mutex
	writes [][]byte
	starts int
	stops  int
}

func (p *recordedPlayback) StartPlayback(tts.AudioFormat) (uint64, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.starts++
	return uint64(p.starts), nil
}

func (p *recordedPlayback) WritePlayChunk(_ uint64, data []byte, _ bool) error {
	p.mu.Lock()
	p.writes = append(p.writes, append([]byte(nil), data...))
	p.mu.Unlock()
	return nil
}

func (p *recordedPlayback) StopPlayback(uint64) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.stops++
	return nil
}

func (p *recordedPlayback) snapshot() [][]byte {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([][]byte(nil), p.writes...)
}

type scriptedWebAudio struct {
	recording *scriptedRecording
	playback  *recordedPlayback
}

func (scriptedWebAudio) Route() RealtimeAudioRoute           { return RealtimeAudioRouteWeb }
func (a scriptedWebAudio) Recording() AudioRecordingBackend  { return a.recording }
func (a scriptedWebAudio) Playback() tts.AudioServiceBackend { return a.playback }
func (scriptedWebAudio) Close(string)                        {}

func TestRealtimeFastConnectionPlaysOnlyReadyCue(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		playback := &recordedPlayback{}
		voice := NewRealtimeVoiceSession(deviceRealtimeAudio{playback: playback})
		voice.StartWakeupPrompt()
		time.Sleep(connectingPromptDelay / 2)
		if err := voice.PlaySessionReadyPrompt(t.Context()); err != nil {
			t.Fatal(err)
		}
		if playback.starts != 1 || !bytes.Equal(bytes.Join(playback.snapshot(), nil), sessionReadyPromptPCM) {
			t.Fatal("a fast connection should never open a waiting stream")
		}
	})
}

func TestRealtimeWakeupRepeatsUntilSessionReady(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		playback := &recordedPlayback{}
		voice := NewRealtimeVoiceSession(deviceRealtimeAudio{playback: playback})
		voice.StartWakeupPrompt()
		defer voice.StopWakeupPrompt()
		time.Sleep(connectingPromptDelay)
		synctest.Wait()
		first := bytes.Join(playback.snapshot(), nil)
		if !bytes.Equal(first, connectingPromptPCM) {
			t.Fatal("no feedback before provider connection")
		}
		time.Sleep(connectingPromptInterval)
		synctest.Wait()
		pulses := bytes.Join(playback.snapshot(), nil)
		if playback.starts != 1 || !bytes.Equal(pulses, bytes.Repeat(first, 2)) {
			t.Fatal("want two evenly spaced pulses on the same playback stream")
		}
		// A provider rotation reuses this conversation and its speaker.
		for range 2 {
			if err := voice.PlaySessionReadyPrompt(t.Context()); err != nil {
				t.Fatal(err)
			}
		}
		time.Sleep(2 * time.Second)
		voice.RequestStop()
		if err := voice.PlaySessionEndPrompt(); err != nil {
			t.Fatal(err)
		}
		want := bytes.Join([][]byte{pulses, sessionReadyPromptPCM, sessionEndPromptPCM}, nil)
		if playback.stops != 1 || bytes.Equal(first, sessionReadyPromptPCM) || !bytes.Equal(bytes.Join(playback.snapshot(), nil), want) {
			t.Fatal("want the pulses to stop before one distinct ready cue and one end cue")
		}
	})
}

func TestRealtimeWakeupLimitReleasesSpeakerWithoutStoppingConnection(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		playback := &recordedPlayback{}
		voice := NewRealtimeVoiceSession(deviceRealtimeAudio{playback: playback})
		voice.StartWakeupPrompt()
		defer voice.StopWakeupPrompt()
		time.Sleep(connectingPromptLimit)
		synctest.Wait()
		if playback.starts != 1 || playback.stops != 1 || voice.Stopped() {
			t.Fatal("the pulse limit should close only the waiting stream")
		}
		before := bytes.Join(playback.snapshot(), nil)
		time.Sleep(2 * connectingPromptInterval)
		if err := voice.PlaySessionReadyPrompt(t.Context()); err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(bytes.Join(playback.snapshot(), nil), append(before, sessionReadyPromptPCM...)) {
			t.Fatal("a late connection should still play the ready cue")
		}
	})
}

func TestRealtimeStopWhileConnectingSilencesPrompts(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		playback := &recordedPlayback{}
		voice := NewRealtimeVoiceSession(scriptedWebAudio{playback: playback})
		voice.StartWakeupPrompt()
		defer voice.StopWakeupPrompt()
		time.Sleep(connectingPromptDelay)
		synctest.Wait()
		before := playback.snapshot()
		voice.RequestStop()
		time.Sleep(2 * time.Second)
		if err := voice.PlaySessionReadyPrompt(t.Context()); err != nil {
			t.Fatal(err)
		}
		if err := voice.PlaySessionEndPrompt(); err != nil {
			t.Fatal(err)
		}
		if len(before) == 0 || len(playback.snapshot()) != len(before) || playback.stops != 1 {
			t.Fatal("want browser wakeup audio and no more prompts after cancellation")
		}
	})
}

func TestClassicSessionEndPromptFollowsSpeaker(t *testing.T) {
	device, browser := &recordedPlayback{}, &recordedPlayback{}
	dialog := &AudioDialog{ttsPlaybackBackend: device}
	voice := NewRealtimeVoiceSession(scriptedWebAudio{playback: browser})
	dialog.SetVoiceSession(voice)
	for _, muted := range []bool{true, false} {
		voice.silenced.Store(muted)
		if err := dialog.PlaySessionEndPrompt(); err != nil {
			t.Fatal(err)
		}
	}
	if len(device.snapshot()) != 0 || !bytes.Equal(bytes.Join(browser.snapshot(), nil), sessionEndPromptPCM) {
		t.Fatal("want one end cue on the unmuted browser only")
	}
}

// A Classic dialog serving a browser conversation captures and plays through
// the browser, never the device backend, and applies the conversation's mute
// and End.
func TestClassicDialogUsesBrowserConversationAudio(t *testing.T) {
	device := &scriptedRecording{}
	devicePlayback := &recordedPlayback{}
	web := scriptedWebAudio{
		recording: &scriptedRecording{chunks: [][]byte{{1, 2}, {3, 4}}},
		playback:  &recordedPlayback{},
	}
	dialog := &AudioDialog{recordBackend: device, ttsPlaybackBackend: devicePlayback}
	voice := NewRealtimeVoiceSession(web)
	dialog.SetVoiceSession(voice)

	if err := dialog.StartRecording(); err != nil {
		t.Fatal(err)
	}
	if web.recording.started != 1 || device.started != 0 {
		t.Fatalf("recording starts: browser=%d device=%d, want only the browser", web.recording.started, device.started)
	}
	chunk, err := dialog.ReadRecordChunk(10)
	if err != nil || string(chunk.PCM) != string([]byte{1, 2}) {
		t.Fatalf("chunk = %+v, %v; want the browser's audio", chunk, err)
	}
	voice.muted.Store(true)
	chunk, err = dialog.ReadRecordChunk(10)
	if err != nil || string(chunk.PCM) != string([]byte{0, 0}) {
		t.Fatalf("muted chunk = %+v, %v; want silence", chunk, err)
	}

	// The recording cue plays asynchronously through the same backend, so
	// check the playback route by identity and the mute on its own backend.
	playback, ok := dialog.currentTTSPlaybackBackend().(voiceSessionPlayback)
	if !ok || playback.AudioServiceBackend != web.playback || playback.voice != voice {
		t.Fatalf("playback = %#v, want the browser's backend for this conversation", dialog.currentTTSPlaybackBackend())
	}
	muted := &recordedPlayback{}
	voice.silenced.Store(true)
	if err := (voiceSessionPlayback{AudioServiceBackend: muted, voice: voice}).WritePlayChunk(1, []byte{9, 9}, false); err != nil {
		t.Fatal(err)
	}
	if got := muted.snapshot(); len(got) != 1 || string(got[0]) != string([]byte{0, 0}) {
		t.Fatalf("muted writes = %v, want silence", got)
	}
	if got := devicePlayback.snapshot(); len(got) != 0 {
		t.Fatalf("device playback writes = %v, want none during a browser conversation", got)
	}

	voice.RequestStop()
	chunk, err = dialog.ReadRecordChunk(10)
	if err != nil || !chunk.EndOfStream {
		t.Fatalf("chunk after End = %+v, %v; want the end of the stream", chunk, err)
	}
	if err := dialog.StopRecording(); err != nil {
		t.Fatal(err)
	}
	dialog.SetVoiceSession(nil)
	if got := dialog.currentTTSPlaybackBackend(); got != devicePlayback {
		t.Fatal("playback did not return to the device once the conversation ended")
	}
}
