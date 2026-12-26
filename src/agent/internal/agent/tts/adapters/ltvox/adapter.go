// Package ltvox streams bilingual PCM from the offline LtVox CLI.
package ltvox

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"os/exec"
	"strings"
	"sync"
	"time"
	"unicode"

	"aico-agent/internal/agent/tts"
	"aico-agent/internal/agent/tts/adapters/internal/localpcm"
)

const sampleRate = 16000

func init() { tts.Register("ltvox", New) }

type adapter struct {
	prefix   string
	pace     bool
	lookPath func(string) (string, error)
}

func New(cfg tts.ProviderConfig) (tts.TTSProvider, error) {
	speed := cfg.SpeedRatio
	if speed == 0 {
		speed = 1
	}
	if math.IsNaN(speed) || speed < 0.5 || speed > 2 {
		return nil, fmt.Errorf("ltvox: speed ratio must be between 0.5 and 2")
	}
	// Invert U16 ControlProfile::speed_scale, which has two linear regions.
	step := 15 + (min(speed, 1.5)-1)*30
	if speed < 1 {
		step = 15 + (max(speed, 0.6)-1)*37.5
	}
	pace, ok := cfg.Extra["pace_audio"].(bool)
	return &adapter{prefix: fmt.Sprintf("[02][m1][s%d]", int(math.Round(step))), pace: !ok || pace, lookPath: exec.LookPath}, nil
}

func (*adapter) Name() string { return "ltvox" }
func (*adapter) Close() error { return nil }
func (*adapter) Capabilities() tts.Capabilities {
	return tts.Capabilities{
		SupportedSampleRates: []int{sampleRate}, OutputChannels: 1, OutputBitWidth: 16,
		TextGranularity: tts.TextGranularitySentence, SupportsIncrementalAudio: true,
		SupportsFlush: true, SupportsCancellation: true,
	}
}

func (a *adapter) BeginStream(ctx context.Context, sink tts.AudioSink) (tts.StreamSession, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if sink == nil || sink.Format() != (tts.AudioFormat{SampleRate: sampleRate, Channels: 1, BitWidth: 16}) {
		return nil, errors.New("ltvox: expected 16000 Hz mono PCM16 sink")
	}
	binary, err := a.lookPath("/usr/lib/aico/ltvox")
	if err != nil {
		if binary, err = a.lookPath("ltvox"); err != nil {
			return nil, fmt.Errorf("ltvox: install the local synthesizer: %w", err)
		}
	}
	ctx, cancel := context.WithCancelCause(ctx)
	if a.pace {
		sink = localpcm.Pace(ctx, sink)
	}
	s := &session{
		ctx: ctx, cancel: cancel, binary: binary, prefix: a.prefix, sink: sink,
		jobs: make(chan job, 1), done: make(chan struct{}), finished: make(chan struct{}),
	}
	s.unwatch = context.AfterFunc(ctx, func() { s.stop() })
	go s.run()
	return s, nil
}

type job struct {
	text    string
	flushed chan struct{}
}

type session struct {
	ctx                 context.Context
	cancel              context.CancelCauseFunc
	unwatch             func() bool
	binary, prefix      string
	sink                tts.AudioSink
	jobs                chan job
	done, finished      chan struct{}
	stopOnce, closeOnce sync.Once
	stopErr             error

	// Only input operations hold mu. Cancellation can always release a
	// blocked producer, the child process and any blocked PCM write.
	mu       sync.Mutex
	buffer   string
	closed   bool
	closeErr error
}

func (s *session) stop() error {
	s.stopOnce.Do(func() { s.stopErr = s.sink.Stop() })
	return s.stopErr
}

func (s *session) Cancel() error {
	s.cancel(context.Canceled)
	return s.stop()
}

func (s *session) ResetBuffer() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.buffer = ""
}

