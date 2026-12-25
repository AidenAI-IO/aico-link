package main

import (
	"bufio"
	"context"
	"os"
	"os/exec"
	"strings"
	"time"

	"aico-agent/internal/agent"
	"aico-agent/internal/configweb"
	"aico-agent/internal/logging"
	"aico-agent/internal/mcu"
)

func startIdleSleep(cfg agent.Config, server *agent.Server) func() {
	set, enabled := envTruthy("AICO_AUTO_DEEP_SLEEP")
	if (set && !enabled) || cfg.EnvironmentBridge.Enabled || cfg.Benchmark.Token != "" ||
		resolveMCUServiceSocket() != mcu.DefaultSocket || !strings.HasPrefix(readDeviceTreeModel(), "Aico Link SCH") {
		return func() {}
	}
	// Both board revisions share a DTS (including the v1 model string).
	// Require the kernel wake IRQ AND a v2-only MCU capability below.
	interrupts, err := os.ReadFile("/proc/interrupts")
	if err != nil || !strings.Contains(string(interrupts), "mcu-wake") {
		logging.Warnf("agent", "sleep", "Automatic deep sleep disabled: no MCU wake IRQ")
		return func() {}
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		client := mcu.Client{}
		watchIdle(ctx, server.CanDeepSleep, func(awakeSince time.Time) {
			stillIdle := func(now time.Time) bool { return server.CanDeepSleep(now, awakeSince) }
			state, err := client.GetState(ctx)
			if err != nil || state == nil || state.RVState != "ready" || !state.ChargingSupported {
				return
			}
			if !server.WakeTimerReady(ctx) || ctx.Err() != nil {
				return
			}
			// Never wait for a network the board didn't have before sleep.
			wifi := func() bool { return configweb.WiFiReady("wlan0") }
			hadWiFi := wifi()
			if hadWiFi {
				resume := server.BeginWiFiSuspend()
				defer resume()
			}
			// Publish the wait before rechecking idle. Both use the session
			// claim lock: an earlier claim vetoes suspend, a later one waits.
			if !stillIdle(time.Now()) {
				return
			}
			logging.Infof("agent", "sleep", "Idle; requesting deep sleep")
			if err := requestIdleSleep(ctx, stillIdle); err != nil && ctx.Err() == nil {
				logging.Warnf("agent", "sleep", "Deep sleep failed: %v", err)
			}
			if hadWiFi {
				waitForWiFi(ctx, wifi)
			}
		})
	}()
	return func() {
		cancel()
		<-done
	}
}

const resumeWiFiTimeout = 5 * time.Second

func waitForWiFi(ctx context.Context, ready func() bool) {
	start := time.Now()
	timeout := time.NewTimer(resumeWiFiTimeout)
	defer timeout.Stop()
	tick := time.NewTicker(100 * time.Millisecond)
	defer tick.Stop()
	for !ready() {
		select {
		case <-ctx.Done():
			return
		case <-timeout.C:
			logging.Warnf("agent", "sleep", "Wi-Fi still unavailable after %s; releasing voice activation", resumeWiFiTimeout)
			return
		case <-tick.C:
		}
	}
	logging.Infof("agent", "sleep", "Wi-Fi ready after %s", time.Since(start).Round(time.Millisecond))
}

func watchIdle(ctx context.Context, idle func(now, awakeSince time.Time) bool, attempt func(time.Time)) {
	// Re-evaluate the live timeout rather than sleeping through a change
	// that shortens it. The same cutoff covers startup, resume and work.
	awakeSince := time.Now()
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
			if idle(time.Now(), awakeSince) {
				attempt(awakeSince)
				awakeSince = time.Now()
			}
		}
	}
}

// The power worker can spend seconds syncing and disconnecting Wi-Fi.
// Recheck after its MCU grant, just before the kernel wakeup-count write.
func requestIdleSleep(ctx context.Context, idle func(time.Time) bool) error {
	cmd := exec.CommandContext(ctx, "/usr/bin/aico-power", "deep-sleep", "--agent-idle")
	cmd.Stderr = os.Stderr
	in, err := cmd.StdinPipe()
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	lines := bufio.NewScanner(out)
	for lines.Scan() {
		if lines.Text() == "confirm-idle" {
			if idle(time.Now()) && ctx.Err() == nil {
				_, _ = in.Write([]byte("1"))
			}
			_ = in.Close()
		}
	}
	return cmd.Wait()
}
