package agent

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"aico-agent/internal/agent/mnk"
	"aico-agent/internal/agent/screen"
	"nhooyr.io/websocket"
)

func pointerTestFloat(value float64) *float64 { return &value }

func pointerTestEvent(kind string) coordinatePointerEvent {
	return coordinatePointerEvent{Type: kind, FrameSeq: "42", X: pointerTestFloat(500), Y: pointerTestFloat(200), Button: "left",
		Mapping: mnk.CoordinateMapping{Width: 1920, Height: 1080, Active: screen.ScreenActiveArea{X: 656, Width: 608, Height: 1080, Valid: true}}}
}

func TestCoordinateDebugPointerPinchMappingModeAndCleanup(t *testing.T) {
	for _, failure := range []string{"disconnect", "mapping", "mode", "point_count", "coordinate"} {
		t.Run(failure, func(t *testing.T) {
			provider := mnk.NewMockProvider()
			session := &coordinatePointerSession{runtime: &Runtime{tools: &ToolSet{mnkProvider: provider}}}
			defer session.cancel()
			e := pointerTestEvent("pinch_down")
			e.X, e.Y = nil, nil
			e.Points = []mnk.Point{{X: 200, Y: 300}, {X: 800, Y: 700}}
			if err := session.dispatch(context.Background(), e); err != nil {
				t.Fatal(err)
			}
			e.Type = "pinch_move"
			switch failure {
			case "mapping":
				e.Mapping.Active.X++
			case "mode":
				e.Type = "pointer_move"
				e.Points = nil
				e.X = pointerTestFloat(400)
				e.Y = pointerTestFloat(400)
			case "point_count":
				e.Points = e.Points[:1]
			case "coordinate":
				e.Points[1].X = 1001
			}
			if failure != "disconnect" {
				if err := session.dispatch(context.Background(), e); err == nil {
					t.Fatal("invalid two-contact update accepted")
				}
			}
			if err := session.cancel(); err != nil {
				t.Fatal(err)
			}
			events := provider.PointerEvents()
			if len(events) != 2 || events[0].Type != "pinch_down" || events[1].Type != "cancel" {
				t.Fatalf("two-contact ownership was not canceled: %+v", events)
			}
			if err := session.dispatch(context.Background(), pointerTestEvent("pointer_down")); err != nil {
				t.Fatal("pinch cleanup retained input gate:", err)
			}
		})
	}
}

func TestCoordinateDebugPointerSharesDeviceWithWorker(t *testing.T) {
	provider := mnk.NewMockProvider()
	r := &Runtime{tools: &ToolSet{mnkProvider: provider}}
	session := &coordinatePointerSession{runtime: r}
	defer session.cancel()
	release, _, _ := r.devicePermission.tryAcquire("gui-worker")
	for _, kind := range []string{"pointer_down", "pinch_down", "navigation"} {
		if err := session.dispatch(t.Context(), pointerTestEvent(kind)); err == nil || !strings.Contains(err.Error(), "busy") {
			t.Fatalf("%s while worker owns device: %v", kind, err)
		}
	}
	if !r.devicePermission.workerActive() || len(provider.PointerEvents()) != 0 {
		t.Fatal("preview interfered with worker")
	}
	release()
	if err := session.dispatch(t.Context(), pointerTestEvent("pointer_down")); err != nil {
		t.Fatal(err)
	}
	if unlock, _, _ := r.devicePermission.tryAcquire("next"); unlock != nil || r.devicePermission.workerActive() {
		t.Fatal("worker took over a held pointer")
	}
	if err := session.cancel(); err != nil {
		t.Fatal(err)
	}
	if unlock, _, _ := r.devicePermission.tryAcquire("next"); unlock == nil {
		t.Fatal("pointer retained permission after cancellation")
	} else {
		unlock()
	}
}