func (s *session) enqueue(j job) error {
	select {
	case <-s.ctx.Done():
		return context.Cause(s.ctx)
	case s.jobs <- j:
		return context.Cause(s.ctx)
	}
}

// Keep model output literal. Numeric citations and bracketed prose must
// never switch speaker, change the speed or trigger a malformed-tag error.
var literal = strings.NewReplacer("[", "(", "]", ")", "【", "(", "】", ")", "\x00", " ")

func (s *session) emit(text string, flush bool) error {
	if s.closed {
		return tts.ErrSessionClosed
	}
	if err := context.Cause(s.ctx); err != nil {
		return err
	}
	s.buffer += text
	for {
		n := localpcm.NextBoundary(s.buffer, flush)
		if n == 0 {
			return nil
		}
		sentence := strings.TrimSpace(s.buffer[:n])
		s.buffer = s.buffer[n:]
		if strings.IndexFunc(sentence, func(r rune) bool { return unicode.IsLetter(r) || unicode.IsNumber(r) }) < 0 {
			continue
		}
		if err := s.enqueue(job{text: literal.Replace(sentence)}); err != nil {
			return err
		}
	}
}

func (s *session) WriteText(text string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.emit(text, false)
}

func (s *session) Flush() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.emit("", true); err != nil {
		return err
	}
	ack := make(chan struct{})
	if err := s.enqueue(job{flushed: ack}); err != nil {
		return err
	}
	select {
	case <-ack:
		return context.Cause(s.ctx)
	case <-s.ctx.Done():
		return context.Cause(s.ctx)
	}
}

func (s *session) Close() error {
	s.closeOnce.Do(func() {
		s.mu.Lock()
		s.emit("", true)
		s.closed = true
		close(s.jobs)
		s.mu.Unlock()
		<-s.done
		if context.Cause(s.ctx) == nil {
			if err := s.sink.Drain(s.ctx); err != nil {
				s.cancel(err)
			}
		}
		s.unwatch()
		s.closeErr = context.Cause(s.ctx)
		if s.closeErr != nil {
			s.stop()
		}
		close(s.finished)
		s.cancel(nil)
	})
	return s.closeErr
}

func (s *session) Err() error {
	cause := context.Cause(s.ctx)
	select {
	case <-s.finished:
		return s.closeErr
	default:
		return cause
	}
}

func (s *session) run() {
	defer close(s.done)
	for {
		select {
		case <-s.ctx.Done():
			return
		case j, ok := <-s.jobs:
			if !ok || s.ctx.Err() != nil {
				return
			}
			if j.flushed != nil {
				close(j.flushed)
				continue
			}
			if err := s.synthesize(j.text); err != nil {
				s.cancel(err)
				return
			}
		}
	}
}

func (s *session) synthesize(text string) error {
	// The process may block behind paced playback of a full 160-rune job.
	ctx, cancel := context.WithTimeout(s.ctx, 3*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, s.binary)
	cmd.Stdin = strings.NewReader(s.prefix + text)
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	if err = cmd.Start(); err != nil {
		return fmt.Errorf("ltvox: start: %w", err)
	}
	var block [3200]byte // 100 ms, including reassembly of split PCM16 samples.
	var outputErr error
	for {
		n, readErr := io.ReadFull(stdout, block[:])
		if n%2 != 0 {
			outputErr = errors.New("ltvox: incomplete PCM16 sample")
		} else if n > 0 {
			outputErr = s.sink.WritePCM(block[:n])
		}
		if outputErr != nil {
			cancel()
			break
		}
		if readErr != nil {
			if readErr != io.EOF && readErr != io.ErrUnexpectedEOF {
				outputErr = readErr
				cancel()
			}
			break
		}
	}
	err = cmd.Wait()
	if outputErr != nil {
		return fmt.Errorf("ltvox: stream: %w", outputErr)
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if err != nil {
		return fmt.Errorf("ltvox: synthesis: %w", err)
	}
	return nil
}
