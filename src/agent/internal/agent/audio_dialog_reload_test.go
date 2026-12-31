package agent

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestAudioDialogInputReplacementSeparatesVADModelAndSettings(t *testing.T) {
	for _, tt := range []struct {
		name   string
		change func(*Config)
		reuse  bool
	}{
		{"changed silence", func(c *Config) { c.SilenceMs += 100 }, true},
		{"changed minimum speech", func(c *Config) { c.MinSpeechMs += 100 }, true},
		{"changed threshold", func(c *Config) { c.VADSpeechThreshold = 0.7 }, true},
		{"changed backend", func(c *Config) { c.VADBackend = "cpu" }, false},
		{"changed model", func(c *Config) { c.VADModelPath += ".new" }, false},
		{"changed executable", func(c *Config) { c.VADHelperPath += ".new" }, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			cfg := DefaultConfig()
			cfg.VADHelperPath = filepath.Join(t.TempDir(), "unavailable-helper")
			newDialog := func(config Config) *AudioDialog {
				t.Helper()
				vad, err := NewAudioVAD(AudioVADConfig{
					SampleRate: config.Audio.SampleRateOrDefault(),
					SilenceMs:  config.SilenceMs, MinSpeechMs: config.MinSpeechMs,
					Backend: config.VADBackend, ModelPath: config.VADModelPath,
					HelperPath: config.VADHelperPath, SpeechThreshold: config.VADSpeechThreshold,
				})
				if err != nil {
					t.Fatal(err)
				}
				dialog := &AudioDialog{config: config, vad: vad}
				t.Cleanup(func() { _ = dialog.Close() })
				return dialog
			}
			previous := newDialog(cfg)
			original := previous.vad.scorer
			tt.change(&cfg)
			replacement := newDialog(cfg)
			nextVAD := replacement.vad
			commit, err := replacement.PrepareInputReplacement(previous)
			if previous.vad.scorer != original {
				t.Fatal("preparation changed the original VAD owner")
			}
			if !tt.reuse {
				if err == nil || commit != nil {
					t.Fatal("changed model or helper must validate the unavailable replacement")
				}
				return
			}
			if err != nil || commit == nil {
				t.Fatalf("the same model must reuse its helper without restarting: %v", err)
			}
			commit()
			if replacement.vad.scorer != original || previous.vad.scorer != nil {
				t.Fatal("commit did not transfer model ownership")
			}
			if replacement.vad != nextVAD || nextVAD.threshold != cfg.VADSpeechThreshold ||
				nextVAD.silenceLimit != framesForDuration(cfg.SilenceMs, 32) ||
				nextVAD.minSpeechFrames != framesForDuration(cfg.MinSpeechMs, 32) {
				t.Fatal("commit lost the replacement's segmentation settings")
			}
		})
	}
}

func writeReloadVADHelper(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "vad")
	script := `#!/bin/sh
printf 'READY\n'
while command=$(dd bs=1 count=1 2>/dev/null) && [ -n "$command" ]; do
    case "$command" in
        F) head -c 1024 >/dev/null; printf 'P 0.1\n' ;;
        R) printf 'OK\n' ;;
        Q) exit 0 ;;
        X) exit 1 ;;
    esac
done
`
	if err := os.WriteFile(path, []byte(script), 0755); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestAudioDialogInputReplacementRestartsExitedVAD(t *testing.T) {
	path := writeReloadVADHelper(t)
	newDialog := func(threshold float64) *AudioDialog {
		t.Helper()
		vad, err := NewAudioVAD(AudioVADConfig{HelperPath: path, SpeechThreshold: threshold})
		if err != nil {
			t.Fatal(err)
		}
		d := &AudioDialog{vad: vad}
		t.Cleanup(func() { _ = d.Close() })
		return d
	}
	previous := newDialog(.5)
	old := previous.vad.scorer.(*helperVADScorer)
	if err := old.warm(); err != nil {
		t.Fatal(err)
	}
	if _, err := old.stdin.Write([]byte{'X'}); err != nil {
		t.Fatal(err)
	}
	select {
	case <-old.exited:
	case <-time.After(3 * time.Second):
		t.Fatal("old helper did not exit")
	}
	next := newDialog(.7)
	commit, err := next.PrepareInputReplacement(previous)
	if err != nil {
		t.Fatal(err)
	}
	commit()
	if next.vad.scorer == old {
		t.Fatal("reload transferred an exited helper")
	}
	if err := next.vad.Reset(); err != nil {
		t.Fatalf("reset after reload: %v", err)
	}
}
