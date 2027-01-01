package agent

import (
	"encoding/binary"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// Use a real pair of pipes so deadlines, PCM framing and worker lifetime
// are exercised even on hosts without the TinyASR weights.
func TestClassicSpeechPeer(t *testing.T) {
	if os.Getenv("AICO_TEST_SPEECH_PEER") != "1" {
		t.Skip("subprocess only")
	}
	read := func(dst any) {
		if err := binary.Read(os.Stdin, binary.LittleEndian, dst); err != nil {
			os.Exit(2)
		}
	}
	write := func(src any) {
		if err := binary.Write(os.Stdout, binary.LittleEndian, src); err != nil {
			os.Exit(3)
		}
	}
	var recent, committed []int16
	fmt.Println("CLASSIC 1")
	for {
		var op byte
		read(&op)
		switch op {
		case 'V':
			var n byte
			read(&n)
			for i := 0; i < int(n); i++ {
				var frame [sileroVADFrameSamples]int16
				read(&frame)
				recent = append(recent, frame[:]...)
				if frame[0] == -1 {
					os.Exit(4)
				}
				if frame[0] > 0 {
					write(float32(0.9))
				} else {
					write(float32(0))
				}
			}
		case 'A':
			var n uint32
			read(&n)
			committed = append(committed, recent[len(recent)-int(n):]...)
			recent = nil
		case 'F':
			var n uint32
			read(&n)
			tail := make([]int16, n)
			read(tail)
			pcm := append(committed, tail...)
			reply := fmt.Sprintf("%d:%d:%d:%d", len(committed), len(tail), pcm[0], pcm[len(pcm)-1])
			write(uint32(len(reply)))
			_, _ = io.WriteString(os.Stdout, reply)
			committed, recent = nil, nil
		case 'R':
			committed, recent = nil, nil
			fmt.Println("OK")
		case 'Q':
			return
		default:
			os.Exit(5)
		}
	}
}

func writeClassicSpeechPeer(t *testing.T) string {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("AICO_TEST_SPEECH_PEER", "1")
	t.Setenv("AICO_TEST_SPEECH_EXE", exe)
	path := filepath.Join(t.TempDir(), "tinyasr_helper")
	if err := os.WriteFile(path, []byte("#!/bin/sh\nexec \"$AICO_TEST_SPEECH_EXE\" -test.run '^TestClassicSpeechPeer$' -- \"$@\"\n"), 0700); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestClassicCloudSTTDoesNotKeepTinyASR(t *testing.T) {
	// Both records stay configured and the local executable is available.
	// Only changing the selected record should change what gets preloaded.
	local := writeClassicSpeechPeer(t)
	writeTinyASRTestModel(t, filepath.Dir(local))
	t.Setenv("PATH", filepath.Dir(local)+string(os.PathListSeparator)+os.Getenv("PATH"))
	standalone := writeReloadVADHelper(t)
	dialog := func(provider string) *AudioDialog {
		t.Helper()
		cfg := writeVoiceProviderConfig(t, fmt.Sprintf(`
[voice_settings.mode]
input_mode = "stt"
[voice_settings.classic.stt.providers.on-device]
type = "tinyasr"
[voice_settings.classic.stt.providers.cloud]
type = "openai-whisper"
api_key = "unused-in-test"
[voice_settings.classic.stt]
provider = %q
language = "zh"
[voice_settings.classic.tts.providers.speech]
type = "ekho"
[voice_settings.classic.tts]
provider = "speech"
`, provider))
		d, err := NewAudioDialogWithConfig(nil, cfg)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = d.Close() })
		// Substitute protocol peers only after the real provider and
		// default VAD executable have been selected.
		s := d.vad.scorer.(*helperVADScorer)
		if provider == "cloud" {
			if s.classic != nil || s.helperPath != defaultVADHelperPath {
				t.Fatalf("cloud STT selected the wrong VAD worker: %s", s.helperPath)
			}
			s.helperPath = standalone
		} else {
			if s.classic == nil {
				t.Fatal("local STT did not select the combined worker")
			}
			s.helperPath = local
		}
		return d
	}
	switchTo := func(old, next *AudioDialog) {
		t.Helper()
		commit, err := next.PrepareInputReplacement(old)
		if err != nil {
			t.Fatal(err)
		}
		commit()
		if err := old.Close(); err != nil {
			t.Fatal(err)
		}
	}
	cloud := dialog("cloud")
	if err := cloud.PrepareInput(); err != nil {
		t.Fatal(err)
	}
	device := dialog("on-device")
	switchTo(cloud, device)
	exited := device.classicScorer().exited
	cloud = dialog("cloud")
	switchTo(device, cloud)
	select {
	case <-exited:
	default:
		t.Fatal("TinyASR still running after cloud STT took over")
	}
	if err := reserveTinyASR(); err != nil {
		t.Fatal("cloud STT still holds the local model slot")
	}
	releaseTinyASR()
	if _, err := cloud.ProcessVADFrame(make([]int16, sileroVADFrameSamples)); err != nil {
		t.Fatalf("standalone Silero unavailable after switching to cloud: %v", err)
	}
}

func newClassicTestDialog(t *testing.T, path string) *AudioDialog {
	t.Helper()
	s := newHelperVADScorer(defaultVADModelPath, path)
	s.classic = &classicASR{}
	v, err := newAudioVAD(AudioVADConfig{MinSpeechMs: 64, SilenceMs: 32}, s)
	if err != nil {
		t.Fatal(err)
	}
	cfg := DefaultConfig()
	cfg.InputMode = "stt"
	d := &AudioDialog{config: cfg, vad: v, sttClient: &tinyASRSTT{helper: path}}
	t.Cleanup(func() { _ = d.Close() })
	return d
}

