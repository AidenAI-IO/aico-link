package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"reflect"
	"sync"
	"time"

	"aico-agent/internal/agent/mnk"
	"aico-agent/internal/logging"
	"nhooyr.io/websocket"
)

type coordinatePointerEvent struct {
	ID        uint64                `json:"id"`
	Type      string                `json:"type"`
	FrameSeq  string                `json:"frame_seq,omitempty"`
	Mapping   mnk.CoordinateMapping `json:"mapping,omitempty"`
	X         *float64              `json:"x,omitempty"`
	Y         *float64              `json:"y,omitempty"`
	Button    string                `json:"button,omitempty"`
	ElapsedMS int                   `json:"elapsed_ms,omitempty"`
	Action    string                `json:"action,omitempty"`
	Points    []mnk.Point           `json:"points,omitempty"`
	Keys      []string              `json:"keys,omitempty"`
	Text      string                `json:"text,omitempty"`
}

func decodeCoordinatePointerEvent(body []byte, event *coordinatePointerEvent) error {
	wire := struct {
		*coordinatePointerEvent
		Points []struct {
			X *float64 `json:"x"`
			Y *float64 `json:"y"`
		} `json:"points"`
	}{coordinatePointerEvent: event}
	decoder := json.NewDecoder(bytes.NewReader(body))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&wire); err != nil {
		return err
	}
	if err := decoder.Decode(&struct{}{}); err != io.EOF {
		return errors.New("invalid input envelope")
	}
	for _, point := range wire.Points {
		if point.X == nil || point.Y == nil {
			return errors.New("pinch points require both x and y")
		}
		event.Points = append(event.Points, mnk.Point{X: *point.X, Y: *point.Y})
	}
	return nil
}

// Failed disconnect releases remain runtime-owned. Recovery takes the same
// input/configuration locks as a new press, so a late retry cannot lift a later
// contact. No goroutine retains those locks while waiting for a device to return.
type coordinatePointerRecovery struct {
	mu      sync.Mutex
	pointer mnk.LivePointerProvider
	running bool
	closed  bool
	stop    context.CancelFunc
	done    chan struct{}
}

// The result reports whether recovery actually released a pending contact.
func (r *Runtime) recoverCoordinatePointer(ctx context.Context) (bool, error) {
	recovery := &r.pointerRecovery
	recovery.mu.Lock()
	defer recovery.mu.Unlock()
	if recovery.pointer == nil {
		return false, nil
	}
	if err := recovery.pointer.PointerCancel(ctx); err != nil {
		return false, fmt.Errorf("previous pointer release is still pending: %w", err)
	}
	recovery.pointer = nil
	return true, nil
}

func (r *Runtime) queueCoordinatePointerRecovery(pointer mnk.LivePointerProvider) {
	recovery := &r.pointerRecovery
	recovery.mu.Lock()
	defer recovery.mu.Unlock()
	recovery.pointer = pointer
	if recovery.running || recovery.closed {
		return
	}
	recovery.running = true
	ctx, cancel := context.WithCancel(context.Background())
	recovery.stop = cancel
	recovery.done = make(chan struct{})
	go func() {
		defer cancel()
		defer close(recovery.done)
		for {
			attempt, cancelAttempt := context.WithTimeout(ctx, 2*time.Second)
			unlock, err := r.lockRun(attempt)
			if err == nil {
				if r.configOperations.TryRLock() {
					if release, _, _ := r.devicePermission.tryAcquire(""); release != nil {
						_, _ = r.recoverCoordinatePointer(attempt)
						release()
					}
					r.configOperations.RUnlock()
				}
				unlock()
			}
			cancelAttempt()
			recovery.mu.Lock()
			finished := recovery.pointer == nil || ctx.Err() != nil
			if finished {
				recovery.running = false
			}
			recovery.mu.Unlock()
			if finished {
				return
			}
			timer := time.NewTimer(time.Second)
			select {
			case <-ctx.Done():
				timer.Stop()
			case <-timer.C:
			}
		}
	}()
}

func (r *Runtime) closeCoordinatePointerRecovery() {
	recovery := &r.pointerRecovery
	recovery.mu.Lock()
	recovery.closed = true
	stop, done := recovery.stop, recovery.done
	recovery.mu.Unlock()
	if stop != nil {
		stop()
	}
	if done != nil {
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			logging.Warnf("agent", "video-control", "pointer recovery did not stop before shutdown")
		}
	}
}

