// Package wakeup defines the wakeup policy shared by Config Web and the MCU service.
package wakeup

import (
	"errors"
	"fmt"
	"os"

	"github.com/BurntSushi/toml"
)

const (
	Both      = "both"
	DoubleTap = "double_tap"
	Keyword   = "keyword"
)

// Mask returns the V1 SET_WAKEUP_MODE payload for a configured mode.
func Mask(mode string) (byte, error) {
	switch mode {
	case DoubleTap:
		return 1, nil
	case Keyword:
		return 2, nil
	case Both:
		return 3, nil
	default:
		return 0, fmt.Errorf("invalid wakeup_mode %q (expected both, double_tap or keyword)", mode)
	}
}

// FromDocument reads the canonical setting and migrates the old pair of
// switches on read. An old configuration with both off restores both sources.
func FromDocument(doc map[string]any) (string, error) {
	table := func(path ...string) map[string]any {
		t := doc
		for _, name := range path {
			t, _ = t[name].(map[string]any)
		}
		return t
	}
	runtime := table("voice_settings", "classic", "runtime")
	if value, ok := runtime["wakeup_mode"]; ok {
		mode, ok := value.(string)
		if !ok {
			return "", errors.New("wakeup_mode must be a string")
		}
		// Preserve invalid strings for the config editor; application validates them.
		return mode, nil
	}
	// Same precedence as the former runtime config merge, highest first.
	legacy := []map[string]any{runtime, table("voice_settings", "mode"), table("conversation_settings", "agent")}
	enabled := func(key string) bool {
		for _, group := range legacy {
			if value, ok := group[key].(bool); ok {
				return value
			}
		}
		return true
	}
	tap, keyword := enabled("tap_wakeup_enabled"), enabled("keyword_wakeup_enabled")
	switch {
	case tap && !keyword:
		return DoubleTap, nil
	case keyword && !tap:
		return Keyword, nil
	default:
		return Both, nil
	}
}

// Load reads just the wakeup policy without depending on the Agent runtime or
// its providers. Without an Agent config (e.g. before provisioning), use both.
func Load(path string) (string, error) {
	var doc map[string]any
	if _, err := toml.DecodeFile(path, &doc); err != nil {
		if os.IsNotExist(err) {
			return Both, nil
		}
		return "", err
	}
	mode, err := FromDocument(doc)
	if err != nil {
		return "", err
	}
	_, err = Mask(mode)
	return mode, err
}
