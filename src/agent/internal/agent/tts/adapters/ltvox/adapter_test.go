package ltvox

import (
	"bytes"
	"context"
	"errors"
	"math"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"aico-agent/internal/agent/tts"
)

type testSink struct {
	bytes.Buffer
	stops, drains atomic.Int32
	first         chan struct{}
	fail          error
}

func (*testSink) Format() tts.AudioFormat {
	return tts.AudioFormat{SampleRate: 16000, Channels: 1, BitWidth: 16}
}
func (s *testSink) Stop() error                 { s.stops.Add(1); return nil }
func (s *testSink) Drain(context.Context) error { s.drains.Add(1); return nil }
func (s *testSink) WritePCM(p []byte) error {
	if s.first != nil {
		select {
		case s.first <- struct{}{}:
		default:
		}
	}
	if s.fail != nil {
		return s.fail
	}
	_, err := s.Write(p)
	return err
}

func stream(t *testing.T, ctx context.Context, sink *testSink, body string) (tts.StreamSession, string) {
	t.Helper()
	name := filepath.Join(t.TempDir(), "ltvox")
	if err := os.WriteFile(name, []byte("#!/bin/sh\nset -e\ncat >>\"$0.log\"\necho >>\"$0.log\"\n"+body+"\n"), 0700); err != nil {
		t.Fatal(err)
	}
	p, err := tts.New(tts.ProviderConfig{Provider: "ltvox", Extra: map[string]any{"pace_audio": false}})
	if err != nil {
		t.Fatal(err)
	}
	p.(*adapter).lookPath = func(path string) (string, error) {
		if path != "/usr/lib/aico/ltvox" {
			t.Fatalf("unexpected executable %q", path)
		}
		return name, nil
	}
	s, err := p.BeginStream(ctx, sink)
	if err != nil {
		t.Fatal(err)
	}
	return s, name + ".log"
}

func TestStream(t *testing.T) {
	sink := &testSink{}
	s, log := stream(t, context.Background(), sink, "printf '\\001'; printf '\\002'")
	if err := s.WriteText("discard"); err != nil {
		t.Fatal(err)
	}
	s.(*session).ResetBuffer()
	for _, part := range []string{"你好Ai", "co。", "【01】[m7]𠮷田", "[1]"} {
		if err := s.WriteText(part); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.Flush(); err != nil {
		t.Fatal(err)
	}
	if sink.Len() != 4 || sink.drains.Load() != 0 {
		t.Fatal("flush did not wait for both sentences or drained early")
	}
	if err := s.WriteText("！😀。tail"); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil || s.Err() != nil {
		t.Fatal(err, s.Err())
	}
	if !errors.Is(s.WriteText("late"), tts.ErrSessionClosed) {
		t.Fatal("accepted closed input")
	}
	got, err := os.ReadFile(log)
	const prefix = "[02][m1][s15]"
	if err != nil || string(got) != prefix+"你好Aico。\n"+prefix+"(01)(m7)𠮷田(1)\n"+prefix+"tail\n" {
		t.Fatalf("%q %v", got, err)
	}
	if sink.String() != strings.Repeat("\x01\x02", 3) || sink.drains.Load() != 1 || sink.stops.Load() != 0 {
		t.Fatalf("unexpected output %x", sink.Bytes())
	}
}

func TestCancelWhileStreaming(t *testing.T) {
	for _, parent := range []bool{false, true} {
		ctx, cancel := context.WithCancel(context.Background())
		sink := &testSink{first: make(chan struct{}, 1)}
		s, _ := stream(t, ctx, sink, "dd if=/dev/zero bs=3200 count=1 2>/dev/null; exec sleep 30")
		if err := s.WriteText("第一句。"); err != nil {
			t.Fatal(err)
		}
		select {
		case <-sink.first:
		case <-time.After(5 * time.Second):
			cancel()
			t.Fatal("PCM was not streamed before child exit")
		}
		if !parent {
			if err := tts.Cancel(s); err != nil {
				t.Fatal(err)
			}
		}
		cancel()
		done := make(chan error, 1)
		go func() { done <- s.Close() }()
		select {
		case err := <-done:
			if !errors.Is(err, context.Canceled) || sink.stops.Load() != 1 || sink.drains.Load() != 0 {
				t.Fatalf("cancel = %v", err)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("cancel did not terminate child")
		}
	}
}

func TestFailure(t *testing.T) {
	for _, body := range []string{"exit 9", "printf x", "printf xx"} {
		sink := &testSink{}
		if body == "printf xx" {
			sink.fail = errors.New("broken sink")
		}
		s, _ := stream(t, context.Background(), sink, body)
		if err := s.WriteText("test"); err != nil {
			t.Fatal(err)
		}
		if s.Flush() == nil || s.Close() == nil || s.Err() == nil || sink.stops.Load() != 1 {
			t.Fatal("lost failure", body)
		}
	}
}

func TestSpeedAndFormat(t *testing.T) {
	for ratio, want := range map[float64]string{0: "15", 0.5: "0", 0.8: "8", 1: "15", 1.2: "21", 2: "30"} {
		p, err := New(tts.ProviderConfig{SpeedRatio: ratio})
		if err != nil || p.(*adapter).prefix != "[02][m1][s"+want+"]" {
			t.Fatalf("ratio %g: %v %v", ratio, p, err)
		}
		if _, err = p.BeginStream(context.Background(), nil); err == nil {
			t.Fatal("nil sink")
		}
	}
	for _, ratio := range []float64{-1, 2.5, math.NaN()} {
		if _, err := New(tts.ProviderConfig{SpeedRatio: ratio}); err == nil {
			t.Fatal(ratio)
		}
	}
}
