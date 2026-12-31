package main

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"io"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"aico-agent/internal/agent"
)

func TestCaptureStopsAndDrains(t *testing.T) {
	for _, action := range []string{"manual", "canceled", "silence"} {
		t.Run(action, func(t *testing.T) {
			audio, drained := mockAudioService(t, action, nil)
			r := &recorder{audio: audio}
			cfg := agent.DefaultConfig()
			vad, err := agent.NewAudioVADWithScorer(agent.AudioVADConfig{
				SilenceMs: cfg.SilenceMs, MinSpeechMs: cfg.MinSpeechMs,
			}, testScorer{})
			if err != nil {
				t.Fatal(err)
			}
			defer vad.Close()
			ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
			defer cancel()
			mic, stop := context.WithCancelCause(ctx)
			defer stop(nil)
			out, err := r.capture(ctx, mic, recordOptions{}, vad, func(e event) {
				if e.State == "speaking" {
					switch action {
					case "manual":
						stop(errManualStop)
					case "canceled":
						cancel()
					}
				}
			}, func([]int16, string) error { return nil })
			if err != nil || out.reason != action {
				t.Fatalf("capture reason/error = %q/%v, want %q/nil", out.reason, err, action)
			}
			if !drained.Load() {
				t.Fatal("capture did not read through EOF after stop")
			}
			switch action {
			case "manual":
				// The final sample is split between the live chunk and the EOF chunk.
				if len(out.samples) != 513 || out.samples[512] != 0x1234 {
					t.Fatalf("manual flush dropped or corrupted tail; %d samples", len(out.samples))
				}
			case "canceled":
				if len(out.samples) != 0 {
					t.Fatal("canceled capture retained audio")
				}
			case "silence":
				if len(out.samples) != (10+18)*512 {
					t.Fatalf("silence endpoint should ignore post-stop PCM, got %d samples", len(out.samples))
				}
			}
		})
	}
}

