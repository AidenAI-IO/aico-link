package devicecli

import (
	"errors"
	"reflect"
	"strings"
	"testing"
)

func TestGroundingCoordinates(t *testing.T) {
	calls, err := Calls([]string{"tap", "493.4", "766.5"})
	if err != nil || !reflect.DeepEqual(calls[0].Input["point"], map[string]int{"x": 493, "y": 767}) {
		t.Fatalf("tap: %+v, %v", calls, err)
	}
	for _, invalid := range []string{"-0.1", "1000.1", "NaN", "Inf", "1e2", "0x1p2", "1_2"} {
		if _, err := Calls([]string{"swipe", "0", "1000", invalid, "100"}); err == nil {
			t.Errorf("accepted %q", invalid)
		}
	}
}

func TestKeyChord(t *testing.T) {
	for _, tc := range []struct {
		args []string
		want []string
	}{
		{[]string{"meta+a"}, []string{"meta", "a"}},
		{[]string{"ctrl+shift", "tab"}, []string{"ctrl", "shift", "tab"}},
		{[]string{"ctrl", "a"}, []string{"ctrl", "a"}},
		{[]string{"+"}, []string{"+"}},
		{[]string{"ctrl++a"}, nil},
		{[]string{"ctrl+"}, nil},
		{[]string{"+a"}, nil},
	} {
		calls, err := Calls(append([]string{"key"}, tc.args...))
		if tc.want == nil {
			if err == nil || len(calls) != 0 {
				t.Errorf("%q: malformed chord made a call: %+v", tc.args, calls)
			}
			continue
		}
		if err != nil || len(calls) != 1 || calls[0].Tool != "keyboard_tap" || !reflect.DeepEqual(calls[0].Input["keys"], tc.want) {
			t.Errorf("%q: calls=%+v, err=%v; want one keyboard_tap with %q", tc.args, calls, err, tc.want)
		}
	}
}

func TestTypeRoutes(t *testing.T) {
	const text = "中文\nhello"
	for _, tc := range []struct {
		args  []string
		input map[string]any // nil: rejected
	}{
		// type omits route so enter_text picks the companion clipboard or device input.
		{[]string{"type", text}, map[string]any{"text": text}},
		{[]string{"type", "--at", "120", "340", text}, map[string]any{"text": text, "focus": map[string]int{"x": 120, "y": 340}}},
		{[]string{"app", "type", text}, map[string]any{"text": text, "route": TextRouteApp}},
		{[]string{"type", "--at", "120", text}, nil},
		{[]string{"type", "--at", "120", "1001", text}, nil},
		{[]string{"app"}, nil},
		{[]string{"app", "tap", "100", "200"}, nil},
	} {
		calls, err := Calls(tc.args)
		if tc.input == nil {
			if err == nil || len(calls) != 0 {
				t.Errorf("%q should be rejected", tc.args)
			}
			continue
		}
		if err != nil || len(calls) != 1 || calls[0].Tool != "enter_text" || !reflect.DeepEqual(calls[0].Input, tc.input) {
			t.Errorf("%q mapped to %+v, err=%v", tc.args, calls, err)
		}
	}
}

func TestAppDataCommandRestrictsAction(t *testing.T) {
	for _, tc := range []struct {
		args         []string
		tool, action string
	}{
		{[]string{"clipboard", "write", ""}, "bridge_clipboard", "write"},
		{[]string{"calendar", "delete", "--event-id", "e1"}, "bridge_calendar", "delete"},
		{[]string{"contacts", "create", "--name", "Alice", "--email", "alice@example.test"}, "bridge_contacts", "create"},
		{[]string{"notification", "send", "--title", "Reminder", "--sound=false"}, "bridge_notification", "send"},
		{[]string{"location", "get"}, "bridge_location", "get"},
		{[]string{"health", "query", "--metric", "steps", "--from", "2030-01-01T00:00:00+08:00", "--to", "2030-01-02T00:00:00+08:00"}, "bridge_health", "query"},
		{[]string{"notification", "query", `{}`}, "", ""},
		{[]string{"notification", "send", `{"Action":"query"}`}, "", ""},
		{[]string{"calendar", "query", `null`}, "", ""},
		{[]string{"contacts", "create", `{"name":"Alice","phone":"123"}`}, "", ""},
		{[]string{"notification", "send", `{"title":"Reminder","time":"2030-01-01T09:00:00+08:00"}`}, "", ""},
		{[]string{"calendar", "query", `{"start_at":"2030-01-01T09:00:00+08:00"}`}, "", ""},
	} {
		calls, err := Calls(append([]string{"app"}, tc.args...))
		if tc.tool == "" {
			if err == nil {
				t.Errorf("unexpectedly accepted %q: %+v", tc.args, calls)
			}
			continue
		}
		if err != nil || len(calls) != 1 || !calls[0].AppData || calls[0].Tool != tc.tool || calls[0].Input["action"] != tc.action {
			t.Errorf("unexpected mapping for %q: %+v, %v", tc.args, calls, err)
			continue
		}
		if tc.tool == "bridge_clipboard" && calls[0].Input["text"] != "" {
			t.Error("clipboard clear must contain an explicit empty string")
		}
	}
}