type coordinatePointerCapabilities struct {
	platform     string
	rightMode    string
	live         bool
	pinch        bool
	keyboardText bool
	providerType reflect.Type
}

func pointerCapabilities(runtime *Runtime, provider mnk.Provider) coordinatePointerCapabilities {
	_, live := provider.(mnk.LivePointerProvider)
	mode := "unavailable"
	if p, ok := provider.(interface{ PointerRightClickMode() string }); ok {
		mode = p.PointerRightClickMode()
	}
	pinch, ok := provider.(mnk.LivePinchProvider)
	return coordinatePointerCapabilities{platform: runtime.devicePlatformFromState(), rightMode: mode, live: live,
		pinch: ok && pinch.SupportsLivePinch(), keyboardText: coordinateKeyboardTextProvider(runtime, provider) != nil,
		providerType: reflect.TypeOf(provider)}
}

// One connection owns one pressed contact. Hold the run gate, configuration
// lock and device permission through cleanup, never for an idle viewer.
type coordinatePointerSession struct {
	runtime        *Runtime
	checkFrame     func(mnk.CoordinateMapping) error
	provider       mnk.Provider
	pointer        mnk.LivePointerProvider
	mapping        mnk.CoordinateMapping
	unlock         func()
	pressed        time.Time // safety limit starts before device setup
	contactStarted time.Time // queued motion timing starts after DOWN succeeds
	advertised     *coordinatePointerCapabilities
	elapsedMS      int
	pinching       bool
	keyboardBatch  *iosKeyboardIsolationBatch
	keyboardIdleAt time.Time
}

func (s *coordinatePointerSession) acquire(ctx context.Context) error {
	lockCtx, cancel := context.WithTimeout(ctx, 100*time.Millisecond)
	defer cancel()
	unlock, err := s.runtime.lockRun(lockCtx)
	if err != nil {
		return errors.New("device input is busy")
	}
	if !s.runtime.configOperations.TryRLock() {
		unlock()
		return errors.New("device configuration is changing")
	}
	release, _, _ := s.runtime.devicePermission.tryAcquire("")
	if release == nil {
		s.runtime.configOperations.RUnlock()
		unlock()
		return errors.New("device input is busy")
	}
	s.unlock = func() { release(); s.runtime.configOperations.RUnlock(); unlock() }
	s.provider = mnkProviderFromRuntime(s.runtime)
	if s.provider == nil {
		s.release()
		return errors.New("mnk provider not configured")
	}
	if s.advertised != nil && pointerCapabilities(s.runtime, s.provider) != *s.advertised {
		s.release()
		return errors.New("device configuration changed; reconnect control")
	}
	if _, err := s.runtime.recoverCoordinatePointer(ctx); err != nil {
		s.release()
		return err
	}
	return nil
}

func (s *coordinatePointerSession) release() {
	if s.unlock != nil {
		s.unlock()
	}
	s.unlock, s.provider, s.pointer = nil, nil, nil
	s.pressed = time.Time{}
	s.pinching = false
}

func (s *coordinatePointerSession) cancel() error {
	defer s.release()
	if s.keyboardBatch != nil {
		return s.releaseKeyboard()
	}
	if s.pointer == nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	err := s.pointer.PointerCancel(ctx)
	if err != nil && ctx.Err() == nil {
		err = s.pointer.PointerCancel(ctx)
	}
	if err != nil {
		s.runtime.queueCoordinatePointerRecovery(s.pointer)
	}
	return err
}