func TestClassicSpeechBoundaries(t *testing.T) {
	path := writeClassicSpeechPeer(t)
	d := newClassicTestDialog(t, path)
	if err := d.PrepareInput(); err != nil {
		t.Fatal(err)
	}
	worker := d.classicScorer().cmd
	if _, err := d.sttClient.TranscribeWAV(pcm16MonoToWAV([]int16{1}, 16000)); err == nil {
		t.Fatal("second transcription started while resident worker held the model")
	}
	batch := func(a, b int16) []int16 {
		pcm := append(constantFrame(512, a), constantFrame(512, b)...)
		out, err := d.ProcessVADBatch(pcm)
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	if batch(1, 0) != nil {
		t.Fatal("short blip admitted")
	}
	for i := 0; i < 13; i++ {
		batch(9, 9)
	}
	if len(d.classicScorer().classic.prefix) == 0 {
		t.Fatal("no decoding before endpoint")
	}
	d.ResetVAD() // rejected by speaker gate
	batch(0, 2)
	for i := 0; i < 12; i++ {
		batch(2, 2)
	}
	// The endpoint is in the first half. Trailing speech must not enter F.
	turn, err := d.PrepareTurnInput(batch(0, 7))
	if err != nil || turn.Transcript != "12800:512:2:0" {
		t.Fatalf("endpoint: %q %v", turn.Transcript, err)
	}
	d.ResetVAD()
	// A single-frame barge-in followed by the batched listening loop.
	if _, err := d.ProcessVADFrame(constantFrame(512, 3)); err != nil || !d.VADLastFrameSpeech() {
		t.Fatalf("barge-in: %v", err)
	}
	for i := 0; i < 12; i++ {
		batch(3, 3)
	}
	turn, err = d.PrepareTurnInput(d.FinishPendingUtterance([]int16{4, 5}))
	if err != nil || turn.Transcript != "12800:2:3:5" {
		t.Fatalf("manual tail: %q %v", turn.Transcript, err)
	}
	d.ResetVAD()
	// Uninterrupted speech must produce a usable endpoint, not the first
	// whole Silero frame beyond the worker's 30-second protocol limit.
	var long []int16
	for i := 0; i < classicMaxSamples && long == nil; i += 2 * sileroVADFrameSamples {
		long = batch(6, 6)
	}
	if len(long) < classicMaxSamples-2*sileroVADFrameSamples || len(long) > classicMaxSamples {
		t.Fatalf("long utterance ended at %d samples", len(long))
	}
	// A stopped recorder can drain more samples than the worker can take.
	prefix := len(d.classicScorer().classic.prefix)
	d.recordTail = make([]byte, 2*(classicMaxSamples-len(long)+1))
	binary.LittleEndian.PutUint16(d.recordTail[len(d.recordTail)-4:], 7)
	binary.LittleEndian.PutUint16(d.recordTail[len(d.recordTail)-2:], 8)
	turn, err = d.PrepareTurnInput(long)
	want := fmt.Sprintf("%d:%d:6:7", prefix, classicMaxSamples-prefix)
	if err != nil || turn.Transcript != want {
		t.Fatalf("finish long utterance: %q, %v; want %q", turn.Transcript, err, want)
	}
	next := newClassicTestDialog(t, path)
	commit, err := next.PrepareInputReplacement(d)
	if err != nil {
		t.Fatal(err)
	}
	commit()
	_ = d.Close()
	d = next
	if d.classicScorer().cmd != worker {
		t.Fatal("preloaded worker was not transferred")
	}
	d.ResetVAD()
	if _, err := d.ProcessVADFrame(constantFrame(512, -1)); err == nil {
		t.Fatal("truncated score accepted")
	}
	if err := d.PrepareInput(); err != nil {
		t.Fatal(err)
	}
	if d.classicScorer().cmd == worker {
		t.Fatal("broken pipes reused")
	}
	// Different model paths need a new worker, but a failed reload must
	// leave the original scorer usable.
	bad := newClassicTestDialog(t, path)
	bad.classicScorer().helperPath += ".missing"
	if _, err := bad.PrepareInputReplacement(d); err == nil {
		t.Fatal("missing replacement accepted")
	}
	if err := d.PrepareInput(); err != nil {
		t.Fatalf("restart after rollback: %v", err)
	}
}

func TestClassicSpeechReloadAfterWorkerExit(t *testing.T) {
	path := writeClassicSpeechPeer(t)
	d := newClassicTestDialog(t, path)
	if err := d.PrepareInput(); err != nil {
		t.Fatal(err)
	}
	// A worker that died between requests no longer owns the model slot.
	old := d.classicScorer()
	if _, err := old.stdin.Write([]byte{'X'}); err != nil {
		t.Fatal(err)
	}
	select {
	case <-old.exited:
	case <-time.After(3 * time.Second):
		t.Fatal("previous worker did not exit")
	}
	replacement := newClassicTestDialog(t, path)
	commit, err := replacement.PrepareInputReplacement(d)
	if err != nil {
		t.Fatalf("replace failed worker: %v", err)
	}
	commit()
	if _, err := replacement.ProcessVADFrame(constantFrame(512, 1)); err != nil || !replacement.VADSpeaking() {
		t.Fatalf("replacement did not score speech: %v", err)
	}
}