func TestCoordinateDebugPointerConnectionOwnsAndReleasesContact(t *testing.T) {
	provider := mnk.NewMockProvider()
	server := &Server{runtime: &Runtime{tools: &ToolSet{mnkProvider: provider}}}
	httpServer := httptest.NewServer(http.HandlerFunc(server.handleCoordinateDebugPointer))
	defer httpServer.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	dial := func() *websocket.Conn {
		t.Helper()
		conn, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(httpServer.URL, "http"), nil)
		if err != nil {
			t.Fatal(err)
		}
		_, data, err := conn.Read(ctx)
		if err != nil {
			t.Fatal(err)
		}
		var ready struct {
			Type string
			Live bool
		}
		if json.Unmarshal(data, &ready) != nil || ready.Type != "ready" || !ready.Live {
			t.Fatalf("not ready: %s", data)
		}
		return conn
	}
	first, second := dial(), dial()
	defer first.Close(websocket.StatusNormalClosure, "test")
	defer second.Close(websocket.StatusNormalClosure, "test")
	send := func(conn *websocket.Conn, id uint64, event coordinatePointerEvent, success bool) {
		t.Helper()
		event.ID = id
		body, _ := json.Marshal(event)
		if err := conn.Write(ctx, websocket.MessageText, body); err != nil {
			t.Fatal(err)
		}
		_, data, err := conn.Read(ctx)
		if err != nil {
			t.Fatal(err)
		}
		var ack struct {
			ID      uint64
			Success bool
			Error   string
		}
		if json.Unmarshal(data, &ack) != nil || ack.ID != id || ack.Success != success {
			t.Fatalf("ack=%s", data)
		}
	}
	send(first, 1, pointerTestEvent("pointer_down"), true)
	send(second, 1, pointerTestEvent("pointer_down"), false)
	send(second, 2, coordinatePointerEvent{Type: "pointer_cancel"}, true)
	if len(provider.PointerEvents()) != 1 {
		t.Fatal("competing connection changed the owned contact")
	}
	send(first, 2, pointerTestEvent("pointer_move"), true)
	send(first, 3, pointerTestEvent("pointer_up"), true)
	event := pointerTestEvent("pointer_down")
	event.Button = "right"
	send(first, 4, event, true)
	first.Close(websocket.StatusNormalClosure, "disconnect while pressed")
	deadline := time.Now().Add(time.Second)
	for len(provider.PointerEvents()) < 5 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	events := provider.PointerEvents()
	if len(events) != 5 || events[0].Type != "down" || events[1].Type != "move" || events[2].Type != "up" || events[3].Button != "right" || events[4].Type != "cancel" {
		t.Fatalf("events=%+v", events)
	}
	send(second, 3, pointerTestEvent("pointer_down"), true)
	send(second, 4, pointerTestEvent("pointer_up"), true)
	// A valid queued hold may need more than the device I/O timeout to reach
	// its event time. Waiting must not consume the I/O budget.
	send(second, 5, pointerTestEvent("pointer_down"), true)
	up := pointerTestEvent("pointer_up")
	up.ElapsedMS = 3100
	send(second, 6, up, true)
	send(second, 7, pointerTestEvent("pointer_down"), true)
	move := pointerTestEvent("pointer_move")
	move.ID = 8
	move.ElapsedMS = 1000
	body, _ := json.Marshal(move)
	if err := second.Write(ctx, websocket.MessageText, body); err != nil {
		t.Fatal(err)
	}
	// Closing while a movement is scheduled must interrupt that wait, rather
	// than deliver the move and discover the close afterwards.
	closedAt := time.Now()
	second.Close(websocket.StatusNormalClosure, "blur while event is waiting")
	deadline = time.Now().Add(700 * time.Millisecond)
	for len(provider.PointerEvents()) < 11 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	events = provider.PointerEvents()
	if len(events) != 11 || events[10].Type != "cancel" || time.Since(closedAt) > 900*time.Millisecond {
		t.Fatalf("closed connection delivered scheduled input or delayed cleanup: %+v", events)
	}
}

func TestCoordinateDebugPointerRejectsInvalidInputAndPreservesMapping(t *testing.T) {
	for _, scenario := range []string{"coordinate", "mapping", "direction", "sequence", "unknown"} {
		t.Run(scenario, func(t *testing.T) {
			provider := mnk.NewMockProvider()
			runtime := &Runtime{tools: &ToolSet{mnkProvider: provider}}
			session := &coordinatePointerSession{runtime: runtime}
			defer session.cancel()
			e := pointerTestEvent("pointer_down")
			if err := session.dispatch(context.Background(), e); err != nil {
				t.Fatal(err)
			}
			e.Type = "pointer_move"
			switch scenario {
			case "coordinate":
				e.X = pointerTestFloat(1001)
			case "mapping":
				e.Mapping.Active.X++
			case "direction":
				turn := mnk.TouchpadTurnedLeft
				e.Mapping.TouchpadTurn = &turn
			case "sequence":
				e.FrameSeq = "bad"
			case "unknown":
				e.Type = "click"
			}
			if err := session.dispatch(context.Background(), e); err == nil {
				t.Fatal("accepted invalid event")
			}
			// The transport cancels on every failed event.
			if err := session.cancel(); err != nil {
				t.Fatal(err)
			}
			events := provider.PointerEvents()
			if len(events) != 2 || events[1].Type != "cancel" {
				t.Fatalf("events=%+v", events)
			}
			if !runtime.configOperations.TryLock() {
				t.Fatal("configuration lock leaked")
			}
			runtime.configOperations.Unlock()
		})
	}
}

