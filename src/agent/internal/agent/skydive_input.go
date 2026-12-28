package agent

import (
	"context"
	"errors"
	"math"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"aico-agent/internal/agent/mnk"
	"aico-agent/internal/agent/realtimevoice"
	"aico-agent/internal/agent/screen"
	"aico-agent/internal/agent/screenprovider"
)

// A Skydive cursor lives in the full encoded frame, including the black
// bars. MNK points live in the visible device rectangle, normalized to 1000.
type skydiveFrame struct {
	seq     string
	at      time.Time
	mapping mnk.CoordinateMapping
}

const skydiveFrameTTL = 2 * time.Second

// SkydiveInput shares the live preview's permission, pinned mapping and
// pointer recovery. A held contact keeps its lease across command batches;
// ordinary actions never reserve the device while waiting for the model.
type SkydiveInput struct {
	ctx    context.Context
	cancel context.CancelFunc
	frame  atomic.Pointer[skydiveFrame]

	mu        sync.Mutex
	control   coordinatePointerSession
	geometry  mnk.CoordinateMapping
	cursor    visualPoint
	hasCursor bool
	button    string
	modifiers []string
}

func (r *Runtime) NewSkydiveInput(parent context.Context) *SkydiveInput {
	ctx, cancel := context.WithCancel(parent)
	s := &SkydiveInput{ctx: ctx, cancel: cancel, control: coordinatePointerSession{runtime: r}}
	s.control.checkFrame = s.checkFrame
	context.AfterFunc(ctx, s.Reset)
	return s
}

// ObserveFrame runs on the video sender, never behind a slow device write.
func (s *SkydiveInput) ObserveFrame(meta *screenprovider.FrameMetadata) {
	if meta.Stale || meta.ActiveWidth < 2 || meta.ActiveHeight < 2 ||
		uint64(meta.ActiveX)+uint64(meta.ActiveWidth) > uint64(meta.Width) ||
		uint64(meta.ActiveY)+uint64(meta.ActiveHeight) > uint64(meta.Height) {
		s.frame.Store(nil)
		return
	}
	m := mnk.CoordinateMapping{
		Width: int(meta.Width), Height: int(meta.Height),
		Active: screen.ScreenActiveArea{Valid: true, X: int(meta.ActiveX), Y: int(meta.ActiveY),
			Width: int(meta.ActiveWidth), Height: int(meta.ActiveHeight)},
	}
	r := s.control.runtime
	if p, ok := videoControlTouchpad(mnkProviderFromRuntime(r)); ok {
		turn := p.TouchpadTurn()
		landscape := m.Active.Width > m.Active.Height
		if landscape != (turn != mnk.TouchpadUpright) {
			if meta.ActiveCached {
				s.frame.Store(nil)
				return
			}
			// Never turn the shared input provider under a Worker or a
			// held contact. A subsequent frame retries after the release.
			release, _, _ := r.devicePermission.tryAcquire("")
			if release == nil {
				s.frame.Store(nil)
				return
			}
			if tools := r.toolSnapshot(); tools != nil && tools.touchpadTurn != nil {
				tools.touchpadTurn.observeVideo(meta, true)
				turn = p.TouchpadTurn()
			}
			release()
			if landscape != (turn != mnk.TouchpadUpright) {
				s.frame.Store(nil)
				return
			}
		} else if !meta.ActiveCached && !r.devicePermission.workerActive() {
			// Even an unchanged orientation supersedes older preview samples.
			if tools := r.toolSnapshot(); tools != nil && tools.touchpadTurn != nil {
				tools.touchpadTurn.observeVideo(meta, false)
			}
		}
		m.TouchpadTurn = &turn
	}
	s.frame.Store(&skydiveFrame{seq: strconv.FormatUint(meta.Seq, 10), at: time.Now(), mapping: m})
}

func (s *SkydiveInput) HeldModifiers() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string{}, s.modifiers...)
}

func (s *SkydiveInput) Close() {
	s.cancel()
	s.Reset()
}

func (s *SkydiveInput) Reset() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.reset()
}

func (s *SkydiveInput) reset() {
	s.button, s.modifiers = "", nil
	s.hasCursor = false
	s.geometry = mnk.CoordinateMapping{}
	// cancel retries a failed lift and hands any remaining recovery to Runtime.
	_ = s.control.cancel()
}

func (s *SkydiveInput) freshFrame() *skydiveFrame {
	f := s.frame.Load()
	if f == nil || time.Since(f.at) > skydiveFrameTTL || s.ctx.Err() != nil {
		return nil
	}
	return f
}

func (s *SkydiveInput) checkFrame(mapping mnk.CoordinateMapping) error {
	f := s.freshFrame()
	if f == nil {
		return realtimevoice.ErrSkydiveFrame
	}
	if !reflect.DeepEqual(f.mapping, mapping) {
		return realtimevoice.ErrSkydiveGeometry
	}
	return nil
}

