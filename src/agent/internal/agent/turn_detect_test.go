package agent

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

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
