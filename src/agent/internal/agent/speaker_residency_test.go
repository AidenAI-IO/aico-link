package agent

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestSpeakerHelperReusesProcessAndExitsOnClose(t *testing.T) {
	dir := t.TempDir()
	exe := filepath.Join(dir, "speaker-helper")
	script := `#!/bin/sh
printf 'READY\n'
count=0
while IFS= read -r request; do
    [ "$request" = Iping ] || exit 1
    count=$((count+1))
    printf '%s' "$count"
done
printf '%s\n' "$count" > "$2"
`
	if err := os.WriteFile(exe, []byte(script), 0755); err != nil {
		t.Fatal(err)
	}
	result := filepath.Join(dir, "completed")
	helper, err := startSpeakerHelper(t.Context(), exe, result)
	if err != nil {
		t.Fatal(err)
	}
	defer helper.close()
	for _, want := range [][]byte{[]byte("1"), []byte("2")} {
		got, err := helper.infer(t.Context(), []byte("ping\n"), len(want))
		if err != nil || !bytes.Equal(got, want) {
			t.Fatalf("infer = %q, %v, want %q", got, err, want)
		}
	}
	helper.close()
	if count, err := os.ReadFile(result); err != nil || string(count) != "2\n" {
		t.Fatalf("helper did not finish both requests before exit: %q, %v", count, err)
	}
}

func writeSpeakerTestTool(t *testing.T, dir, name, script string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), []byte("#!/bin/sh\n"+script), 0755); err != nil {
		t.Fatal(err)
	}
}