func TestPartialBeforeManualStop(t *testing.T) {
	// The mock never sends EOF until the first partial triggers manual stop.
	// Assert that the last packet contains only the remaining complete sample.
	helper := filepath.Join(t.TempDir(), "worker")
	script := `#!/bin/sh
set -eu
printf 'READY\n'
read_header() { dd bs=1 count=4 2>/dev/null | od -An -v -tx1 | tr -d '[:space:]'; }
[ "$(read_header)" = 00640080 ]
dd bs=25600 count=1 iflag=fullblock of=/dev/null 2>/dev/null
printf '\003\000\000\000one\000\000\000\000'
[ "$(read_header)" = 02000000 ]
[ "$(dd bs=1 count=2 2>/dev/null | od -An -v -tx1 | tr -d '[:space:]')" = 3412 ]
printf '\007\000\000\000one two\000\000\000\000'
`
	if err := os.WriteFile(helper, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	audio, drained := mockAudioService(t, "stream", nil)
	r := &recorder{audio: audio, worker: &decoder{path: helper}}
	defer r.worker.close()
	vad, err := agent.NewAudioVADWithScorer(agent.AudioVADConfig{}, testScorer{})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	mic, stop := context.WithCancelCause(ctx)
	defer stop(nil)
	var partial string
	out := r.stream(ctx, mic, recordOptions{}, vad, func(e event) {
		if e.State == "partial" {
			partial = e.Result.Transcript
			stop(errManualStop)
		}
	})
	if !drained.Load() || partial != "one" || out.State != "done" || out.Reason != "manual" ||
		out.Result.Transcript != "one two" {
		t.Fatalf("partial %q, final %+v", partial, out)
	}
}

func TestContinuousAcrossPauses(t *testing.T) {
	// Two utterances, both boundaries in a single read, with enough silence
	// between them to exceed the single-turn limit.
	voice := bytes.Repeat([]byte{1, 0}, 512*10)
	pcm := append([]byte{}, voice...)
	pcm = append(pcm, make([]byte, 410*512*2)...)
	pcm = append(pcm, voice...)
	pcm = append(pcm, make([]byte, 512*2*25)...)
	audio, drained := mockAudioService(t, "continuous", pcm)
	opts := recordOptions{continuous: true, silenceMS: 800}
	vad, err := agent.NewAudioVADWithScorer(agent.AudioVADConfig{SilenceMs: opts.silenceMS}, testScorer{})
	if err != nil {
		t.Fatal(err)
	}
	defer vad.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	mic, stop := context.WithCancelCause(ctx)
	defer stop(nil)
	var segments int
	r := &recorder{audio: audio}
	out, err := r.capture(ctx, mic, opts, vad, func(event) {}, func(samples []int16, reason string) error {
		if reason == "" {
			return nil
		}
		if reason != "silence" || len(samples) != 35*512 {
			t.Errorf("unexpected boundary: %s after %d samples", reason, len(samples))
		}
		segments++
		if segments == 2 {
			stop(errManualStop)
		}
		return nil
	})
	if err != nil || segments != 2 || !drained.Load() || out.reason != "manual" || out.ms <= 12000 {
		t.Fatalf("segments=%d drained=%v reason=%q ms=%d: %v", segments, drained.Load(), out.reason, out.ms, err)
	}
}

// On the board, replay the weather fixture twice through the real RKNN VAD
// and resident recognizer. Only the microphone transport is mocked.
func TestBoardContinuous(t *testing.T) {
	if os.Getenv("AICO_TEST_TINYASR") != "rknn" {
		t.Skip("requires an idle board, weather.pcm and ./tinyasr_helper")
	}
	var cpuLayers int
	if value, ok := os.LookupEnv("TINYASR_CPU_LAYERS"); ok {
		var err error
		if cpuLayers, err = strconv.Atoi(value); err != nil {
			t.Fatal(err)
		}
	}
	clip, err := os.ReadFile("weather.pcm")
	if err != nil {
		t.Fatal(err)
	}
	pcm := append([]byte{}, clip...)
	pcm = append(pcm, make([]byte, 4*sampleRate*2)...)
	pcm = append(pcm, clip...)
	pcm = append(pcm, make([]byte, 2*sampleRate*2)...)
	audio, _ := mockAudioService(t, "replay", pcm)
	r := &recorder{audio: audio, worker: &decoder{path: "./tinyasr_helper"}}
	defer r.worker.close()
	ctx, cancel := context.WithTimeout(t.Context(), 45*time.Second)
	defer cancel()
	var segments, partials int
	out := r.run(ctx, ctx, recordOptions{continuous: true, silenceMS: 800}, func(e event) {
		switch e.State {
		case "partial":
			partials++
		case "segment":
			segments++
			t.Logf("segment %d: %s (%d partials, %d ms, %d NPU + %d CPU)", segments,
				e.Result.Transcript, partials, e.Result.WallMS, e.Result.Contexts, e.Result.CPULayers)
			if e.Result.CPULayers != cpuLayers || e.Result.Contexts != 15-cpuLayers ||
				(cpuLayers > 0 && (e.Result.CPULayerMS <= 0 || e.Result.CPULayerMS > e.Result.LayersMS)) {
				t.Errorf("unexpected encoder placement or timings: %+v", e.Result)
			}
			if e.Reason != "silence" || partials == 0 || !strings.Contains(e.Result.Transcript, "公园") ||
				strings.Count(e.Result.Transcript, "天气") != 1 {
				t.Errorf("unexpected sentence: %+v", e)
			}
			partials = 0
		}
	})
	if out.State != "done" || segments != 2 || out.RecordedMS <= 12000 {
		t.Fatalf("segments=%d, final=%+v", segments, out)
	}
}

type testScorer struct{}

func (testScorer) Reset() error { return nil }
func (testScorer) Close() error { return nil }
func (testScorer) Score(samples []int16) (float64, error) {
	if samples[0] != 0 {
		return 0.99, nil
	}
	return 0, nil
}

// Exercise the real client framing and send a payload on the same response as EOF.
func mockAudioService(t *testing.T, action string, fixture []byte) (*agent.AudioServiceClient, *atomic.Bool) {
	t.Helper()
	socket := filepath.Join(t.TempDir(), "audio.sock")
	listener, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	stopped, sent := false, false
	var drained atomic.Bool
	// The listener accepts requests in order, switching from the live stream
	// to a StopRecording connection and then to the client's fallback reader.
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			func() {
				defer conn.Close()
				var prefix [12]byte
				if _, err := io.ReadFull(conn, prefix[:]); err != nil {
					return
				}
				raw := make([]byte, binary.LittleEndian.Uint32(prefix[:4]))
				var req struct{ Op string }
				if _, err := io.ReadFull(conn, raw); err != nil || json.Unmarshal(raw, &req) != nil {
					return
				}
				header := `{"status":"OK"}`
				var pcm []byte
				switch req.Op {
				case "start_recording":
					header = `{"status":"OK","session_id":"7"}`
				case "stop_recording":
					stopped = true
				case "read_record_chunk":
					switch {
					case stopped:
						header = `{"status":"OK","end_of_stream":true}`
						pcm = []byte{0x12}
						drained.Store(true)
					case sent:
						header = `{"status":"TIMEOUT"}`
					case action == "replay":
						n := min(len(fixture), 10*512*2)
						pcm, fixture = fixture[:n], fixture[n:]
						if len(fixture) == 0 {
							header = `{"status":"OK","end_of_stream":true}`
						}
					case fixture != nil:
						pcm, sent = fixture, true
					case action == "stream":
						pcm = append(bytes.Repeat([]byte{1, 0}, firstSamples), 0x34)
						sent = true
					case action == "silence":
						pcm = append(bytes.Repeat([]byte{1, 0}, 512*10), make([]byte, 512*2*18)...)
						sent = true
					default:
						pcm = append(bytes.Repeat([]byte{1, 0}, 512), 0x34)
						sent = true
					}
				}
				binary.LittleEndian.PutUint32(prefix[:4], uint32(len(header)))
				binary.LittleEndian.PutUint64(prefix[4:], uint64(len(pcm)))
				_, _ = conn.Write(append(append(prefix[:], header...), pcm...))
			}()
		}
	}()
	return agent.NewAudioServiceClient(socket), &drained
}
