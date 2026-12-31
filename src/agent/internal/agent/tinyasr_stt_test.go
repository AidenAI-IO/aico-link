package agent

import (
	"encoding/binary"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestTinyASRTranscribesOnlyValidPCM(t *testing.T) {
	dir := t.TempDir()
	helper := filepath.Join(dir, "tinyasr_helper")
	if err := os.WriteFile(helper, []byte(`#!/bin/sh
cat > "$0.pcm"
echo '  你好  '
`), 0755); err != nil {
		t.Fatal(err)
	}
	client := &tinyASRSTT{helper: helper}
	samples := []int16{-32768, 1234, 0, 32767}
	wav := pcm16MonoToWAV(samples, 16000)
	bad := pcm16MonoToWAV(samples, 16000)
	binary.LittleEndian.PutUint32(bad[40:], 0xffffffff)
	for _, data := range [][]byte{bad, pcm16MonoToWAV(samples, 8000), pcm16MonoToWAV(nil, 16000)} {
		if _, err := client.TranscribeWAV(data); err == nil {
			t.Fatal("accepted invalid input")
		}
	}
	if _, err := os.Stat(helper + ".pcm"); !os.IsNotExist(err) {
		t.Fatal("started helper before validating audio")
	}
	text, err := client.TranscribeWAV(wav)
	if err != nil || text != "你好" {
		t.Fatalf("transcribe: %q, %v", text, err)
	}
	if pcm, err := os.ReadFile(helper + ".pcm"); err != nil || string(pcm) != string(wav[44:]) {
		t.Fatalf("helper received %x, %v", pcm, err)
	}
}

// Optional offline integration test: "1" uses portable CPU inference,
// "rknn" uses the board encoder and weights. Both run one combined process.
func TestTinyASRSilero(t *testing.T) {
	mode := os.Getenv("AICO_TEST_TINYASR")
	if mode != "1" && mode != "rknn" {
		t.Skip("see tinyasr/README.md for the local model and helper builds")
	}
	const root = "../../../.."
	wav, err := os.ReadFile(root + "/tests/config_web_live/fixtures/stt_weather_zh.wav")
	if err != nil {
		t.Fatal(err)
	}
	samples, err := pcm16FromWAV(wav)
	if err != nil {
		t.Fatal(err)
	}
	cfg := writeVoiceProviderConfig(t, `
[voice_settings.mode]
input_mode = "stt"
[voice_settings.classic.stt.providers.tinyasr-local]
type = "tinyasr"
[voice_settings.classic.stt]
provider = "tinyasr-local"
language = "zh-CN"
[voice_settings.classic.tts.providers.speech]
type = "ltvox"
[voice_settings.classic.tts]
provider = "speech"
`)
	if mode == "1" {
		cfg.VADBackend = "cpu"
	}
	cfg.AudioArchive.Enabled = false
	dialog, err := NewAudioDialogWithConfig(nil, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer dialog.Close()
	scorer := dialog.classicScorer()
	if scorer == nil {
		t.Fatal("TinyASR did not select integrated Silero")
	}
	if mode == "1" {
		scorer.weightsPath = root + "/assets/business/models/silero_vad_6_2_lstm_decoder_weights.bin"
	}
	if err := dialog.PrepareInput(); err != nil {
		t.Fatal(err)
	}
	worker := scorer.cmd
	samples = append(samples, make([]int16, sileroVADSampleRate)...)
	batch := dialog.VADBatchFrames() * dialog.VADFrameSamples()
	for turn := 0; turn < 2; turn++ {
		var audio []int16
		start := time.Now()
		for i := 0; i+batch <= len(samples); i += batch {
			if os.Getenv("AICO_TEST_TINYASR_PACED") == "1" {
				time.Sleep(time.Until(start.Add(time.Duration(i+batch) * time.Second / sileroVADSampleRate)))
			}
			audio, err = dialog.ProcessVADBatch(samples[i : i+batch])
			if err != nil {
				t.Fatal(err)
			}
			if len(audio) > 0 {
				break
			}
		}
		prefix := len(scorer.classic.prefix)
		if prefix < classicFirstSamples || prefix > len(audio) {
			t.Fatalf("expected incremental ASR before endpoint: prefix=%d audio=%d", prefix, len(audio))
		}
		final := time.Now()
		input, err := dialog.PrepareTurnInput(audio)
		if err != nil {
			t.Fatal(err)
		}
		t.Logf("turn %d: %d/%d samples streamed, final wait %s: %s", turn, prefix, len(audio), time.Since(final), input.Transcript)
		if strings.Count(input.Transcript, "天气") != 1 || !strings.Contains(input.Transcript, "公园") {
			t.Fatalf("unexpected transcript: %q", input.Transcript)
		}
		dialog.ResetVAD()
		if worker != scorer.cmd {
			t.Fatal("worker restarted between turns")
		}
	}
}
