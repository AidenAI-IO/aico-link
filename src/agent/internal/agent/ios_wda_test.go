package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"aico-agent/internal/agent/mnk"
	"aico-agent/internal/agent/screenprovider"
)

func TestPhoneLinkWDAConfiguration(t *testing.T) {
	cfg := Config{HID: HIDConfig{InputBackend: "wda"}, Device: DeviceConfig{DeviceType: "iOS"}, Model: ModelConfig{Provider: "openai", Model: "x"}}
	if err := cfg.Validate(); err != nil {
		t.Fatal(err)
	}
	tools := NewBuiltinToolSetFromConfig(cfg, ProxyConfig{})
	if tools.wda == nil {
		t.Fatal("WDA missing")
	}
	if _, ok := tools.MNKProvider().(*mnk.HTTPProvider); !ok {
		t.Fatal("expected native input")
	}
	if _, ok := tools.ScreenProvider().(*screenprovider.Fallback); !ok {
		t.Fatal("WDA replaced the screen provider")
	}
	cfg.Device.DeviceType = "Android"
	if cfg.Validate() == nil {
		t.Fatal("Android accepted WDA")
	}
	cfg.HID.InputBackend = "hid"
	if NewBuiltinToolSetFromConfig(cfg, ProxyConfig{}).wda != nil {
		t.Fatal("HID enabled WDA")
	}
}

func TestPhoneLinkWDAAlertAndInput(t *testing.T) {
	peer := "wda:" + strings.Repeat("a", 32)
	id := strings.Repeat("b", 64)
	var writes atomic.Int32
	var fail atomic.Bool
	bridge := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "GET" {
			if r.URL.Path != "/link/api/ios/alert" || r.Header.Get(mnk.BenchmarkTaskIDHeader) != wdaAgentTask {
				t.Errorf("unexpected read: %s", r.URL)
			}
			fmt.Fprintf(w, `{"ok":true,"data":{"peer":%q,"present":true,"alert_id":%q,"text":"允许使用位置？","buttons":["允许一次","不允许"]}}`, peer, id)
			return
		}
		writes.Add(1)
		if r.Header.Get(mnk.BenchmarkTaskIDHeader) != peer {
			t.Error("missing session binding")
		}
		if fail.Load() {
			http.Error(w, "timeout", 503)
			return
		}
		switch r.URL.Path {
		case "/link/api/ios/alert":
			var req wdaChoice
			if json.NewDecoder(r.Body).Decode(&req) != nil || req.ID != id || req.Button != "允许一次" {
				t.Error("missing exact selection")
			}
			fmt.Fprint(w, `{"ok":true,"data":{"selected":"允许一次","dismissed":true}}`)
		case "/link/api/providers/mnk":
			var req mnk.MNKRequest
			if json.NewDecoder(r.Body).Decode(&req) != nil || req.Operation != "insert_text" || req.InsertText == nil || req.InsertText.Text != "上海📍" {
				t.Error("missing Unicode input")
			}
			fmt.Fprint(w, `{"success":true}`)
		default:
			t.Error(r.URL)
		}
	}))
	defer bridge.Close()
	c := &wdaClient{endpoint: bridge.URL + "/link"}
	tools := &ToolSet{wda: c}
	s := &Server{runtime: &Runtime{tools: tools, link: &phoneLink{wireless: true, source: "airplay", frame: []byte("jpeg"), meta: frameMetadata{Width: 592, Height: 1280, Seq: 40}, received: time.Now()}}}
	handler := s.Handler()
	request := func(method, path, body string, status int) string {
		t.Helper()
		r := httptest.NewRequest(method, path, strings.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		if w.Code != status {
			t.Fatalf("%s: %d %s", path, w.Code, w.Body)
		}
		return w.Body.String()
	}
	const alert = "/api/debug/coordinate/ios-alert"
	const input = "/api/debug/coordinate/ios-control"
	if !strings.Contains(request("GET", "/video-preview", "", 200), `data-wda="true"`) {
		t.Fatal("WDA hidden")
	}
	if !strings.Contains(request("GET", alert, "", 200), "允许一次") {
		t.Fatal("missing localized alert")
	}
	data, _ := encodeJPEG([]byte{255, 255, 255}, 1, 1, screenshotJPEGQuality)
	shot := &ScreenshotTool{wda: c, client: &fakeScreenshotFrameClient{meta: frameMetadata{Width: 1, Height: 1, PixelFormat: "jpeg", Bytes: uint64(len(data))}, data: data}}
	out, err := shot.Call(context.Background(), "{}")
	result, ok := parseScreenshotObservation(out)
	if err != nil || !ok || !strings.Contains(screenshotObservationStatusSummary("screenshot", result.Result), "允许一次") || strings.Contains(out, peer) {
		t.Fatalf("invalid observation: %s %v", out, err)
	}
	choice := fmt.Sprintf(`{"peer":%q,"alert_id":%q,"button":"允许一次"}`, peer, id)
	request("POST", alert, strings.Replace(choice, peer, "phone", 1), 400)
	release, _, _ := s.runtime.devicePermission.tryAcquire("agent")
	request("POST", alert, choice, 409)
	release()
	request("POST", alert, choice, 200)
	text := fmt.Sprintf(`{"type":"keyboard_text","text":"上海📍","peer":%q,"width":592,"height":1280,"source":"airplay","frame_seq":40}`, peer)
	request("POST", input, strings.Replace(text, "airplay", "adb", 1), 400)
	request("POST", input, strings.Replace(text, "1280", "1200", 1), 409)
	request("POST", input, text, 200)
	fail.Store(true)
	request("POST", input, text, 502)
	if writes.Load() != 3 {
		t.Fatal("dropped or replayed input")
	}
	tools.wda = nil
	request("GET", alert, "", 404)
}

