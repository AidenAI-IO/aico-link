package agent

import (
	"aico-agent/internal/ble"
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

func TestPhoneBridgeHIDMonitorRecoversFromUnknown(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var connected, known atomic.Bool
		bridge := &PhoneBridge{
			hidMonitorEnabled:  true,
			hidConnectionState: func() (bool, bool) { return connected.Load(), known.Load() },
		}
		defer bridge.Close()
		var notifications atomic.Int32
		bridge.SetEnvironmentObserver(func(*PhoneEnvironment) { notifications.Add(1) })
		synctest.Wait()
		check := func(want int32) {
			t.Helper()
			time.Sleep(phoneBridgeHIDConnectionPollInterval)
			synctest.Wait()
			if got := notifications.Load(); got != want {
				t.Fatalf("connected=%t known=%t: got %d notifications, want %d", connected.Load(), known.Load(), got, want)
			}
		}
		check(1) // only the initial observer callback
		known.Store(true)
		check(2) // explicit detach ends the phone-ID fallback
		connected.Store(true)
		check(3)
		check(3) // unchanged
		connected.Store(false)
		check(4)
	})
}

func TestPhoneBridgeUpdateStateDoesNotExposeUnknownValues(t *testing.T) {
	bridge := newPhoneBridgeForTest()
	defer bridge.queue.Stop()

	state := bridge.UpdateState()
	for _, key := range []string{"app_connected", "app_pip_enabled", "app_fgs_enabled"} {
		if got := state[key]; got != "false" {
			t.Errorf("%s = %q, want false", key, got)
		}
	}
	for _, key := range []string{"app_state", "app_platform", "app_connected_apps", "app_time_zone"} {
		if got := state[key]; got != "" {
			t.Errorf("%s = %q, want empty", key, got)
		}
	}
	for key, value := range state {
		if value == "unknown" {
			t.Errorf("%s exposes unknown value", key)
		}
	}
}

func TestPhoneBridgeUsesConfiguredPlatformUntilAppReportsOne(t *testing.T) {
	bridge := newPhoneBridgeForTest()
	defer bridge.queue.Stop()

	bridge.SetConfiguredPlatform("ios")
	if got := bridge.getStatus().Platform; got != "ios" {
		t.Fatalf("configured platform = %q, want ios", got)
	}

	bridge.mu.Lock()
	bridge.platform = "android"
	bridge.mu.Unlock()
	if got := bridge.getStatus().Platform; got != "android" {
		t.Fatalf("reported platform = %q, want android", got)
	}
}

func TestPhoneBridgeBLECapabilitiesCachesConcurrentStatusRequests(t *testing.T) {
	bridge := newPhoneBridgeForTest()
	defer bridge.queue.Stop()
	var calls atomic.Int32
	bridge.bleStatus = func(context.Context) (ble.RuntimeStatus, error) {
		calls.Add(1)
		time.Sleep(10 * time.Millisecond)
		return ble.RuntimeStatus{
			BackendAvailable: true,
			Connected:        true,
			WakeSubscriber:   true,
		}, nil
	}

	var wg sync.WaitGroup
	for range 20 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if got := bridge.bleCapabilities(context.Background()); !got.Wake {
				t.Errorf("cached capabilities = %#v, want Wake", got)
			}
		}()
	}
	wg.Wait()
	if got := calls.Load(); got != 1 {
		t.Fatalf("concurrent BLE status calls = %d, want 1", got)
	}

	bridge.bleCapabilityMu.Lock()
	bridge.bleCapabilityAt = time.Now().Add(-phoneBridgeBLECacheTTL - time.Millisecond)
	bridge.bleCapabilityMu.Unlock()
	if got := bridge.bleCapabilities(context.Background()); !got.Wake {
		t.Fatalf("refreshed capabilities = %#v, want Wake", got)
	}
	if got := calls.Load(); got != 2 {
		t.Fatalf("BLE status calls after expiry = %d, want 2", got)
	}
}

