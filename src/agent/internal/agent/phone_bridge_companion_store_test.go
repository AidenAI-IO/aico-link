package agent

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"testing/synctest"
	"time"
)

func TestCompanionFactsSurviveAgentRestart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "phone-bridge", "companion.json")
	bridge := newPhoneBridgeForTest()
	defer bridge.queue.Stop()
	if err := bridge.UseCompanionFactsFile(path); err != nil {
		t.Fatal(err)
	}
	bridge.mu.Lock()
	bridge.phoneID = "phone-a"
	bridge.mu.Unlock()
	bridge.handleEnvironmentEvent(BridgeCommandResponse{ID: "phone_environment", Method: "phone_environment",
		Data: json.RawMessage(`{"platform":"ios","time_zone":"Asia/Shanghai","connected_apps":["calendar","health"]}`)})
	bridge.WaitCompanionFactsSaved()

	restarted := newPhoneBridgeForTest()
	defer restarted.queue.Stop()
	if err := restarted.UseCompanionFactsFile(path); err != nil {
		t.Fatal(err)
	}
	facts := restarted.CompanionAppFacts()
	if !facts.Known || !slices.Equal(facts.ConnectedApps, []string{"calendar", "health"}) || facts.TimeZone != "Asia/Shanghai" {
		t.Fatalf("restored facts = %#v", facts)
	}
	// The restored facts still belong to the phone that reported them.
	restarted.noteHTTPPollState("ios", "phone-a", "background", "true", "")
	if !restarted.CompanionAppFacts().Known {
		t.Fatal("a poll from the same phone lost its report")
	}
	restarted.noteHTTPPollState("ios", "phone-b", "background", "true", "")
	restarted.WaitCompanionFactsSaved()
	if restarted.CompanionAppFacts().Known {
		t.Fatal("facts restored for phone-a applied to phone-b")
	}
}

func TestCompanionFactsClearIsPersisted(t *testing.T) {
	path := filepath.Join(t.TempDir(), "companion.json")
	bridge := newPhoneBridgeForTest()
	defer bridge.queue.Stop()
	if err := bridge.UseCompanionFactsFile(path); err != nil {
		t.Fatal(err)
	}
	bridge.handleEnvironmentEvent(BridgeCommandResponse{ID: "phone_environment", Method: "phone_environment",
		Data: json.RawMessage(`{"platform":"ios","connected_apps":["location"]}`)})
	bridge.mu.Lock()
	bridge.applyHIDConnectionStateLocked(true, true)
	bridge.applyHIDConnectionStateLocked(false, true)
	bridge.mu.Unlock()
	bridge.WaitCompanionFactsSaved()

	restarted := newPhoneBridgeForTest()
	defer restarted.queue.Stop()
	if err := restarted.UseCompanionFactsFile(path); err != nil {
		t.Fatal(err)
	}
	if restarted.CompanionAppFacts().Known {
		t.Fatal("a cleared companion report came back after restart")
	}
}

func TestHandoffResetForgetsLiveCompanionFactsAndPendingSaves(t *testing.T) {
	configDir := t.TempDir()
	path := filepath.Join(configDir, "phone-bridge", "companion.json")
	bridge := newPhoneBridgeForTest()
	defer bridge.queue.Stop()
	if err := bridge.UseCompanionFactsFile(path); err != nil {
		t.Fatal(err)
	}
	bridge.mu.Lock()
	bridge.phoneID = "phone-a"
	bridge.mu.Unlock()
	// The report's save may still be pending when the reset runs.
	bridge.handleEnvironmentEvent(BridgeCommandResponse{ID: "phone_environment", Method: "phone_environment",
		Data: json.RawMessage(`{"platform":"ios","time_zone":"Asia/Shanghai","connected_apps":["calendar"]}`)})
	runtime := &Runtime{config: Config{ConfigDir: configDir}, phoneBridge: bridge}
	if err := runtime.clearHandoffSidecars(); err != nil {
		t.Fatal(err)
	}
	bridge.WaitCompanionFactsSaved()
	if facts := bridge.CompanionAppFacts(); facts.Known || len(facts.ConnectedApps) != 0 {
		t.Fatalf("live facts after reset = %#v", facts)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("companion facts file after reset: %v", err)
	}
	restarted := newPhoneBridgeForTest()
	defer restarted.queue.Stop()
	if err := restarted.UseCompanionFactsFile(path); err != nil {
		t.Fatal(err)
	}
	if restarted.CompanionAppFacts().Known {
		t.Fatal("previous phone's facts came back after the reset")
	}
}