func TestParseWaitOptions(t *testing.T) {
	for _, tc := range []struct {
		args []string
		ms   int
	}{
		{nil, 2000},
		{[]string{"0"}, 0},
		{[]string{"1200"}, 1200},
		{[]string{"30000"}, 30000},
		{[]string{"-1"}, -1},
		{[]string{"30001"}, -1},
		{[]string{"1s"}, -1},
		{[]string{"1", "2"}, -1},
	} {
		for _, change := range []bool{false, true} {
			args := tc.args
			if change {
				args = append([]string{"--change"}, args...)
			}
			opts, err := ParseWaitOptions(args)
			if tc.ms < 0 {
				if err == nil {
					t.Errorf("%q: wanted an error", args)
				}
			} else if err != nil || opts.Change != change || opts.Duration.Milliseconds() != int64(tc.ms) {
				t.Errorf("%q: options=%+v, err=%v; want %d ms", args, opts, err, tc.ms)
			}
		}
	}
	for _, args := range [][]string{{"--change", "--change"}, {"1", "--change"}, {"--unknown"}} {
		if _, err := ParseWaitOptions(args); err == nil {
			t.Errorf("accepted %q", args)
		}
	}
}

func TestCalendarQueryAliases(t *testing.T) {
	const from = "2037-11-18T00:00:00+08:00"
	const to = "2037-11-19T00:00:00+08:00"
	for _, flags := range [][]string{
		{"--from", from, "--to", to},
		{"--start", from, "--end=" + to},
		{"--start=" + from, "--to", to},
	} {
		calls, err := Calls(append([]string{"app", "calendar", "query"}, flags...))
		want := map[string]any{"action": "query", "from": from, "to": to}
		if err != nil || len(calls) != 1 || calls[0].Tool != "bridge_calendar" || !reflect.DeepEqual(calls[0].Input, want) {
			t.Errorf("query flags %q: got %+v, %v; want bridge_calendar with %v", flags, calls, err, want)
		}
	}
	for _, args := range [][]string{
		{"query", "--from", from, "--start", from, "--to", to},
		{"query", "--start", from, "--end", to, "--to", to},
		{"query", "--start", "tomorrow", "--end", to},
		{"create", "--title", "Team sync", "--start", from},
		{"create", "--title", "Team sync", "--start-at", from},
	} {
		if calls, err := Calls(append([]string{"app", "calendar"}, args...)); err == nil || len(calls) != 0 {
			t.Errorf("calendar %q should be rejected: calls=%+v, err=%v", args, calls, err)
		}
	}
}

func TestCalendarCreateFlags(t *testing.T) {
	calls, err := Calls([]string{"app", "calendar", "create", "--title", "Team sync", "--start-at=2026-11-23T09:00:00+08:00", "--end-at", "2026-11-24T09:00:00+08:00", "--alarm-minutes-before", "10", "--all-day"})
	if err != nil || len(calls) != 1 {
		t.Fatalf("create flags = %+v, %v", calls, err)
	}
	in := calls[0].Input
	if in["action"] != "create" || in["title"] != "Team sync" || in["start_at"] != "2026-11-23T09:00:00+08:00" || in["end_at"] != "2026-11-24T09:00:00+08:00" || in["alarm_minutes_before"] != 10 || in["all_day"] != true {
		t.Fatalf("unexpected bridge input: %+v", in)
	}
}

