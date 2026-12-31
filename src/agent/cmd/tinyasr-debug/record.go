package main

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"time"

	"aico-agent/internal/agent"
)

const (
	sampleRate   = 16000
	captureLimit = 12 * time.Second
	maxPCMBytes  = sampleRate * 2 * int(captureLimit/time.Second)
	readPollMS   = 100
	drainBudget  = 2 * time.Second
)

var errManualStop = errors.New("manual stop")

type recorder struct {
	audio  *agent.AudioServiceClient
	worker *decoder
}

func (r *recorder) run(ctx, micCtx context.Context, opts recordOptions, send func(event)) event {
	fail := func(err error) event { return event{State: "error", Message: err.Error()} }
	if ctx.Err() != nil {
		return event{State: "canceled"}
	}
	if err := r.worker.start(ctx); err != nil {
		return fail(err)
	}
	cfg := agent.DefaultConfig()
	vad, err := agent.NewAudioVAD(agent.AudioVADConfig{
		HelperPath: os.Getenv("TINYASR_VAD_HELPER"),
		SampleRate: sampleRate, Backend: "rknn", SilenceMs: opts.silenceMS, MinSpeechMs: cfg.MinSpeechMs,
	})
	if err != nil {
		return fail(fmt.Errorf("Initialize VAD: %w", err))
	}
	// Preflight the lazy RKNN helper before starting the mic.
	closeOnCancel := context.AfterFunc(ctx, func() { _ = vad.Close() })
	_, err = vad.Process(make([]int16, vad.FrameSamples()))
	if err == nil {
		err = vad.Reset()
	}
	defer closeOnCancel()
	if err != nil {
		_ = vad.Close()
		return fail(fmt.Errorf("Start RKNN VAD: %w", err))
	}
	return r.stream(ctx, micCtx, opts, vad, send)
}

// The first 77 feature frames need about 780 ms. Round up to a Silero
// boundary, then advance one 640 ms model chunk per packet.
const (
	firstSamples = sampleRate * 800 / 1000
	stepSamples  = sampleRate * 640 / 1000
)

type packet struct {
	pcm    []int16
	reason string // nonempty closes the current utterance, not necessarily the mic
}

// Decode off the mic read loop. Bound the backlog independently of session length.
func (r *recorder) stream(ctx, micCtx context.Context, opts recordOptions, vad *agent.AudioVAD, send func(event)) event {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	packets := make(chan packet, maxPCMBytes/(2*stepSamples)+1)
	done := make(chan event, 1)
	go func() {
		var total int64
		partial := false
		last := event{State: "no_speech"}
		for p := range packets {
			if ctx.Err() != nil {
				break
			}
			partial = p.reason == ""
			output, err := r.worker.decode(ctx, p.pcm, partial)
			if err != nil {
				done <- event{State: "error", Message: err.Error()}
				cancel()
				return
			}
			total += output.WallMS
			output.WallMS = total
			if ctx.Err() != nil {
				break
			}
			if partial {
				send(event{State: "partial", Result: &output})
				continue
			}
			total = 0
			last.State = "done"
			if opts.continuous {
				send(event{State: "segment", Reason: p.reason, Result: &output})
			} else {
				last.Result = &output
			}
		}
		// Abandoned packets must not become a prefix of the next recording.
		if partial {
			r.worker.close()
		}
		done <- last
	}()

	sent, next := 0, firstSamples
	queue := func(p packet) error {
		select {
		case packets <- p:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		default:
			return errors.New("Decoder fell behind capture. Stop and retry with shorter phrases.")
		}
	}
	enqueue := func(speech []int16, reason string) error {
		for len(speech) >= next {
			if err := queue(packet{pcm: append([]int16(nil), speech[sent:next]...)}); err != nil {
				return err
			}
			sent, next = next, next+stepSamples
		}
		if reason != "" {
			// Even an empty final packet flushes the model's right context.
			err := queue(packet{pcm: speech[sent:], reason: reason})
			sent, next = 0, firstSamples
			return err
		}
		return nil
	}
	captured, err := r.capture(ctx, micCtx, opts, vad, send, enqueue)
	_ = vad.Close()
	status := event{Reason: captured.reason, RecordedMS: captured.ms}
	if err == nil && ctx.Err() == nil {
		status.State = "decoding"
		send(status)
		if len(captured.samples) != 0 {
			err = enqueue(captured.samples, captured.reason)
		}
	}
	if err != nil {
		cancel()
	}
	close(packets)
	last := <-done
	if err != nil && (last.State != "error" || !errors.Is(err, context.Canceled)) {
		last = event{State: "error", Message: err.Error()}
	}
	last.Reason, last.RecordedMS = captured.reason, captured.ms
	return last
}

type capture struct {
	samples []int16
	reason  string
	ms      int64
}