func validateCoordinatePointerMapping(e coordinatePointerEvent, provider mnk.Provider) error {
	if e.Type == "pinch_down" || e.Type == "pinch_move" || e.Type == "pinch_up" {
		if len(e.Points) != 2 || e.X != nil || e.Y != nil || (e.Button != "" && e.Button != mnk.ButtonLeft) {
			return errors.New("pinch requires exactly two points and the left button")
		}
		for _, point := range e.Points {
			one := e
			one.Type, one.Points, one.X, one.Y = "pointer_move", nil, &point.X, &point.Y
			if err := validateCoordinatePointerMapping(one, provider); err != nil {
				return err
			}
		}
		return nil
	}
	if len(e.Points) != 0 {
		return errors.New("points are only valid for pinch events")
	}
	x, y := 0.0, 0.0
	if e.Type == "pointer_down" || e.Type == "pointer_move" || e.Type == "pointer_up" {
		if e.X == nil || e.Y == nil {
			return errors.New("pointer events require both x and y")
		}
		x, y = *e.X, *e.Y
	}
	if e.ElapsedMS < 0 || e.ElapsedMS > 30000 {
		return errors.New("invalid pointer event time")
	}
	if !validCoordinateControlRequest(coordinateControlRequest{
		FrameSeq: e.FrameSeq, Mapping: e.Mapping,
		Gesture: mnk.MNKRequest{Operation: "click", Click: &mnk.ClickParams{X: x, Y: y}},
	}) {
		return errors.New("invalid pointer coordinate or frame mapping")
	}
	if touchpad, ok := videoControlTouchpad(provider); ok {
		if e.Mapping.TouchpadTurn == nil || *e.Mapping.TouchpadTurn != touchpad.TouchpadTurn() {
			return errors.New("touchpad direction changed; wait for a new video frame")
		}
	}
	return nil
}

func (s *coordinatePointerSession) validateMapping(e coordinatePointerEvent) error {
	if err := validateCoordinatePointerMapping(e, s.provider); err != nil {
		return err
	}
	// Acquiring the lease may have waited for a pending pointer release.
	if s.checkFrame != nil {
		return s.checkFrame(e.Mapping)
	}
	return nil
}

func (s *coordinatePointerSession) dispatch(ctx context.Context, e coordinatePointerEvent) error {
	switch e.Type {
	case "ping":
		return nil
	case "pointer_cancel":
		return s.cancel()
	case "keyboard_tap", "keyboard_text":
		return s.keyboard(ctx, e)
	case "keyboard_release":
		return s.releaseKeyboard()
	case "pointer_down", "pinch_down", "navigation":
		if s.keyboardBatch != nil {
			if err := s.releaseKeyboard(); err != nil {
				return err
			}
		}
		if s.unlock != nil {
			return errors.New("release the current pointer first")
		}
		if err := s.acquire(ctx); err != nil {
			return err
		}
		if err := s.validateMapping(e); err != nil {
			s.release()
			return err
		}
		s.mapping = e.Mapping
		if e.Type == "navigation" {
			defer s.release()
			return runCoordinateNavigation(mnk.WithCoordinateMapping(ctx, e.Mapping), s.provider, s.runtime.devicePlatformFromState(), e.Action)
		}
		if e.Button != mnk.ButtonLeft && e.Button != mnk.ButtonRight && e.Button != mnk.ButtonMiddle {
			s.release()
			return errors.New("invalid pointer button")
		}
		var ok bool
		s.pointer, ok = s.provider.(mnk.LivePointerProvider)
		if !ok {
			s.release()
			return errors.New("live pointer input is unavailable for this provider")
		}
		if e.ElapsedMS != 0 {
			return errors.New("pointer down must start at elapsed_ms zero")
		}
		s.elapsedMS = 0
		s.pressed = time.Now()
		if e.Type == "pinch_down" {
			pinch, ok := s.provider.(mnk.LivePinchProvider)
			if !ok || !pinch.SupportsLivePinch() {
				return errors.New("two-finger input is unavailable for this provider")
			}
			s.pinching = true
			if err := pinch.PinchDown(mnk.WithCoordinateMapping(ctx, s.mapping), [2]mnk.Point{e.Points[0], e.Points[1]}); err != nil {
				return err
			}
			s.contactStarted = time.Now()
			return nil
		}
		if err := s.pointer.PointerDown(mnk.WithCoordinateMapping(ctx, s.mapping), *e.X, *e.Y, e.Button); err != nil {
			return err // the connection owner releases even a partially written press
		}
		s.contactStarted = time.Now()
		return nil
	case "pointer_move", "pointer_up", "pinch_move", "pinch_up":
		if s.pointer == nil {
			return errors.New("pointer is not down")
		}
		pinching := e.Type == "pinch_move" || e.Type == "pinch_up"
		if pinching != s.pinching {
			return errors.New("pointer contact mode changed; release before switching")
		}
		if err := validateCoordinatePointerMapping(e, s.provider); err != nil {
			return err
		}
		if !reflect.DeepEqual(e.Mapping, s.mapping) {
			return errors.New("screen geometry changed; pointer canceled")
		}
		if e.ElapsedMS < s.elapsedMS {
			return errors.New("out-of-order pointer event time")
		}
		// Preserve a queued contact's hold/move timing relative to its actual
		// device press. Network delays can extend a hold, never compress it.
		if err := waitCoordinatePointerTime(ctx, s.contactStarted.Add(time.Duration(e.ElapsedMS)*time.Millisecond)); err != nil {
			return err
		}
		if err := validateCoordinatePointerMapping(e, s.provider); err != nil {
			return err
		}
		s.elapsedMS = e.ElapsedMS
		// Scheduled waits use the contact deadline; device I/O gets its own
		// bounded timeout only once the event is due.
		deadline := time.Now().Add(3 * time.Second)
		if limit := s.pressed.Add(30 * time.Second); limit.Before(deadline) {
			deadline = limit
		}
		ioCtx, cancel := context.WithDeadline(ctx, deadline)
		defer cancel()
		ctx = mnk.WithCoordinateMapping(ioCtx, s.mapping)
		if pinching {
			pinch := s.provider.(mnk.LivePinchProvider)
			points := [2]mnk.Point{e.Points[0], e.Points[1]}
			if e.Type == "pinch_move" {
				return pinch.PinchMove(ctx, points)
			}
			if err := pinch.PinchUp(ctx, points); err != nil {
				return err
			}
			s.release()
			return nil
		}
		if e.Type == "pointer_move" {
			return s.pointer.PointerMove(ctx, *e.X, *e.Y)
		}
		if err := s.pointer.PointerUp(ctx, *e.X, *e.Y); err != nil {
			return err
		}
		s.release()
		return nil
	default:
		return errors.New("unknown pointer event")
	}
}

