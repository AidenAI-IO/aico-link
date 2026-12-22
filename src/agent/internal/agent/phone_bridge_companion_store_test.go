package agent

import (
	"encoding/json"
	"path/filepath"
	"slices"
	"testing"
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
	restarted.mu.Lock()
	restarted.forgetOtherPhoneCompanionFactsLocked("phone-b")
	restarted.mu.Unlock()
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