func (r *recorder) capture(ctx, micCtx context.Context, opts recordOptions, vad *agent.AudioVAD, send func(event), onSpeech func([]int16, string) error) (capture, error) {
	out := capture{}
	health, err := r.audio.Health()
	if err != nil {
		return out, fmt.Errorf("Check board audio service: %w", err)
	}
	if health.RecordingActive {
		return out, errors.New("Board microphone is already in use. End the other recording and retry.")
	}
	if err := micCtx.Err(); err != nil {
		return out, err
	}
	timed := micCtx
	if !opts.continuous {
		var cancel context.CancelFunc
		timed, cancel = context.WithTimeout(micCtx, captureLimit)
		defer cancel()
	}
	live, end := context.WithCancel(timed)
	defer end()
	stopOnError := context.AfterFunc(ctx, end)
	defer stopOnError()
	rec, err := r.audio.StartRecording(agent.AudioFormat{SampleRate: sampleRate, Channels: 1, BitWidth: 16})
	if err != nil {
		return out, fmt.Errorf("Start board microphone: %w", err)
	}
	stopped := make(chan error, 1)
	// Stop even if an in-flight read, VAD frame or HTTP flush is slow.
	context.AfterFunc(live, func() { stopped <- r.audio.StopRecording(rec.SessionID) })

	send(event{State: "listening"})
	stream := r.audio.OpenRecordChunkStream(rec.SessionID)
	defer stream.Close()
	frames := vadFrames{vad: vad, samples: make([]int16, vad.FrameSamples())}
	if opts.continuous {
		frames.onSegment = onSpeech
	}
	var pcmBytes int64
	limit := func(pcm []byte) []byte {
		if !opts.continuous {
			pcm = pcm[:min(len(pcm), maxPCMBytes-int(pcmBytes))]
		}
		pcmBytes += int64(len(pcm))
		out.ms = pcmBytes / (sampleRate * 2 / 1000)
		return pcm
	}
	var eof bool
	var captureErr error
	state := "listening"
	lastUpdate := time.Now()
	for live.Err() == nil && !eof && (opts.continuous || pcmBytes < int64(maxPCMBytes)) {
		chunk, err := stream.Read(readPollMS)
		if err != nil {
			captureErr = fmt.Errorf("Read board microphone: %w", err)
			break
		}
		eof = chunk.EndOfStream
		if err := frames.feed(limit(chunk.PCM)); err != nil {
			captureErr = fmt.Errorf("Score RKNN VAD frame: %w", err)
			break
		}
		if frames.utterance != nil {
			out.reason = "silence"
			break
		}
		if err := onSpeech(vad.ConfirmedSpeech(), ""); err != nil {
			captureErr = err
			break
		}
		next := "listening"
		if vad.LastFrameSpeech() {
			next = "speaking"
		} else if vad.Speaking() {
			next = "waiting_silence"
		}
		// Keep checking the connection even during long silent stretches.
		if (next != state || time.Since(lastUpdate) >= time.Second) && live.Err() == nil {
			state = next
			lastUpdate = time.Now()
			send(event{State: state, RecordedMS: out.ms})
		}
	}
	end()
	switch {
	case ctx.Err() != nil:
		out.reason = "canceled"
	case errors.Is(context.Cause(micCtx), errManualStop):
		out.reason = "manual"
	case out.reason == "silence":
	case !opts.continuous && (timed.Err() == context.DeadlineExceeded || pcmBytes == int64(maxPCMBytes)):
		out.reason = "limit"
	case eof:
		out.reason = "stream_end"
	default:
		out.reason = "error"
	}
	if ctx.Err() == nil {
		send(event{State: "finishing", Reason: out.reason, RecordedMS: out.ms})
	}
	if err := <-stopped; err != nil && !eof {
		return out, fmt.Errorf("Stop board microphone: %w", err)
	}
	// Drain all the way to EOF, even on cancel. Keep the tail only if it can
	// contribute to an utterance. Do not run VAD while releasing the socket.
	var tail []byte
	deadline := time.Now().Add(drainBudget)
	for !eof {
		if time.Now().After(deadline) {
			return out, errors.New("Timed out draining the board microphone.")
		}
		chunk, err := stream.Read(readPollMS)
		if err != nil {
			return out, fmt.Errorf("Drain board microphone: %w", err)
		}
		pcm := limit(chunk.PCM)
		if ctx.Err() == nil && captureErr == nil && frames.utterance == nil {
			tail = append(tail, pcm...)
		}
		eof = chunk.EndOfStream
	}
	if ctx.Err() != nil || captureErr != nil {
		return out, captureErr
	}
	if err := frames.feed(tail); err != nil {
		return out, fmt.Errorf("Score RKNN VAD tail: %w", err)
	}
	out.samples = frames.finish()
	return out, nil
}

// vadFrames keeps incomplete frames across reads (even if a sample is split).
type vadFrames struct {
	vad       *agent.AudioVAD
	pending   []byte
	samples   []int16
	utterance []int16
	onSegment func([]int16, string) error
}

func (f *vadFrames) feed(pcm []byte) error {
	frameBytes := 2 * len(f.samples)
	for len(pcm) > 0 && f.utterance == nil {
		n := min(frameBytes-len(f.pending), len(pcm))
		f.pending = append(f.pending, pcm[:n]...)
		pcm = pcm[n:]
		if len(f.pending) < frameBytes {
			break
		}
		for i := range f.samples {
			f.samples[i] = int16(binary.LittleEndian.Uint16(f.pending[i*2:]))
		}
		var err error
		f.utterance, err = f.vad.Process(f.samples)
		f.pending = f.pending[:0]
		if err != nil {
			return err
		}
		if f.onSegment != nil {
			reason := "silence"
			// Bound uninterrupted speech below the helper's 30 s limit.
			if len(f.vad.ConfirmedSpeech()) >= 24*sampleRate {
				f.utterance = f.vad.Flush()
				reason = "split"
			}
			if f.utterance != nil {
				if err := f.onSegment(f.utterance, reason); err != nil {
					return err
				}
				// Keep feeding this very same PCM read: it may already
				// contain the beginning of the following utterance.
				f.utterance = nil
			}
		}
	}
	return nil
}

func (f *vadFrames) finish() []int16 {
	if f.utterance != nil {
		return f.utterance
	}
	utterance := f.vad.Flush()
	if len(utterance) != 0 {
		for i := 0; i+1 < len(f.pending); i += 2 {
			utterance = append(utterance, int16(binary.LittleEndian.Uint16(f.pending[i:])))
		}
	}
	return utterance
}