func TestCoordinateDebugPointerNavigationUsesPlatformBindings(t *testing.T) {
	for _, platform := range []string{"android", "ios"} {
		provider := mnk.NewMockProvider()
		for _, action := range coordinateNavigationActions(platform) {
			if err := runCoordinateNavigation(context.Background(), provider, platform, action); err != nil {
				t.Fatalf("%s %s: %v", platform, action, err)
			}
		}
		if platform == "android" {
			calls := provider.KeypressCalls()
			if len(calls) != 3 || calls[0].Keys[0] != "KEYCODE_BACK" || calls[1].Keys[0] != "KEYCODE_HOME" || calls[2].Keys[0] != "KEYCODE_APP_SWITCH" {
				t.Fatalf("keys=%+v", calls)
			}
		} else {
			if len(provider.SwipeCalls()) != 1 || len(provider.TouchActionCalls()) == 0 {
				t.Fatal("iOS navigation did not use its touch bindings")
			}
			if err := runCoordinateNavigation(context.Background(), provider, platform, "back"); err == nil {
				t.Fatal("iOS exposed Android back")
			}
		}
		if err := runCoordinateNavigation(context.Background(), provider, platform, "power"); err == nil {
			t.Fatal("arbitrary action accepted")
		}
	}
}

type unavailablePointerProvider struct {
	*mnk.MockProvider
	writable    atomic.Bool
	cancelCalls atomic.Int32
}

func (p *unavailablePointerProvider) PointerCancel(ctx context.Context) error {
	p.cancelCalls.Add(1)
	if !p.writable.Load() {
		return errors.New("injected device unavailable")
	}
	return p.MockProvider.PointerCancel(ctx)
}

func TestCoordinateDebugPointerRecoversFailedReleaseAfterDisconnect(t *testing.T) {
	provider := &unavailablePointerProvider{MockProvider: mnk.NewMockProvider()}
	runtime := &Runtime{tools: &ToolSet{mnkProvider: provider}}
	defer runtime.closeCoordinatePointerRecovery()
	session := &coordinatePointerSession{runtime: runtime}
	if err := session.dispatch(context.Background(), pointerTestEvent("pointer_down")); err != nil {
		t.Fatal(err)
	}
	if err := session.cancel(); err == nil {
		t.Fatal("missing failed disconnect release")
	}
	// The recovery worker may briefly hold its own read lock. A leaked
	// session lock never becomes writable; a recovery attempt does.
	lockDeadline := time.Now().Add(time.Second)
	for !runtime.configOperations.TryLock() {
		if time.Now().After(lockDeadline) {
			t.Fatal("disconnect retained configuration lock")
		}
		time.Sleep(time.Millisecond)
	}
	runtime.configOperations.Unlock()
	next := &coordinatePointerSession{runtime: runtime}
	defer next.cancel()
	if err := next.dispatch(context.Background(), pointerTestEvent("pointer_down")); err == nil {
		t.Fatal("new press accepted while recovery was pending")
	}
	provider.writable.Store(true)
	deadline := time.Now().Add(3 * time.Second)
	for len(provider.PointerEvents()) < 2 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	events := provider.PointerEvents()
	if len(events) != 2 || events[1].Type != "cancel" {
		t.Fatalf("disconnect cleanup abandoned the original provider: %+v", events)
	}
	runtime.pointerRecovery.mu.Lock()
	done := runtime.pointerRecovery.done
	runtime.pointerRecovery.mu.Unlock()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("successful recovery did not finish")
	}
	calls := provider.cancelCalls.Load()
	if err := next.dispatch(context.Background(), pointerTestEvent("pointer_down")); err != nil {
		t.Fatal(err)
	}
	if provider.cancelCalls.Load() != calls {
		t.Fatal("completed recovery canceled a later contact")
	}
	if err := next.dispatch(context.Background(), pointerTestEvent("pointer_up")); err != nil {
		t.Fatal(err)
	}
}

