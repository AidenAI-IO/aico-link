package main

import (
	"context"
	"testing"
	"testing/synctest"
	"time"
)

func TestResumeWiFiWait(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		for _, tc := range []struct {
			readyAfter time.Duration
			want       time.Duration
		}{
			{0, 0},
			{1800 * time.Millisecond, 1800 * time.Millisecond},
			{time.Minute, resumeWiFiTimeout},
		} {
			start := time.Now()
			waitForWiFi(t.Context(), func() bool { return time.Since(start) >= tc.readyAfter })
			if got := time.Since(start); got != tc.want {
				t.Fatalf("Wi-Fi ready after %v: waited %v, want %v", tc.readyAfter, got, tc.want)
			}
		}
	})
}

func TestUserAgentIdleSleepStartupAndResume(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Minute)
		defer cancel()
		start := time.Now()
		var attempts []time.Duration
		watchIdle(ctx, func(now, awakeSince time.Time) bool {
			return now.Sub(awakeSince) > 2*time.Minute
		}, func(awakeSince time.Time) {
			attempts = append(attempts, time.Since(start))
			time.Sleep(5 * time.Minute)
		})
		if len(attempts) != 2 || attempts[0] <= 2*time.Minute || attempts[1]-attempts[0] <= 7*time.Minute {
			t.Fatalf("expected a fresh idle window after startup and resume, attempts at %v", attempts)
		}
	})
}
