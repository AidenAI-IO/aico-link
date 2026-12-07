package agent

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestSmartTurnWarmRestartsExitedHelper(t *testing.T) {
	path := filepath.Join(t.TempDir(), "helper")
	script := `#!/bin/sh
printf 'READY 64000\n'
while command=$(dd bs=1 count=1 2>/dev/null) && [ -n "$command" ]; do
    case "$command" in
        T) head -c 6 >/dev/null; printf 'P 0.75\n' ;;
        X|Q) exit 0 ;;
    esac
done
`
	if err := os.WriteFile(path, []byte(script), 0755); err != nil {
		t.Fatal(err)
	}
	detector := NewHelperTurnDetector("", path)
	t.Cleanup(func() { _ = detector.Close() })
	if _, err := detector.Predict([]int16{1}); err != nil {
		t.Fatal(err)
	}
	old, waitErr := detector.cmd, detector.waitErr
	if _, err := detector.stdin.Write([]byte{'X'}); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-waitErr:
		// Leave the exit result for the detector to observe, even on failure.
		waitErr <- err
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("idle helper did not exit")
	}

	detector.WarmAsync()
	deadline := time.Now().Add(3 * time.Second)
	for {
		detector.mu.Lock()
		restarted := detector.cmd != nil && detector.cmd != old
		detector.mu.Unlock()
		if restarted {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("warmup did not replace the exited helper")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if prob, err := detector.Predict([]int16{1}); err != nil || prob != .75 {
		t.Fatalf("prediction with replacement helper = %v, %v", prob, err)
	}
}

func TestVoiceHelperCloseCancelsPendingPreload(t *testing.T) {
	for _, backend := range []string{"VAD", "SmartTurn"} {
		t.Run(backend, func(t *testing.T) {
			dir := t.TempDir()
			helper := filepath.Join(dir, "helper")
			started := filepath.Join(dir, "started")
			// Signal that startup has entered the helper, then block before READY.
			script := "#!/bin/sh\n: > \"$2\"\nexec cat >/dev/null\n"
			if err := os.WriteFile(helper, []byte(script), 0755); err != nil {
				t.Fatal(err)
			}
			var closeHelper func() error
			var tryInference func() error
			if backend == "VAD" {
				scorer := newHelperVADScorer("rknn", started, helper)
				closeHelper = scorer.Close
				tryInference = func() error { _, err := scorer.Score([]int16{1}); return err }
				go func() { _ = scorer.warm() }()
			} else {
				detector := NewHelperTurnDetector(started, helper)
				closeHelper = detector.Close
				tryInference = func() error { _, err := detector.Predict([]int16{1}); return err }
				detector.WarmAsync()
			}
			t.Cleanup(func() { _ = closeHelper() })
			deadline := time.Now().Add(3 * time.Second)
			for {
				if _, err := os.Stat(started); err == nil {
					break
				}
				if time.Now().After(deadline) {
					t.Fatal("helper did not begin loading")
				}
				time.Sleep(10 * time.Millisecond)
			}
			done := make(chan error, 1)
			go func() { done <- closeHelper() }()
			select {
			case err := <-done:
				if err != nil {
					t.Fatal(err)
				}
			case <-time.After(3 * time.Second):
				t.Fatal("close did not cancel model loading")
			}
			if err := tryInference(); err == nil {
				t.Fatal("closed helper restarted")
			}
		})
	}
}