func TestCoordinateDebugPointerValidatesAdvertisedCapabilitiesAfterAcquiring(t *testing.T) {
	old := mnk.NewHIDProvider(nil, nil, nil, nil, false, "qwerty", nil)
	runtime := &Runtime{tools: &ToolSet{mnkProvider: old}}
	advertised := pointerCapabilities(runtime, old)
	// The replacement has the same concrete provider type, but right-click now
	// means a long press. The old connection must never send it as a native click.
	runtime.tools.mnkProvider = mnk.NewHIDProvider(nil, nil, nil, nil, true, "qwerty", nil)
	session := &coordinatePointerSession{runtime: runtime, advertised: &advertised}
	defer session.cancel()
	if err := session.dispatch(context.Background(), pointerTestEvent("pointer_down")); err == nil || !strings.Contains(err.Error(), "configuration changed") {
		t.Fatalf("changed capabilities reached device: %v", err)
	}
	if !runtime.configOperations.TryLock() {
		t.Fatal("capability mismatch leaked the lock")
	}
	runtime.configOperations.Unlock()
	provider := mnk.NewMockProvider()
	runtime.tools.mnkProvider = provider
	advertised = pointerCapabilities(runtime, provider)
	if err := session.dispatch(context.Background(), pointerTestEvent("pointer_down")); err != nil {
		t.Fatalf("unchanged capabilities rejected: %v", err)
	}
}

func TestCoordinateDebugPointerRequiresCoordinatesAndRetainsQueuedTiming(t *testing.T) {
	for _, wire := range []string{`{"type":"pointer_down"}`, `{"type":"pointer_move","x":null,"y":0}`, `{"type":"pointer_up","x":0}`} {
		event := pointerTestEvent("pointer_down")
		body, _ := json.Marshal(event)
		var values map[string]json.RawMessage
		_ = json.Unmarshal(body, &values)
		delete(values, "x")
		delete(values, "y")
		var overrides map[string]json.RawMessage
		_ = json.Unmarshal([]byte(wire), &overrides)
		for k, v := range overrides {
			values[k] = v
		}
		body, _ = json.Marshal(values)
		// Decode into a fresh value so absent axes do not inherit fixture values.
		var decoded coordinatePointerEvent
		if err := json.Unmarshal(body, &decoded); err != nil {
			t.Fatal(err)
		}
		if err := validateCoordinatePointerMapping(decoded, mnk.NewMockProvider()); err == nil {
			t.Fatalf("missing coordinates accepted: %s", body)
		}
	}
	zero := pointerTestEvent("pointer_down")
	zero.X = pointerTestFloat(0)
	zero.Y = pointerTestFloat(0)
	if err := validateCoordinatePointerMapping(zero, mnk.NewMockProvider()); err != nil {
		t.Fatalf("explicit zero rejected: %v", err)
	}
	provider := mnk.NewMockProvider()
	session := &coordinatePointerSession{runtime: &Runtime{tools: &ToolSet{mnkProvider: provider}}}
	defer session.cancel()
	if err := session.dispatch(context.Background(), pointerTestEvent("pointer_down")); err != nil {
		t.Fatal(err)
	}
	up := pointerTestEvent("pointer_up")
	up.ElapsedMS = 80
	started := session.pressed
	if err := session.dispatch(context.Background(), up); err != nil {
		t.Fatal(err)
	}
	if time.Since(started) < 75*time.Millisecond {
		t.Fatal("queued hold was compressed into a short click")
	}
	if err := session.dispatch(context.Background(), pointerTestEvent("pointer_down")); err != nil {
		t.Fatal(err)
	}
	session.pressed = time.Now().Add(-30 * time.Second)
	move := pointerTestEvent("pointer_move")
	move.ElapsedMS = 30000
	ctx, cancel := context.WithDeadline(context.Background(), session.pressed.Add(30*time.Second))
	defer cancel()
	if err := session.dispatch(ctx, move); err == nil {
		t.Fatal("expired hold was allowed to continue processing input")
	}
}