func TestPhoneLinkWDAInspectionCancellationAndFailure(t *testing.T) {
	var calls atomic.Int32
	started := make(chan struct{})
	finish := make(chan struct{})
	bridge := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 1 {
			close(started)
			<-finish
			fmt.Fprintf(w, `{"ok":true,"data":{"peer":"wda:%s","present":false}}`, strings.Repeat("1", 32))
			return
		}
		http.Error(w, "locked", 503)
	}))
	defer bridge.Close()
	c := &wdaClient{endpoint: bridge.URL}
	done := make(chan *iosAlert, 1)
	go func() { done <- c.observe(context.Background()) }()
	<-started
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	stopped := c.observe(ctx)
	close(finish)
	if alert := <-done; alert != nil || stopped == nil || !stopped.Unavailable || calls.Load() != 1 {
		t.Fatalf("concurrent readers got %v, %v, calls=%d", alert, stopped, calls.Load())
	}
	if alert := c.observe(context.Background()); alert == nil || !alert.Unavailable || calls.Load() != 2 {
		t.Fatal("failed read was treated as no alert")
	}
}

func TestPhoneLinkWDAObservationPropagatesCancellation(t *testing.T) {
	data, err := encodeJPEG(make([]byte, 12), 2, 2, screenshotJPEGQuality)
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"screenshot", "wait_stable"} {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			bridge := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				cancel()
				http.Error(w, "locked", http.StatusServiceUnavailable)
			}))
			defer bridge.Close()
			client := &fakeWaitStableFrameClient{jpegData: data}
			wda := &wdaClient{endpoint: bridge.URL}
			call := (&ScreenshotTool{client: client, wda: wda}).Call
			if name == "wait_stable" {
				call = (&WaitStableScreenTool{client: client, wda: wda, defaults: ScreenStableDefaults{TimeoutMs: 10}}).Call
			}
			if out, err := call(ctx, "{}"); !errors.Is(err, context.Canceled) || out != "" {
				t.Fatalf("cancelled observation returned %d bytes and error %v", len(out), err)
			}
		})
	}
}

func TestPhoneLinkWDAInputOperations(t *testing.T) {
	received := make(chan mnk.MNKRequest, 1)
	bridge := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var input mnk.MNKRequest
		if r.Method != "POST" || r.URL.Path != "/link/api/providers/mnk" || json.NewDecoder(r.Body).Decode(&input) != nil {
			http.Error(w, "invalid", 400)
			return
		}
		received <- input
		fmt.Fprint(w, `{"success":true}`)
	}))
	defer bridge.Close()
	c := &wdaClient{endpoint: bridge.URL + "/link"}
	for _, test := range []struct{ action, operation string }{
		{"home", "system_action"}, {"app_switch", "touch_actions"}, {"tap", "click"}, {"long_press", "click"}, {"double_tap", "double_click"}, {"swipe", "swipe"}, {"keyboard_tap", "keypress"},
	} {
		r := iosControlRequest{Type: test.action, iosFrameRef: iosFrameRef{Peer: "wda:" + strings.Repeat("a", 32), Source: "sck", Width: 390, Height: 844, Seq: 1}}
		switch r.Type {
		case "keyboard_tap":
			r.Keys = []string{"enter"}
		case "swipe":
			r.EndX, r.EndY = intPtr(500), intPtr(600)
			fallthrough
		case "tap", "long_press", "double_tap":
			r.X, r.Y = intPtr(100), intPtr(200)
		}
		if !r.valid(true) {
			t.Fatal(r.Type)
		}
		if err := c.send(context.Background(), r); err != nil {
			t.Fatal(err)
		}
		got := <-received
		if got.Operation != test.operation || (r.Type == "long_press" && got.Click.HoldMs != 600) || (r.Type == "app_switch" && len(got.TouchActions) != 4) {
			t.Fatalf("%s: %+v", r.Type, got)
		}
	}
}
