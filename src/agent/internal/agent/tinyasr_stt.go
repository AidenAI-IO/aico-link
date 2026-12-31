package agent

import (
	"bytes"
	"context"
	"fmt"
	"os/exec"
	"strings"
	"time"
)

// Standalone transcription uses the one-shot protocol. AudioDialog binds the
// same executable to the Classic streaming protocol for live conversations.
type tinyASRSTT struct {
	helper string
}

// Config tests and the live dialog can construct independent clients. Never
// load two copies of the model into the board's 256 MB of RAM.
var tinyASRSlot = make(chan struct{}, 1)

func reserveTinyASR() error {
	// A Classic dialog can hold the slot indefinitely. Never enqueue a
	// config test (or staged replacement) behind it.
	select {
	case tinyASRSlot <- struct{}{}:
		return nil
	default:
		return fmt.Errorf("tinyasr: model already in use")
	}
}

func releaseTinyASR() { <-tinyASRSlot }

func newTinyASRSTT(language string) (*tinyASRSTT, error) {
	switch language {
	case "", "zh", "zh-cn", "zh-hans":
	default:
		return nil, fmt.Errorf("tinyasr: expected Simplified Chinese (zh), got %q", language)
	}
	helper, err := exec.LookPath("/usr/lib/aico/tinyasr_helper")
	if err != nil {
		helper, err = exec.LookPath("tinyasr_helper")
		if err != nil {
			return nil, fmt.Errorf("tinyasr: install tinyasr_helper and models/zh.tzf: %w", err)
		}
	}
	return &tinyASRSTT{helper: helper}, nil
}

func (*tinyASRSTT) Capabilities() STTCapabilities { return STTCapabilities{} }

func (*tinyASRSTT) NewStreamingUploader(context.Context, STTStreamConfig) (STTStreamUploader, error) {
	return nil, fmt.Errorf("tinyasr: expected a completed utterance")
}

func (s *tinyASRSTT) TranscribeWAV(wav []byte) (string, error) {
	return s.TranscribeWAVWithContext(context.Background(), wav)
}

func (s *tinyASRSTT) TranscribeWAVWithContext(ctx context.Context, wav []byte) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	if err := ctx.Err(); err != nil {
		return "", err
	}
	pcm, rate, err := extractPCMFromWAV(wav)
	if err != nil {
		return "", fmt.Errorf("tinyasr: %w", err)
	}
	if rate != sileroVADSampleRate || len(pcm) == 0 || len(pcm)%2 != 0 {
		return "", fmt.Errorf("tinyasr: expected nonempty 16 kHz mono PCM16 audio")
	}
	if err := reserveTinyASR(); err != nil {
		return "", err
	}
	defer releaseTinyASR()
	cmd := exec.CommandContext(ctx, s.helper)
	cmd.Stdin = bytes.NewReader(pcm)
	out, err := cmd.Output()
	if ctx.Err() != nil {
		return "", ctx.Err()
	}
	if exit, ok := err.(*exec.ExitError); ok {
		return "", fmt.Errorf("tinyasr: %w: %s", err, strings.TrimSpace(string(exit.Stderr)))
	}
	if err != nil {
		return "", fmt.Errorf("tinyasr: %w", err)
	}
	return strings.TrimSpace(string(out)), nil
}