type delayedPointerProvider struct {
	*mnk.MockProvider
	downAt, upAt time.Time
}

func (p *delayedPointerProvider) PointerDown(ctx context.Context, x, y float64, button string) error {
	if err := waitCoordinatePointerTime(ctx, time.Now().Add(50*time.Millisecond)); err != nil {
		return err
	}
	p.downAt = time.Now()
	return p.MockProvider.PointerDown(ctx, x, y, button)
}
func (p *delayedPointerProvider) PointerUp(ctx context.Context, x, y float64) error {
	p.upAt = time.Now()
	return p.MockProvider.PointerUp(ctx, x, y)
}
func TestCoordinateDebugPointerTimingExcludesDownPreparation(t *testing.T) {
	provider := &delayedPointerProvider{MockProvider: mnk.NewMockProvider()}
	session := &coordinatePointerSession{runtime: &Runtime{tools: &ToolSet{mnkProvider: provider}}}
	defer session.cancel()
	if err := session.dispatch(context.Background(), pointerTestEvent("pointer_down")); err != nil {
		t.Fatal(err)
	}
	up := pointerTestEvent("pointer_up")
	up.ElapsedMS = 80
	if err := session.dispatch(context.Background(), up); err != nil {
		t.Fatal(err)
	}
	if provider.upAt.Sub(provider.downAt) < 75*time.Millisecond {
		t.Fatal("device preparation compressed a queued hold")
	}
}

func TestCoordinateDebugPointerPinchRequiresExplicitCoordinates(t *testing.T) {
	for _, kind := range []string{"pinch_down", "pinch_move", "pinch_up"} {
		for _, point := range []string{`{"x":0,"y":0}`, `{"x":0}`, `{"y":0}`, `{"x":null,"y":0}`, `{"x":0,"y":null}`} {
			var event coordinatePointerEvent
			err := decodeCoordinatePointerEvent([]byte(`{"type":"`+kind+`","points":[`+point+`,{"x":900,"y":900}]}`), &event)
			if (err == nil) != (point == `{"x":0,"y":0}`) {
				t.Fatalf("%s %s: %v", kind, point, err)
			}
		}
	}
}

type changingTurnPointerProvider struct {
	*mnk.MockProvider
	turn      atomic.Int32
	blockNext atomic.Bool
	observed  chan struct{}
	resume    chan struct{}
}

func (p *changingTurnPointerProvider) IsTouchpad() bool { return true }
func (p *changingTurnPointerProvider) TouchpadTurn() mnk.TouchpadTurn {
	turn := mnk.TouchpadTurn(p.turn.Load())
	if p.blockNext.CompareAndSwap(true, false) {
		p.observed <- struct{}{}
		<-p.resume
	}
	return turn
}
func (p *changingTurnPointerProvider) SetTouchpadTurn(turn mnk.TouchpadTurn) {
	p.turn.Store(int32(turn))
}
func (p *changingTurnPointerProvider) HoldTouch(context.Context, float64, float64, func() error) error {
	return nil
}

func TestCoordinateDebugPointerRechecksDirectionAfterQueuedWait(t *testing.T) {
	p := &changingTurnPointerProvider{MockProvider: mnk.NewMockProvider(), observed: make(chan struct{}), resume: make(chan struct{})}
	p.SetTouchpadTurn(mnk.TouchpadTurnedLeft)
	s := &coordinatePointerSession{runtime: &Runtime{tools: &ToolSet{mnkProvider: p}}}
	defer s.cancel()
	e := pointerTestEvent("pointer_down")
	turn := mnk.TouchpadTurnedLeft
	e.Mapping.TouchpadTurn = &turn
	if err := s.dispatch(context.Background(), e); err != nil {
		t.Fatal(err)
	}
	e.Type, e.ElapsedMS = "pointer_move", 200
	p.blockNext.Store(true)
	result := make(chan error, 1)
	go func() { result <- s.dispatch(context.Background(), e) }()
	<-p.observed // The pre-wait validation still observed landscape.
	p.SetTouchpadTurn(mnk.TouchpadUpright)
	close(p.resume) // Return the captured landscape value only after the change.
	if err := <-result; err == nil {
		t.Fatal("queued motion used a stale direction")
	}
	if len(p.PointerEvents()) != 1 {
		t.Fatal("stale motion reached the device")
	}
}