// A peer need not send another command after DOWN. Do not leave a pressed
// contact or a device lease behind if video stalls or the peer goes idle.
func (s *SkydiveInput) guardContact(pressed time.Time) {
	time.AfterFunc(250*time.Millisecond, func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.control.pressed != pressed {
			return
		}
		if s.checkFrame(s.geometry) != nil || time.Since(pressed) >= 10*time.Second {
			s.reset()
			return
		}
		s.guardContact(pressed)
	})
}

func (s *SkydiveInput) Execute(cmd realtimevoice.SkydiveCommand) (err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	defer func() {
		if err != nil {
			s.reset()
		}
	}()
	f := s.freshFrame()
	if f == nil {
		return realtimevoice.ErrSkydiveFrame
	}
	if t := cmd.PointerTrace; t != nil {
		m := f.mapping
		t.FrameSeq, t.FrameAgeMS = f.seq, time.Since(f.at).Milliseconds()
		t.Width, t.Height = m.Width, m.Height
		t.ActiveX, t.ActiveY = m.Active.X, m.Active.Y
		t.ActiveWidth, t.ActiveHeight = m.Active.Width, m.Active.Height
		t.CursorX, t.CursorY = s.cursor.X, s.cursor.Y
		if m.TouchpadTurn != nil {
			t.TouchpadTurn = m.TouchpadTurn.String()
		}
	}
	if !reflect.DeepEqual(s.geometry, f.mapping) {
		if s.button != "" || len(s.modifiers) != 0 {
			return realtimevoice.ErrSkydiveGeometry
		}
		s.geometry = f.mapping
		s.hasCursor = false
		s.cursor = visualPoint{float64(f.mapping.Width / 2), float64(f.mapping.Height / 2)}
		if t := cmd.PointerTrace; t != nil {
			t.CursorX, t.CursorY = s.cursor.X, s.cursor.Y
		}
	}
	if cmd.Path != nil {
		return errors.New("use from/to or held moves for dragging")
	}
	ctx, cancel := context.WithTimeout(s.ctx, 10*time.Second)
	defer cancel()
	e := coordinatePointerEvent{FrameSeq: f.seq, Mapping: f.mapping}
	button := cmd.Button
	if button == "" {
		button = mnk.ButtonLeft
	}
	if button != mnk.ButtonLeft && button != mnk.ButtonRight && button != mnk.ButtonMiddle {
		return errors.New("unsupported pointer button")
	}
	target := cmd.SkydivePoint
	start := s.cursor
	var from normalizedPoint
	if cmd.Type == "computer.drag" {
		if cmd.From != nil {
			if cmd.From.X == nil && cmd.From.Y == nil {
				return errors.New("empty drag origin")
			}
			start, from, err = s.resolve(*cmd.From, start, cmd.PointerTrace, true)
			if err != nil {
				return err
			}
		} else if !s.hasCursor {
			return errors.New("missing drag origin")
		}
		if cmd.To != nil {
			target = *cmd.To
		}
	}
	hasPoint := target.X != nil || target.Y != nil
	if !hasPoint && !s.hasCursor && (cmd.Type == "computer.click" || cmd.Type == "computer.hold" && cmd.Button != "") {
		return errors.New("missing pointer position")
	}
	down := cmd.Type == "computer.drag" && !hasPoint && cmd.To == nil ||
		cmd.Type == "computer.hold" && cmd.Button != ""
	if s.button != "" || down {
		return s.contact(ctx, e, cmd, start, target, button)
	}

	if err := s.control.acquire(ctx); err != nil {
		return errors.Join(realtimevoice.ErrSkydiveDevice, err)
	}
	defer s.control.release()
	p := s.control.provider
	if err := s.control.validateMapping(e); err != nil {
		return err
	}
	ctx = mnk.WithCoordinateMapping(ctx, f.mapping)
	switch cmd.Type {
	case "computer.hold", "computer.release", "computer.press", "computer.hotkey", "computer.text":
		return s.keyboard(ctx, cmd)
	}
	if len(s.modifiers) != 0 {
		return errors.New("modified pointer input is unavailable")
	}
	touch := s.control.runtime.devicePointerModeFromState() != "absolute"
	if cmd.Type == "computer.scroll" {
		return skydiveScroll(ctx, p, cmd, touch)
	}
	pixel, point, err := s.resolve(target, start, cmd.PointerTrace, false)
	if err != nil {
		return err
	}
	switch cmd.Type {
	case "computer.move":
		if !hasPoint {
			return errors.New("missing movement target")
		}
		// Direct touch has no hover. Move the virtual cursor for the next tap.
		if !touch {
			err = p.Move(ctx, point.X, point.Y)
		}
	case "computer.click":
		count := 1
		if cmd.Count != nil {
			count = *cmd.Count
		} else if cmd.Clicks != nil {
			count = *cmd.Clicks
		}
		switch {
		case touch && button == mnk.ButtonRight && count == 1:
			err = p.Click(ctx, point.X, point.Y, mnk.ButtonLeft, 650)
		case touch && button != mnk.ButtonLeft:
			return errors.New("unsupported touch button")
		case count == 1:
			err = p.Click(ctx, point.X, point.Y, button, 0)
		case count == 2:
			err = p.DoubleClick(ctx, point.X, point.Y, button)
		default:
			return errors.New("unsupported click count")
		}
	case "computer.drag":
		if !hasPoint || touch && button != mnk.ButtonLeft {
			return errors.New("invalid drag")
		}
		if cmd.From == nil {
			_, from, err = s.resolve(realtimevoice.SkydivePoint{}, start, cmd.PointerTrace, true)
			if err != nil {
				return err
			}
		}
		err = p.Swipe(ctx, [][2]float64{{from.X, from.Y}, {point.X, point.Y}}, button)
	default:
		return errors.New("unsupported Skydive command")
	}
	if err == nil {
		s.cursor, s.hasCursor = pixel, true
	}
	return err
}

