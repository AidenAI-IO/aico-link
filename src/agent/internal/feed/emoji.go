package feed

import (
	"strings"
	"unicode/utf8"

	"github.com/forPelevin/gomoji"
)

// SingleEmoji accepts one complete emoji sequence, not a substring or a
// combination of individually valid symbols.
func SingleEmoji(text string) string {
	text = strings.TrimSpace(text)
	// gomoji also lists individual regional indicators, not just flags.
	if r, n := utf8.DecodeRuneInString(text); n == len(text) && r >= '🇦' && r <= '🇿' {
		return ""
	}
	if _, err := gomoji.GetInfo(text); err != nil {
		return ""
	}
	return text
}
