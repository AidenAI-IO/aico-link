package agent

import (
	"bytes"
	"context"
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
	helper, err := startSpeakerHelper(exe, result)
	if err != nil {
		t.Fatal(err)
	}
	defer helper.close()
	for _, want := range [][]byte{[]byte("1"), []byte("2")} {
		got, err := helper.infer([]byte("ping\n"), len(want))
		if err != nil || !bytes.Equal(got, want) {
			t.Fatalf("infer = %q, %v, want %q", got, err, want)
		}
	}
	helper.close()
	if count, err := os.ReadFile(result); err != nil || string(count) != "2\n" {
		t.Fatalf("helper did not finish both requests before exit: %q, %v", count, err)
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