func TestAppFlagsPreserveBridgeTypes(t *testing.T) {
	for _, tc := range []struct {
		args []string
		want map[string]any
	}{
		{[]string{"contacts", "query", "--query", "Alice", "--limit=5"}, map[string]any{"action": "query", "query": "Alice", "limit": 5}},
		{[]string{"contacts", "update", "--contact-id", "c1", "--phone-number", "+15550100", "--phone-number=+15550101", "--email", "a@example.test", "--email=b@example.test"}, map[string]any{"action": "update", "contact_id": "c1", "phone_numbers": []string{"+15550100", "+15550101"}, "emails": []string{"a@example.test", "b@example.test"}}},
		{[]string{"notification", "send", "--title", "Reminder", "--body", "Check calendar", "--schedule-at", "2030-01-01T09:00:00+08:00", "--sound=false", "--badge", "0"}, map[string]any{"action": "send", "title": "Reminder", "body": "Check calendar", "schedule_at": "2030-01-01T09:00:00+08:00", "sound": false, "badge": 0}},
		{[]string{"location", "get", "--accuracy", "coarse", "--address=false"}, map[string]any{"action": "get", "accuracy": "coarse", "include_address": false}},
		{[]string{"health", "query", "--metric", "steps", "--metric=sleep", "--start", "2030-01-01T00:00:00+08:00", "--end", "2030-01-08T00:00:00+08:00", "--granularity", "total"}, map[string]any{"action": "query", "metrics": []string{"steps", "sleep"}, "from": "2030-01-01T00:00:00+08:00", "to": "2030-01-08T00:00:00+08:00", "granularity": "total"}},
		{[]string{"location", "get", "--accuracy", "exact"}, nil},
		{[]string{"location", "get", "--address=false", "--address"}, nil},
		{[]string{"health", "query", "--from", "2030-01-01T00:00:00+08:00", "--to", "2030-01-02T00:00:00+08:00"}, nil},
		{[]string{"health", "query", "--metric", "steps", "--from", "2030-01-01T00:00:00+08:00", "--to", "2030-01-02T00:00:00+08:00", "--granularity", "week"}, nil},
		{[]string{"contacts", "query", "--limit", "0"}, nil},
		{[]string{"contacts", "update", "--name", "Alice"}, nil},
		{[]string{"notification", "send", "--title", "Reminder", "--sound=maybe"}, nil},
		{[]string{"notification", "send", "--title", "Reminder", "--schedule-at", "tomorrow"}, nil},
	} {
		calls, err := Calls(append([]string{"app"}, tc.args...))
		if tc.want == nil {
			if err == nil {
				t.Errorf("accepted invalid args %q", tc.args)
			}
			continue
		}
		if err != nil || len(calls) != 1 || !reflect.DeepEqual(calls[0].Input, tc.want) {
			t.Errorf("args %q: got %+v, %v; want %v", tc.args, calls, err, tc.want)
		}
	}
}

func TestParseErrorsIncludeClosestUsage(t *testing.T) {
	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"app", "calendar", "add", "--title", "x"}, "device-cli app calendar create --title TITLE"},
		{[]string{"app", "contacts", "query", "Alice"}, "device-cli app contacts query [--query TEXT]"},
		{[]string{"tap", "1"}, "device-cli tap X Y"},
		{[]string{"orientation-set", "bad"}, "device-cli orientation-set expected|mirror"},
		{[]string{"orientation-probe", "100"}, "device-cli orientation-probe X Y"},
		{[]string{"press", "enter"}, "Usage: device-cli [--url URL] COMMAND"},
	} {
		_, err := Calls(tc.args)
		if err == nil {
			t.Fatalf("%q should be rejected", tc.args)
		}
		got := WithUsage(tc.args, err)
		if !errors.Is(got, err) || !strings.Contains(got.Error(), tc.want) {
			t.Errorf("%q: %v, want usage containing %q", tc.args, got, tc.want)
		}
	}
}

func TestLandscapeTurnCommands(t *testing.T) {
	for _, tc := range []struct {
		args []string
		want map[string]any
	}{
		{[]string{"tap", "--mirror-ok", "200", "500"}, map[string]any{"type": "tap", "point": map[string]int{"x": 200, "y": 500}, "mirror_ok": true}},
		{[]string{"tap", "200", "500", "--mirror-ok"}, map[string]any{"type": "tap", "point": map[string]int{"x": 200, "y": 500}, "mirror_ok": true}},
		{[]string{"double-tap", "--mirror-ok", "100", "200"}, map[string]any{"type": "double_tap", "point": map[string]int{"x": 100, "y": 200}, "mirror_ok": true}},
		{[]string{"long-press", "100", "200", "--mirror-ok"}, map[string]any{"type": "long_press", "point": map[string]int{"x": 100, "y": 200}, "mirror_ok": true}},
		{[]string{"orientation-set", "expected"}, map[string]any{"type": "orientation_set", "landed": "expected"}},
		{[]string{"orientation-set", "mirror"}, map[string]any{"type": "orientation_set", "landed": "mirror"}},
		{[]string{"orientation-probe", "250", "400"}, map[string]any{"type": "orientation_probe", "point": map[string]int{"x": 250, "y": 400}}},
		{[]string{"tap", "--mirror-ok", "--mirror-ok", "200", "500"}, nil},
		{[]string{"move", "--mirror-ok", "200", "500"}, nil},
		{[]string{"orientation-set", "left"}, nil},
	} {
		calls, err := Calls(tc.args)
		if tc.want == nil {
			if err == nil {
				t.Errorf("accepted invalid args %q: %+v", tc.args, calls)
			}
			continue
		}
		if err != nil || len(calls) != 1 || calls[0].Tool != "touch_gesture" || !reflect.DeepEqual(calls[0].Input, tc.want) {
			t.Errorf("args %q: got %+v, %v; want touch_gesture %v", tc.args, calls, err, tc.want)
		}
	}
	for _, topic := range []string{"orientation-set", "orientation-probe"} {
		help, ok := CommandHelp([]string{topic, "--help"})
		if !ok || !strings.Contains(help, "device-cli "+topic) {
			t.Errorf("CommandHelp(%s --help) = (%q, %t), want matching help", topic, help, ok)
		}
	}
}