func TestCompanionFactsRetryFailedReset(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		root := filepath.Join(t.TempDir(), "config")
		dir := filepath.Join(root, "phone-bridge")
		path := filepath.Join(dir, "companion.json")
		bridge := newPhoneBridgeForTest()
		defer bridge.queue.Stop()
		if err := bridge.UseCompanionFactsFile(path); err != nil {
			t.Fatal(err)
		}
		// A file in the path blocks cleanup until the saved directory returns.
		if err := os.WriteFile(root, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := bridge.ResetCompanionFacts(dir); err == nil {
			t.Fatal("reset succeeded with inaccessible storage")
		}
		if err := os.Remove(root); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(`{"known":true}`), 0o600); err != nil {
			t.Fatal(err)
		}
		time.Sleep(2 * companionFactsRetryDelay)
		synctest.Wait()
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Fatalf("old companion report survived reset retry: %v", err)
		}
	})
}

func TestCompanionFactsWithoutAPhoneIDAreNotServedToAPhoneThatAssociatesLater(t *testing.T) {
	bridge := newPhoneBridgeForTest()
	defer bridge.queue.Stop()
	bridge.handleEnvironmentEvent(BridgeCommandResponse{ID: "phone_environment", Method: "phone_environment",
		Data: json.RawMessage(`{"platform":"ios","time_zone":"Asia/Shanghai","connected_apps":["calendar"]}`)})
	if !bridge.CompanionAppFacts().Known {
		t.Fatal("report without a phone id was not recorded")
	}
	bridge.mu.Lock()
	bridge.forgetOtherPhoneCompanionFactsLocked("phone-b")
	bridge.mu.Unlock()
	if facts := bridge.CompanionAppFacts(); facts.Known || facts.TimeZone != "" {
		t.Fatalf("unowned facts served to phone-b: %#v", facts)
	}
}