func waitCoordinatePointerTime(ctx context.Context, at time.Time) error {
	wait := time.Until(at)
	if wait <= 0 {
		return ctx.Err()
	}
	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func coordinateNavigationActions(platform string) []string {
	switch platform {
	case "android":
		return []string{"back", "home", "app_switch"}
	case "ios":
		return []string{"home", "app_switch"}
	default:
		return []string{}
	}
}

func runCoordinateNavigation(ctx context.Context, provider mnk.Provider, platform, action string) error {
	allowed := false
	for _, name := range coordinateNavigationActions(platform) {
		allowed = allowed || name == action
	}
	if !allowed {
		return errors.New("navigation action is unavailable on this platform")
	}
	_, binding, ok := globalQuickActions.lookup(action, platform)
	if !ok || bindingStatus(binding) != quickActionStatusActive || len(binding.Steps) != 0 {
		return errors.New("navigation binding is unavailable")
	}
	if binding.Release == quickActionReleaseFlick {
		ctx = mnk.WithFlickRelease(ctx)
	}
	switch binding.Tool {
	case "keyboard_tap":
		var input struct {
			Keys []string `json:"keys"`
		}
		if err := json.Unmarshal(binding.Input, &input); err != nil {
			return err
		}
		return provider.Keypress(ctx, input.Keys)
	case "touch_gesture":
		_, err := mnk.NewTouchGestureToolAdapter(provider).Call(ctx, string(binding.Input))
		return err
	default:
		return fmt.Errorf("unsupported navigation tool %q", binding.Tool)
	}
}

func (s *Server) handleCoordinateDebugPointer(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet || s.runtime == nil {
		http.Error(w, "live control unavailable", http.StatusServiceUnavailable)
		return
	}
	// HTTP read deadlines must not expire an otherwise healthy upgraded session.
	_ = http.NewResponseController(w).SetReadDeadline(time.Time{})
	conn, err := websocket.Accept(w, r, nil)
	if err != nil {
		return
	}
	defer conn.Close(websocket.StatusNormalClosure, "control closed")
	conn.SetReadLimit(4096)
	session := &coordinatePointerSession{runtime: s.runtime}
	defer func() {
		if err := session.cancel(); err != nil {
			logging.Warnf("agent", "video-control", "disconnect pointer release failed: %v", err)
		}
	}()
	write := func(value any) error {
		ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
		defer cancel()
		body, err := json.Marshal(value)
		if err != nil {
			return err
		}
		return conn.Write(ctx, websocket.MessageText, body)
	}
	s.runtime.configOperations.RLock()
	provider := mnkProviderFromRuntime(s.runtime)
	capabilities := pointerCapabilities(s.runtime, provider)
	session.advertised = &capabilities
	s.runtime.configOperations.RUnlock()
	if err := write(map[string]any{"type": "ready", "live": capabilities.live, "platform": capabilities.platform,
		"actions": coordinateNavigationActions(capabilities.platform), "right_click": capabilities.rightMode, "pinch": capabilities.pinch,
		"keyboard": provider != nil, "keyboard_text": capabilities.keyboardText}); err != nil {
		return
	}

	// Keep reading while dispatch waits or writes. A close immediately cancels
	// the in-flight event, while this goroutine never touches device state.
	connectionCtx, cancelConnection := context.WithCancel(r.Context())
	defer cancelConnection()
	events := make(chan coordinatePointerEvent, 16)
	go func() {
		defer cancelConnection()
		defer close(events)
		var lastID uint64
		for {
			readCtx, cancel := context.WithTimeout(connectionCtx, 15*time.Second)
			kind, body, err := conn.Read(readCtx)
			cancel()
			if err != nil {
				return
			}
			var event coordinatePointerEvent
			if kind != websocket.MessageText || decodeCoordinatePointerEvent(body, &event) != nil || event.ID <= lastID {
				cancelConnection()
				_ = conn.Close(websocket.StatusPolicyViolation, "invalid or out-of-order input")
				return
			}
			lastID = event.ID
			select {
			case events <- event:
			case <-connectionCtx.Done():
				return
			default:
				cancelConnection()
				_ = conn.Close(websocket.StatusPolicyViolation, "control queue full")
				return
			}
		}
	}()
	for !s.closing.Load() {
		deadline := time.Now().Add(30 * time.Second)
		if !session.pressed.IsZero() {
			deadline = session.pressed.Add(30 * time.Second)
		}
		if session.keyboardBatch != nil && session.keyboardIdleAt.Before(deadline) {
			deadline = session.keyboardIdleAt
		}
		waitCtx, cancelWait := context.WithDeadline(connectionCtx, deadline)
		var event coordinatePointerEvent
		select {
		case <-waitCtx.Done():
			cancelWait()
			if connectionCtx.Err() == nil && session.keyboardBatch != nil && !time.Now().Before(session.keyboardIdleAt) {
				if err := session.releaseKeyboard(); err != nil {
					return
				}
				continue
			}
			return
		case next, ok := <-events:
			cancelWait()
			if !ok || connectionCtx.Err() != nil {
				return
			}
			event = next
		}
		dispatchDeadline := time.Now().Add(3 * time.Second)
		if !session.pressed.IsZero() {
			limit := session.pressed.Add(30 * time.Second)
			if event.Type == "pointer_move" || event.Type == "pointer_up" || event.Type == "pinch_move" || event.Type == "pinch_up" || limit.Before(dispatchDeadline) {
				dispatchDeadline = limit
			}
		}
		ctx, cancel := context.WithDeadline(connectionCtx, dispatchDeadline)
		err = nil
		// Input is checked again after acquire, under its retained read lock.
		// An idle heartbeat also refreshes the connection's capabilities.
		if session.unlock == nil && event.Type == "ping" {
			if !s.runtime.configOperations.TryRLock() {
				err = errors.New("device configuration is changing; reconnect control")
			} else {
				if pointerCapabilities(s.runtime, mnkProviderFromRuntime(s.runtime)) != capabilities {
					err = errors.New("device configuration changed; reconnect control")
				}
				s.runtime.configOperations.RUnlock()
			}
		}
		if err == nil {
			err = session.dispatch(ctx, event)
		}
		cancel()
		if !session.pressed.IsZero() && !time.Now().Before(session.pressed.Add(30*time.Second)) {
			err = errors.New("pointer hold limit reached")
		}
		response := map[string]any{"type": "ack", "id": event.ID, "success": err == nil}
		if err != nil {
			cleanupErr := session.cancel()
			response["error"] = err.Error()
			if cleanupErr != nil {
				response["error"] = err.Error() + "; release failed: " + cleanupErr.Error()
			}
		}
		if connectionCtx.Err() != nil {
			return
		}
		if err := write(response); err != nil {
			return
		}
	}
}
