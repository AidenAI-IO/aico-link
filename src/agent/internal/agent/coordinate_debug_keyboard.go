package agent

import (
	"context"
	"errors"
	"fmt"
	"time"

	"aico-agent/internal/agent/mnk"
)

const coordinateKeyboardIdleTimeout = 1200 * time.Millisecond

// Keyboard messages are bounded, complete taps or short ASCII batches. They
// share the pointer queue and device permission, without persistent key state.
func coordinateKeyboardTextProvider(runtime *Runtime, provider mnk.Provider) mnk.TextProvider {
	if runtime != nil {
		if tools := runtime.toolSnapshot(); tools != nil && tools.textInputHW != nil {
			if text, ok := tools.textInputHW.keyboardText.(*KeyboardTextTool); ok && text != nil {
				return coordinateManualKeyboardText{text}
			}
			if text, ok := tools.textInputHW.keyboardText.(mnk.TextProvider); ok {
				return text
			}
		}
	}
	text, _ := provider.(mnk.TextProvider)
	return text
}

// Manual input must preserve exactly what the user typed. Model-facing text
// heuristics (for example, rejecting spaced romanization) do not apply here.
type coordinateManualKeyboardText struct{ tool *KeyboardTextTool }

func (m coordinateManualKeyboardText) KeyboardText(ctx context.Context, text string) error {
	t := m.tool
	if unsupported := unsupportedKeyboardTextRunes(t.keyboardLayout, text); len(unsupported) != 0 {
		return fmt.Errorf("unsupported characters for the configured keyboard layout: %q", string(unsupported))
	}
	if t.textProvider != nil {
		return t.textProvider.KeyboardText(ctx, text)
	}
	if t.adb != nil {
		return t.adb.Text(ctx, text)
	}
	if t.dev == nil {
		return errors.New("keyboard device is unavailable")
	}
	return t.typeHIDText(ctx, text)
}

func validCoordinateKeyboardKey(key string) bool {
	if len(key) == 1 && ((key[0] >= 'a' && key[0] <= 'z') || (key[0] >= '0' && key[0] <= '9')) {
		return true
	}
	switch key {
	case "enter", "tab", "backspace", "delete", "insert", "space",
		"up", "down", "left", "right", "home", "end", "pageup", "pagedown",
		"minus", "equal", "leftbrace", "rightbrace", "backslash", "semicolon", "apostrophe", "grave", "comma", "dot", "slash",
		"f1", "f2", "f3", "f4", "f5", "f6", "f7", "f8", "f9", "f10", "f11", "f12":
		return true
	}
	return false
}

func validateCoordinateKeyboardEvent(e coordinatePointerEvent) error {
	if e.X != nil || e.Y != nil || len(e.Points) != 0 || e.Button != "" || e.Action != "" || e.ElapsedMS != 0 {
		return errors.New("keyboard input cannot include pointer or navigation fields")
	}
	if e.Type == "keyboard_text" {
		if len(e.Keys) != 0 || len(e.Text) == 0 || len(e.Text) > 16 {
			return errors.New("keyboard text requires 1–16 ASCII characters")
		}
		for _, ch := range e.Text {
			if (ch < 32 || ch > 126) && ch != '\n' && ch != '\t' {
				return errors.New("use the device input method for non-ASCII text")
			}
		}
		return nil
	}
	if len(e.Keys) == 0 || len(e.Keys) > 5 || e.Text != "" {
		return errors.New("keyboard tap requires one key and optional modifiers")
	}
	seen, ordinary := map[string]bool{}, 0
	for _, key := range e.Keys {
		if seen[key] {
			return errors.New("duplicate keyboard key")
		}
		seen[key] = true
		switch key {
		case "ctrl", "alt", "shift", "meta":
		default:
			if !validCoordinateKeyboardKey(key) {
				return errors.New("unsupported keyboard key")
			}
			ordinary++
		}
	}
	if ordinary != 1 {
		return errors.New("keyboard tap requires exactly one non-modifier key")
	}
	return nil
}

func (s *coordinatePointerSession) releaseKeyboard() error {
	if s.keyboardBatch == nil {
		return nil
	}
	batch := s.keyboardBatch
	s.keyboardBatch = nil
	s.keyboardIdleAt = time.Time{}
	defer s.release()
	if !batch.attached {
		return nil
	}
	defer batch.controller.release()
	return batch.controller.detachLocked()
}

func (s *coordinatePointerSession) keyboard(ctx context.Context, e coordinatePointerEvent) (err error) {
	if s.unlock != nil && s.keyboardBatch == nil {
		return errors.New("release the current pointer before typing")
	}
	if err := validateCoordinateKeyboardEvent(e); err != nil {
		return err
	}
	if s.keyboardBatch == nil {
		if err := s.acquire(ctx); err != nil {
			return err
		}
		if tools := s.runtime.toolSnapshot(); tools != nil && tools.iosKeyboardIsolation != nil {
			s.keyboardBatch = &iosKeyboardIsolationBatch{controller: tools.iosKeyboardIsolation}
		}
	}
	defer func() {
		if err != nil {
			err = errors.Join(err, s.releaseKeyboard())
		}
		if s.keyboardBatch == nil {
			s.release()
		}
	}()
	if err := validateCoordinatePointerMapping(e, s.provider); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if s.keyboardBatch != nil {
		ctx = context.WithValue(ctx, iosKeyboardIsolationBatchContextKey{}, s.keyboardBatch)
		if err := s.keyboardBatch.beginGUI(ctx); err != nil {
			return err
		}
		// Bound the retained permission even if the backend fails before I/O.
		defer func() { s.keyboardIdleAt = time.Now().Add(coordinateKeyboardIdleTimeout) }()
	}
	if e.Type == "keyboard_tap" {
		return s.provider.Keypress(ctx, e.Keys)
	}
	text := coordinateKeyboardTextProvider(s.runtime, s.provider)
	if text == nil {
		return errors.New("text input is unavailable for this provider")
	}
	return text.KeyboardText(ctx, e.Text)
}