func TestCompanionFactsRetryAFailedWrite(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "phone-bridge", "companion.json")
	bridge := newPhoneBridgeForTest()
	defer bridge.queue.Stop()
	if err := bridge.UseCompanionFactsFile(path); err != nil {
		t.Fatal(err)
	}
	bridge.companionStore.retryDelay = 10 * time.Millisecond
	// A file where the directory should be makes every write fail.
	if err := os.WriteFile(filepath.Join(dir, "phone-bridge"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	bridge.handleEnvironmentEvent(BridgeCommandResponse{ID: "phone_environment", Method: "phone_environment",
		Data: json.RawMessage(`{"platform":"ios","connected_apps":["calendar"]}`)})
	bridge.WaitCompanionFactsSaved()
	if err := os.Remove(filepath.Join(dir, "phone-bridge")); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(2 * time.Second)
	for {
		restarted := newPhoneBridgeForTest()
		err := restarted.UseCompanionFactsFile(path)
		known := restarted.CompanionAppFacts().Known
		restarted.queue.Stop()
		if err == nil && known {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("failed write was never retried (err=%v)", err)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestHandoffResetSucceedsWhileCompanionFactsAreBeingSaved(t *testing.T) {
	for range 100 {
		configDir := t.TempDir()
		bridge := newPhoneBridgeForTest()
		if err := bridge.UseCompanionFactsFile(filepath.Join(configDir, "phone-bridge", "companion.json")); err != nil {
			t.Fatal(err)
		}
		stop := make(chan struct{})
		reporting := make(chan struct{})
		go func() {
			defer close(reporting)
			for {
				select {
				case <-stop:
					return
				default:
				}
				bridge.handleEnvironmentEvent(BridgeCommandResponse{ID: "phone_environment", Method: "phone_environment",
					Data: json.RawMessage(`{"platform":"ios","connected_apps":["calendar"]}`)})
			}
		}()
		runtime := &Runtime{config: Config{ConfigDir: configDir}, phoneBridge: bridge}
		err := runtime.clearHandoffSidecars()
		close(stop)
		<-reporting
		bridge.WaitCompanionFactsSaved()
		if err != nil {
			bridge.queue.Stop()
			t.Fatalf("reset failed while facts were being saved: %v", err)
		}
		// Reports keep arriving after the reset, so the file may hold them;
		// it must hold exactly what memory holds.
		live := bridge.CompanionAppFacts()
		bridge.queue.Stop()
		restored := newPhoneBridgeForTest()
		if err := restored.UseCompanionFactsFile(filepath.Join(configDir, "phone-bridge", "companion.json")); err != nil {
			t.Fatal(err)
		}
		saved := restored.CompanionAppFacts()
		restored.queue.Stop()
		if saved.Known != live.Known || !slices.Equal(saved.ConnectedApps, live.ConnectedApps) {
			t.Fatalf("saved facts %#v differ from live facts %#v", saved, live)
		}
	}
}

func TestCompanionFactsReplaceAnUnreadableFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "companion.json")
	if err := os.WriteFile(path, []byte("{broken"), 0o600); err != nil {
		t.Fatal(err)
	}
	bridge := newPhoneBridgeForTest()
	defer bridge.queue.Stop()
	if err := bridge.UseCompanionFactsFile(path); err == nil {
		t.Fatal("malformed facts restored without an error")
	}
	bridge.handleEnvironmentEvent(BridgeCommandResponse{ID: "phone_environment", Method: "phone_environment",
		Data: json.RawMessage(`{"platform":"ios","connected_apps":["calendar"]}`)})
	bridge.WaitCompanionFactsSaved()
	restarted := newPhoneBridgeForTest()
	defer restarted.queue.Stop()
	if err := restarted.UseCompanionFactsFile(path); err != nil || !restarted.CompanionAppFacts().Known {
		t.Fatalf("the next report did not replace the malformed file: %v", err)
	}
}

func TestCompanionFactsAreCurrentOnlyAfterTheConnectionReports(t *testing.T) {
	bridge := newPhoneBridgeForTest()
	defer bridge.queue.Stop()
	report := func() {
		bridge.handleEnvironmentEvent(BridgeCommandResponse{ID: "phone_environment", Method: "phone_environment",
			Data: json.RawMessage(`{"platform":"ios","connected_apps":["calendar"]}`)})
	}
	if bridge.CompanionAppFacts().Current {
		t.Fatal("facts current before any report")
	}
	report()
	if !bridge.CompanionAppFacts().Current {
		t.Fatal("facts not current after a report")
	}
	// As HandleWebSocket does for a new connection of the same phone.
	bridge.mu.Lock()
	bridge.connected, bridge.environment = true, nil
	bridge.mu.Unlock()
	if facts := bridge.CompanionAppFacts(); !facts.Known || facts.Current {
		t.Fatalf("facts after a reconnect = %+v, want the old list marked as not current", facts)
	}
	changes := make(chan struct{}, 1)
	bridge.OnAvailabilityChange(func() { changes <- struct{}{} })
	report()
	if !bridge.CompanionAppFacts().Current {
		t.Fatal("facts not current after the new connection reported")
	}
	select {
	case <-changes:
	case <-time.After(time.Second):
		t.Fatal("the report did not retry held notifications")
	}
}