func waitForSpeakerTestFile(t *testing.T, path string) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for {
		if _, err := os.Stat(path); err == nil {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("helper did not create %s", path)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestSpeakerResidencyCloseInterruptsPreload(t *testing.T) {
	dir := t.TempDir()
	writeSpeakerTestTool(t, dir, "speaker_verify_rknn", "touch \"$2\"\nexec cat\n")
	writeSpeakerTestTool(t, dir, "speaker_verify_tail", "touch \"$2\"\nexit 1\n")
	var models speakerResidency
	t.Cleanup(models.close)
	if err := models.lock(t.Context()); err != nil {
		t.Fatal(err)
	}
	started := make(chan bool, 1)
	go func() {
		defer models.unlock()
		started <- models.helpers.warm(models.stopping, NewNativeSpeakerEmbedder(dir, dir))
	}()
	waitForSpeakerTestFile(t, filepath.Join(dir, "eres2net_backbone_rv1106_mmse.rknn"))
	closed := make(chan struct{})
	go func() {
		models.close()
		close(closed)
	}()
	select {
	case <-closed:
	case <-time.After(3 * time.Second):
		t.Fatal("shutdown waited for the helper readiness timeout")
	}
	if <-started {
		t.Fatal("canceled preload succeeded")
	}
	if _, err := os.Stat(filepath.Join(dir, "eres2net_tail.f32")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("tail started during shutdown: %v", err)
	}
}

func TestSpeakerResidencyCloseInterruptsInference(t *testing.T) {
	for _, stage := range []string{"fbank", "write", "read"} {
		t.Run(stage, func(t *testing.T) {
			dir := t.TempDir()
			marker := filepath.Join(dir, "stalled")
			t.Setenv("SPEAKER_TEST_MARKER", marker)
			stall := "touch \"$SPEAKER_TEST_MARKER\"\nexec sleep 60\n"
			fbank := "dd if=/dev/zero of=\"$2\" bs=64000 count=1 2>/dev/null\n"
			tail := "printf 'READY\\n'\n"
			switch stage {
			case "fbank":
				fbank = stall
				tail += "exec cat >/dev/null\n"
			case "write":
				tail += "head -c 1 >/dev/null\n" + stall
			case "read":
				tail += "head -c 512001 >/dev/null\n" + stall
			}
			writeSpeakerTestTool(t, dir, "speaker_verify_fbank", fbank)
			writeSpeakerTestTool(t, dir, "speaker_verify_rknn", "printf 'READY\\n'\nhead -c 64001 >/dev/null\ndd if=/dev/zero bs=512000 count=1 2>/dev/null\nexec cat >/dev/null\n")
			writeSpeakerTestTool(t, dir, "speaker_verify_tail", tail)

			runtime := &Runtime{}
			models := &runtime.speakerModels
			t.Cleanup(runtime.StopSpeakerModels)
			if err := models.lock(t.Context()); err != nil {
				t.Fatal(err)
			}
			embedder := NewNativeSpeakerEmbedder(dir, dir)
			if !models.helpers.warm(models.stopping, embedder) {
				models.unlock()
				t.Fatal("could not start speaker test helpers")
			}
			backbone, tailHelper := models.helpers.backbone, models.helpers.tail
			inference := make(chan error, 1)
			go func() {
				defer models.unlock()
				_, err := embedder.embed(t.Context(), models.stopping, []int16{32767}, &models.helpers)
				inference <- err
			}()
			waitForSpeakerTestFile(t, marker)
			closed := make(chan struct{})
			go func() {
				runtime.StopSpeakerModels()
				close(closed)
			}()
			select {
			case <-closed:
			case <-time.After(3 * time.Second):
				t.Fatal("shutdown waited for stalled speaker inference")
			}
			if err := <-inference; !errors.Is(err, context.Canceled) {
				t.Fatalf("inference returned %v, want context cancellation", err)
			}
			for _, helper := range []*speakerHelper{backbone, tailHelper} {
				select {
				case <-helper.done:
				default:
					t.Fatal("shutdown returned before reaping the helper")
				}
			}
		})
	}
}

func TestSpeakerVerificationFallsBackWhenServingTailCannotStart(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("SPEAKER_TEST_DIR", dir)
	writeSpeakerTestTool(t, dir, "speaker_verify_fbank", "touch \"$2\"\n")
	writeSpeakerTestTool(t, dir, "speaker_verify_rknn", `if [ "$1" = --serve ]; then
    echo attempt >> "$SPEAKER_TEST_DIR/starts"
    printf 'READY\n'
    cat >/dev/null
    touch "$SPEAKER_TEST_DIR/released"
else
    [ -f "$SPEAKER_TEST_DIR/released" ] || exit 1
    touch "$3"
fi
`)
	writeSpeakerTestTool(t, dir, "speaker_verify_tail", `if [ "$1" = --serve ]; then exit 1; fi
{ printf '\000\000\200\077'; dd if=/dev/zero bs=2044 count=1 2>/dev/null; } > "$3"
`)
	enabled := true
	cfg := Config{InputMode: "stt", VoiceSpeakerGateEnabled: &enabled, VoiceSpeakerModelDir: dir, VoiceSpeakerStoreDir: dir}
	r := &Runtime{config: cfg}
	t.Cleanup(r.speakerModels.close)
	r.speakerModels.classicAvailable.Store(true)
	// Use fixture binaries for the active packaged helper pair.
	embedder := NewNativeSpeakerEmbedder(dir, dir)
	r.speakerModels.embedder = embedder
	gate := r.NewSpeakerGate(cfg)
	gate.Embedder = runtimeSpeakerEmbedder{runtime: r, fallback: embedder}
	owner := make([]float32, speakerEmbeddingDim)
	owner[0] = 1
	if err := gate.Store.Save(speakerOwnerProfileID, owner); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		if decision := gate.AllowUtterance([]int16{32767}); decision.Reason != "matched" {
			t.Fatalf("one-shot verification %d: %#v", i+1, decision)
		}
	}
	if starts, err := os.ReadFile(filepath.Join(dir, "starts")); err != nil || string(starts) != "attempt\n" {
		t.Fatalf("startup retried before backoff elapsed: %q, %v", starts, err)
	}
}

func TestSpeakerOneShotEnrollmentStopsAfterCanceledStage(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("SPEAKER_TEST_DIR", dir)
	writeSpeakerTestTool(t, dir, "speaker_verify_fbank", `touch "$SPEAKER_TEST_DIR/fbank-started"
while [ ! -e "$SPEAKER_TEST_DIR/fbank-finish" ]; do sleep 0.02; done
`)
	writeSpeakerTestTool(t, dir, "speaker_verify_rknn", "touch \"$SPEAKER_TEST_DIR/rknn-started\"\n")
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	release := filepath.Join(dir, "fbank-finish")
	defer func() { _ = os.WriteFile(release, nil, 0600) }()
	pcm := make([]int16, speakerWindowSamples)
	for i := range pcm {
		pcm[i] = 4096
	}
	done := make(chan error, 1)
	go func() {
		_, err := NewNativeSpeakerEmbedder(dir, dir).embedContext(ctx, pcm)
		done <- err
	}()
	waitForSpeakerTestFile(t, filepath.Join(dir, "fbank-started"))
	cancel()
	if err := os.WriteFile(release, nil, 0600); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("enrollment returned %v, want context cancellation", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("canceled enrollment did not finish")
	}
	if _, err := os.Stat(filepath.Join(dir, "rknn-started")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("RKNN started for a canceled enrollment: %v", err)
	}
}

type speakerUploadEOF struct{ reached chan struct{} }

func (e speakerUploadEOF) Read([]byte) (int, error) {
	close(e.reached)
	return 0, io.EOF
}

func TestSpeakerEnrollmentSharesSlotAndCancelsWhileModelInUse(t *testing.T) {
	for _, stop := range []string{"disconnect", "shutdown"} {
		t.Run(stop, func(t *testing.T) {
			runtime := &Runtime{config: Config{VoiceSpeakerStoreDir: t.TempDir()}}
			server := &Server{runtime: runtime}
			if err := runtime.speakerModels.lock(t.Context()); err != nil {
				t.Fatal(err)
			}
			defer runtime.speakerModels.unlock()

			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			uploadRead := make(chan struct{})
			pcm := bytes.Repeat([]byte{0, 16}, speakerEnrollSamples)
			body := io.MultiReader(bytes.NewReader(pcm), speakerUploadEOF{uploadRead})
			req := httptest.NewRequestWithContext(ctx, http.MethodPost, "/api/speaker/enroll", body)
			done := make(chan int, 1)
			go func() {
				rec := httptest.NewRecorder()
				server.handleSpeakerAPI(rec, req)
				done <- rec.Code
			}()
			select {
			case <-uploadRead:
			case <-time.After(3 * time.Second):
				t.Fatal("enrollment did not read its upload")
			}

			rec := httptest.NewRecorder()
			server.handleSpeakerAPI(rec, httptest.NewRequest(http.MethodPost, "/api/speaker/enroll/capture", nil))
			if rec.Code != http.StatusConflict {
				t.Fatalf("second enrollment got HTTP %d, want 409", rec.Code)
			}

			want := http.StatusRequestTimeout
			if stop == "shutdown" {
				server.Close()
				want = http.StatusServiceUnavailable
			} else {
				cancel()
			}
			select {
			case got := <-done:
				if got != want {
					t.Fatalf("canceled enrollment got HTTP %d, want %d", got, want)
				}
			case <-time.After(3 * time.Second):
				t.Fatal("canceled enrollment did not return while the model was still in use")
			}

			if stop == "disconnect" {
				// An empty upload reaches validation only if it gets the freed slot.
				rec := httptest.NewRecorder()
				server.handleSpeakerAPI(rec, httptest.NewRequest(http.MethodPost, "/api/speaker/enroll", nil))
				if rec.Code != http.StatusBadRequest {
					t.Fatalf("retry got HTTP %d, want 400 for the empty upload", rec.Code)
				}
			}
		})
	}
}