func (s *SkydiveInput) contact(ctx context.Context, e coordinatePointerEvent, cmd realtimevoice.SkydiveCommand, start visualPoint, target realtimevoice.SkydivePoint, button string) error {
	if len(s.modifiers) != 0 {
		return errors.New("modified pointer input is unavailable")
	}
	switch {
	case s.button == "":
		e.Type, e.Button = "pointer_down", button
	case cmd.Type == "computer.move" && (target.X != nil || target.Y != nil):
		e.Type = "pointer_move"
	case cmd.Type == "computer.release" && cmd.Key == "" && cmd.Character == "" && (cmd.Button == "" || cmd.Button == s.button):
		e.Type = "pointer_up"
	default:
		return errors.New("unexpected command while dragging")
	}
	pixel, point, err := s.resolve(target, start, cmd.PointerTrace, false)
	if err != nil {
		return err
	}
	e.X, e.Y = &point.X, &point.Y
	if err := s.control.dispatch(ctx, e); err != nil {
		return err
	}
	s.cursor, s.hasCursor = pixel, true
	if e.Type == "pointer_down" {
		s.button = button
		s.guardContact(s.control.pressed)
	} else if e.Type == "pointer_up" {
		s.button = ""
	}
	return nil
}

func (s *SkydiveInput) resolve(target realtimevoice.SkydivePoint, start visualPoint, trace *realtimevoice.SkydivePointerTrace, origin bool) (visualPoint, normalizedPoint, error) {
	x, y, err := target.Resolve(start.X, start.Y)
	if err != nil {
		return visualPoint{}, normalizedPoint{}, errors.Join(realtimevoice.ErrSkydiveCoordinates, err)
	}
	mapped := realtimevoice.SkydiveMappedPoint{PixelX: math.Round(x), PixelY: math.Round(y)}
	a := s.geometry.Active
	px, py := mapped.EdgePosition(a.X, a.Y, a.Width, a.Height)
	pixel := visualPoint{px, py}
	point, err := (visualFrame{a.Width, a.Height}).normalize(visualPoint{pixel.X - float64(a.X), pixel.Y - float64(a.Y)})
	if trace != nil {
		mapped.NormalizedX, mapped.NormalizedY, mapped.Valid = point.X, point.Y, err == nil
		if origin {
			trace.From = &mapped
		} else {
			trace.Target = &mapped
		}
	}
	if err != nil {
		return visualPoint{}, normalizedPoint{}, errors.Join(realtimevoice.ErrSkydiveCoordinates, err)
	}
	return pixel, point, nil
}

func skydiveScroll(ctx context.Context, p mnk.Provider, cmd realtimevoice.SkydiveCommand, touch bool) error {
	ticks := func(delta, alternate *float64) float64 {
		if delta == nil {
			delta = alternate
		}
		if delta == nil || *delta == 0 {
			return 0
		}
		return math.Copysign(min(10, max(1, math.RoundToEven(math.Abs(*delta)/40))), *delta)
	}
	if cmd.DY == nil && cmd.DeltaY == nil && cmd.Y != nil {
		_, y, err := cmd.Resolve(0, 0)
		if err != nil {
			return err
		}
		cmd.DY = &y
	}
	dx, dy := ticks(cmd.DX, cmd.DeltaX), ticks(cmd.DY, cmd.DeltaY)
	if dx == 0 && dy == 0 {
		return errors.New("missing scroll distance")
	}
	if t := cmd.PointerTrace; t != nil {
		t.ScrollX, t.ScrollY = int(dx), int(dy)
	}
	if !touch {
		return p.Scroll(ctx, int(dx), int(dy))
	}
	// Negative vertical deltas scroll down: move the finger upwards.
	return p.Swipe(ctx, [][2]float64{{500 - dx*40, 500 - dy*40}, {500 + dx*40, 500 + dy*40}}, mnk.ButtonLeft)
}