func TestPhoneBridgeBLECapabilitiesDoesNotCacheCallerTimeout(t *testing.T) {
	bridge := newPhoneBridgeForTest()
	defer bridge.queue.Stop()
	available := ble.RuntimeStatus{BackendAvailable: true, Connected: true, WakeSubscriber: true}
	bridge.bleStatus = func(ctx context.Context) (ble.RuntimeStatus, error) {
		if _, ok := ctx.Deadline(); ok {
			<-ctx.Done()
			return ble.RuntimeStatus{}, ctx.Err()
		}
		return available, nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Millisecond)
	defer cancel()
	if got := bridge.bleCapabilities(ctx); got.Wake {
		t.Fatalf("timed-out capabilities = %#v, want none", got)
	}
	if got := bridge.bleCapabilities(context.Background()); !got.Wake {
		t.Fatalf("capabilities after a caller timeout = %#v, want Wake", got)
	}
}

func TestPhoneBridgeBLECapabilitiesCachesServiceFailure(t *testing.T) {
	bridge := newPhoneBridgeForTest()
	defer bridge.queue.Stop()
	calls := 0
	bridge.bleStatus = func(context.Context) (ble.RuntimeStatus, error) {
		calls++
		return ble.RuntimeStatus{}, errors.New("ble_service is not running")
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	for range 2 {
		if got := bridge.bleCapabilities(ctx); got.Wake {
			t.Fatalf("capabilities = %#v, want none", got)
		}
	}
	if calls != 1 {
		t.Fatalf("BLE status calls = %d, want 1", calls)
	}
}

func TestPhoneBridgeUpdateStateKeepsPiPBackgroundModeAcrossAppStateRefreshGaps(t *testing.T) {
	bridge := newPhoneBridgeForTest()
	defer bridge.queue.Stop()

	bridge.mu.Lock()
	bridge.platform = "ios"
	bridge.appState = "background"
	bridge.appStateAt = time.Now()
	bridge.pipBridgeEnabled = true
	bridge.pipBridgeSeen = true
	bridge.mu.Unlock()
	if got := bridge.UpdateState()["app_pip_enabled"]; got != "true" {
		t.Fatalf("fresh app_pip_enabled = %q, want true", got)
	}

	bridge.mu.Lock()
	bridge.appStateAt = time.Now().Add(-phoneBridgeBackgroundStateMaxAge - time.Second)
	bridge.mu.Unlock()
	if got := bridge.UpdateState()["app_pip_enabled"]; got != "true" {
		t.Fatalf("stale app_pip_enabled = %q, want true while PiP remains enabled", got)
	}

	bridge.mu.Lock()
	bridge.platform = "android"
	bridge.appStateAt = time.Now()
	bridge.fgsBridgeEnabled = true
	bridge.fgsBridgeSeen = true
	bridge.fgsBridgeAt = time.Now()
	bridge.mu.Unlock()
	if got := bridge.UpdateState()["app_fgs_enabled"]; got != "true" {
		t.Fatalf("fresh app_fgs_enabled = %q, want true", got)
	}

	bridge.mu.Lock()
	bridge.fgsBridgeAt = time.Now().Add(-phoneBridgeBackgroundStateMaxAge - time.Second)
	bridge.mu.Unlock()
	if got := bridge.UpdateState()["app_fgs_enabled"]; got != "false" {
		t.Fatalf("stale app_fgs_enabled = %q, want false", got)
	}
}

func TestPhoneBridgeHandlesEnvironmentEvent(t *testing.T) {
	bridge := newPhoneBridgeForTest()
	defer bridge.queue.Stop()

	bridge.mu.Lock()
	bridge.connected = true
	bridge.platform = "ios"
	bridge.pendingCmds["phone_environment"] = make(chan BridgeCommandResponse, 1)
	bridge.mu.Unlock()

	handled := bridge.handleAppEvent(nil, BridgeCommandResponse{
		ID:     "phone_environment",
		Method: "phone_environment",
		Data: json.RawMessage(`{
			"captured_at":"2026-06-01T02:03:05Z",
			"system_name":"iOS",
			"system_version":"18.5",
			"locale":"zh-Hans-CN",
			"screen":{"width_pixels":1200,"height_pixels":2608},
			"system_apps":[
				{"name":"Camera","available":true,"category":"system","availability_source":"builtin"}
			],
			"third_party_apps":[
				{"name":"WeChat","available":true,"category":"third_party","availability_source":"can_open_url"},
				{"name":"Douyin","available":false,"category":"third_party","availability_source":"can_open_url"}
			],
			"available_apps":[
				{"name":"WeChat","available":true},
				{"name":"Douyin","available":false}
			]
		}`),
	})
	if !handled {
		t.Fatal("environment event was not handled")
	}

	status := bridge.getStatus()
	if status.Environment == nil {
		t.Fatal("expected environment in status")
	}
	if status.Environment.Platform != "ios" {
		t.Fatalf("environment platform = %q, want ios", status.Environment.Platform)
	}
	if status.Environment.SystemName != "iOS" {
		t.Fatalf("environment system_name = %q, want iOS", status.Environment.SystemName)
	}
	if !hasPhoneScreenDimensions(status.Environment.Screen) {
		t.Fatalf("live environment screen = %+v, want dimensions without requiring phone_id", status.Environment.Screen)
	}
	if got := len(status.Environment.SystemApps); got != 1 {
		t.Fatalf("system app count = %d, want 1", got)
	}
	if got := len(status.Environment.ThirdPartyApps); got != 2 {
		t.Fatalf("third-party app count = %d, want 2", got)
	}
	if status.EnvironmentUpdatedAt == nil {
		t.Fatal("expected environment_updated_at")
	}

	bridge.mu.Lock()
	_, pendingStillExists := bridge.pendingCmds["phone_environment"]
	bridge.mu.Unlock()
	if !pendingStillExists {
		t.Fatal("environment event should not consume pending command responses")
	}
}

func TestPhoneBridgeHandlesAppStateEvent(t *testing.T) {
	bridge := newPhoneBridgeForTest()
	defer bridge.queue.Stop()

	handled := bridge.handleAppEvent(nil, BridgeCommandResponse{
		ID:     "phone_app_state",
		Method: "phone_app_state",
		Data:   json.RawMessage(`{"app_state":"background","reported_at":"2026-06-01T02:03:06Z","return_entry":"dynamic_island","return_entry_available":true}`),
	})
	if !handled {
		t.Fatal("app state event was not handled")
	}

	status := bridge.getStatus()
	if status.AppState != "background" {
		t.Fatalf("app_state = %q, want background", status.AppState)
	}
	if status.AppStateUpdatedAt == nil {
		t.Fatal("expected app_state_updated_at")
	}
	if got := status.AppStateUpdatedAt.UTC().Format(time.RFC3339); got != "2026-06-01T02:03:06Z" {
		t.Fatalf("app_state_updated_at = %q, want reported_at", got)
	}
	if status.ReturnEntry != "dynamic_island" {
		t.Fatalf("return_entry = %q, want dynamic_island", status.ReturnEntry)
	}
	if status.ReturnEntryAvailable == nil || !*status.ReturnEntryAvailable {
		t.Fatalf("return_entry_available = %#v, want true", status.ReturnEntryAvailable)
	}
}

func TestBridgeCommandResponseJSONRoundTripStructuredError(t *testing.T) {
	orig := BridgeCommandResponse{
		ID:    "cmd-1",
		Error: NewToolError(CodeBridgeTimeout, "command timeout"),
	}
	data, err := json.Marshal(orig)
	if err != nil {
		t.Fatal(err)
	}
	var got BridgeCommandResponse
	if err := json.Unmarshal(data, &got); err != nil {
		t.Fatal(err)
	}
	if got.Error == nil || got.Error.Code != CodeBridgeTimeout {
		t.Errorf("Error not preserved: %+v", got.Error)
	}
	if got.Error.Category != CategoryTransient {
		t.Errorf("Category not preserved: %+v", got.Error)
	}
}

func TestBridgeCommandResponseSuccessOmitsError(t *testing.T) {
	resp := BridgeCommandResponse{ID: "cmd-2", Data: json.RawMessage(`{}`)}
	data, _ := json.Marshal(resp)
	if got := string(data); strings.Contains(got, `"error"`) {
		t.Errorf("success response must omit error field; got %s", got)
	}
	if resp.Error != nil {
		t.Errorf("success response must have nil Error")
	}
}

func TestPhoneBridgeHandlesOrientationEvent(t *testing.T) {
	cases := []struct {
		name      string
		data      string
		connected bool
		want      string
	}{
		{name: "reported orientation is kept", data: `{"orientation":"Landscape_Left","reported_at":"2026-06-01T02:03:06Z"}`, connected: true, want: "landscape_left"},
		{name: "unknown orientation is ignored", data: `{"orientation":"sideways"}`, connected: true, want: ""},
		{name: "a fresh report is kept while only HTTP polls arrive", data: `{"orientation":"portrait"}`, connected: false, want: "portrait"},
		{name: "a stale report is hidden once the app is gone", data: `{"orientation":"portrait","reported_at":"2026-06-01T02:03:06Z"}`, connected: false, want: ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			bridge := newPhoneBridgeForTest()
			defer bridge.queue.Stop()
			bridge.connected = tc.connected
			if !bridge.handleAppEvent(nil, BridgeCommandResponse{ID: "phone_orientation", Method: "phone_orientation", Data: json.RawMessage(tc.data)}) {
				t.Fatal("orientation event was not handled")
			}
			if got, _ := bridge.DeviceOrientation(); got != tc.want {
				t.Fatalf("orientation = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestPhoneBridgeStateKeepsConnectedAppsAcrossDisconnect(t *testing.T) {
	bridge := newPhoneBridgeForTest()
	defer bridge.queue.Stop()
	report := func(data string) {
		bridge.handleEnvironmentEvent(BridgeCommandResponse{ID: "phone_environment", Method: "phone_environment", Data: json.RawMessage(data)})
	}

	// A report without connected_apps means nothing is connected.
	report(`{"platform":"ios","time_zone":"Asia/Shanghai"}`)
	if state := bridge.UpdateState(); state["app_connected_apps"] != "none" || state["app_time_zone"] != "Asia/Shanghai" {
		t.Fatalf("state = %v, want no connected apps and the phone time zone", state)
	}

	report(`{"platform":"ios","time_zone":"Asia/Shanghai","connected_apps":["Health"," location "]}`)
	if got := bridge.UpdateState()["app_connected_apps"]; got != "health,location" {
		t.Fatalf("app_connected_apps = %q, want health,location", got)
	}

	// The WebSocket drops while the app serves background commands.
	bridge.mu.Lock()
	bridge.connected = false
	bridge.environment = nil
	bridge.mu.Unlock()
	state := bridge.UpdateState()
	if state["app_connected_apps"] != "health,location" || state["app_time_zone"] != "Asia/Shanghai" {
		t.Fatalf("state after disconnect = %v, want the last report kept", state)
	}
	if summary := bridge.CompanionAppSummary(); !strings.Contains(summary, "health, location") || !strings.Contains(summary, "Asia/Shanghai") {
		t.Fatalf("summary = %q", summary)
	}

	report(`{"platform":"ios","connected_apps":[]}`)
	if got := bridge.UpdateState()["app_connected_apps"]; got != "none" {
		t.Fatalf("app_connected_apps = %q, want none after the user disconnects everything", got)
	}

	// A zone the controller cannot render is dropped, not kept stale.
	report(`{"platform":"ios","time_zone":"GMT+08:00"}`)
	if got := bridge.UpdateState()["app_time_zone"]; got != "" {
		t.Fatalf("app_time_zone = %q, want empty for an unknown zone", got)
	}
}

func TestPhoneBridgeCompanionFactsDoNotOutliveThePhone(t *testing.T) {
	tests := []struct {
		name  string
		leave func(*PhoneBridge)
	}{
		{"another phone connects", func(pb *PhoneBridge) {
			pb.mu.Lock()
			pb.forgetOtherPhoneCompanionFactsLocked("phone-b")
			pb.mu.Unlock()
		}},
		{"hid disconnects", func(pb *PhoneBridge) {
			pb.mu.Lock()
			pb.applyHIDConnectionStateLocked(true, true)
			pb.applyHIDConnectionStateLocked(false, true)
			pb.mu.Unlock()
		}},
		{"next benchmark case", func(pb *PhoneBridge) {
			if err := pb.ApplyBenchmarkStatus(PhoneBridgeStatus{Connected: true, Platform: "ios"}); err != nil {
				t.Fatal(err)
			}
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			bridge := newPhoneBridgeForTest()
			defer bridge.queue.Stop()
			bridge.mu.Lock()
			bridge.phoneID = "phone-a"
			bridge.mu.Unlock()
			bridge.handleEnvironmentEvent(BridgeCommandResponse{ID: "phone_environment", Method: "phone_environment",
				Data: json.RawMessage(`{"platform":"ios","time_zone":"Asia/Shanghai","connected_apps":["health"]}`)})

			tt.leave(bridge)
			if facts := bridge.CompanionAppFacts(); facts.Known || facts.TimeZone != "" {
				t.Fatalf("facts = %#v, want cleared", facts)
			}
		})
	}
}