func skydiveKey(key string) string {
	switch key = strings.ToLower(key); key {
	case "command", "meta", "win", "cmd":
		return "cmd"
	case "alt", "option":
		return "option"
	case "control":
		return "ctrl"
	case "return", "\n", "\r":
		return "enter"
	case "esc":
		return "escape"
	case " ":
		return "space"
	case "page_up":
		return "pageup"
	case "page_down":
		return "pagedown"
	}
	return strings.TrimPrefix(key, "arrow")
}

func (s *SkydiveInput) keyboard(ctx context.Context, cmd realtimevoice.SkydiveCommand) error {
	key := skydiveKey(firstNonEmpty(cmd.Character, cmd.Key))
	if cmd.Type == "computer.hold" || cmd.Type == "computer.release" {
		if cmd.Button != "" {
			return errors.New("no pointer button held")
		}
		if cmd.Type == "computer.release" && key == "" {
			s.modifiers = nil
			return nil
		}
		switch key {
		case "cmd", "option", "shift", "ctrl":
		default:
			return errors.New("only keyboard modifiers can be held")
		}
		// MNK sends complete chords. Never leave physical keys down.
		i := slices.Index(s.modifiers, key)
		if cmd.Type == "computer.hold" && i == -1 {
			s.modifiers = append(s.modifiers, key)
		} else if cmd.Type == "computer.release" && i != -1 {
			s.modifiers = slices.Delete(s.modifiers, i, i+1)
		}
		return nil
	}
	r, p := s.control.runtime, s.control.provider
	platform := r.devicePlatformFromState()
	if cmd.Type == "computer.text" || cmd.Type == "computer.press" && cmd.Character != "" && len(s.modifiers) == 0 {
		text := cmd.Text
		if cmd.Type == "computer.press" {
			text = cmd.Character
			if len([]rune(text)) != 1 {
				return errors.New("expected one character")
			}
		}
		if len(s.modifiers) != 0 || mnk.ValidateInsertionText(text) != nil {
			return errors.New("invalid text input")
		}
		return s.typeText(ctx, platform, text)
	}
	keys := slices.Clone(s.modifiers)
	if cmd.Type == "computer.hotkey" {
		if cmd.Name == "spotlight" && (platform == "ios" || platform == "macos") {
			keys = append(keys, "cmd", "space")
		} else {
			keys = append(keys, cmd.Keys...)
		}
	} else {
		keys = append(keys, key)
	}
	for i, k := range keys {
		keys[i] = skydiveKey(k)
		switch keys[i] {
		case "cmd":
			keys[i] = "meta"
		case "option":
			keys[i] = "alt"
		}
	}
	if len(keys) == 1 && platform == "android" {
		switch keys[0] {
		case "escape":
			return p.Keypress(ctx, []string{mnk.KeyAndroidBack})
		case "home":
			return p.Keypress(ctx, []string{mnk.KeyAndroidHome})
		}
	}
	if len(keys) == 1 && keys[0] == "escape" {
		return p.Keypress(ctx, keys)
	}
	if err := validateCoordinateKeyboardEvent(coordinatePointerEvent{Type: "keyboard_tap", Keys: keys}); err != nil {
		return err
	}
	return p.Keypress(ctx, keys)
}

func (s *SkydiveInput) typeText(ctx context.Context, platform, text string) error {
	r, p := s.control.runtime, s.control.provider
	if strings.IndexFunc(text, func(ch rune) bool { return ch > 127 }) < 0 {
		writer := coordinateKeyboardTextProvider(r, p)
		if writer == nil || len(text) > 128 {
			return errors.New("keyboard text unavailable or too long")
		}
		return writer.KeyboardText(ctx, text)
	}
	// ADBKeyboard supports UTF-8. Otherwise use an already reachable
	// companion clipboard, without app switching or model verification.
	tools := r.toolSnapshot()
	if tools.textInputHW != nil {
		if t, ok := tools.textInputHW.keyboardText.(*KeyboardTextTool); ok && t.adb != nil {
			return t.adb.Text(ctx, text)
		}
	}
	bridge := tools.enterTextBridge
	phone := bridge.currentBridge()
	if phone == nil || !bridge.canUseClipboardFirst(platform, text) {
		return errors.New("Unicode input requires ADBKeyboard or Phone Bridge")
	}
	if err := bridge.writeClipboard(ctx, phone, text); err != nil {
		return err
	}
	if err := s.checkFrame(s.geometry); err != nil {
		return err
	}
	return p.Keypress(ctx, keyboardPasteKeys(platform))
}
