package feed

import (
	"strings"

	"github.com/forPelevin/gomoji"
)

// SingleEmoji accepts one complete emoji sequence, not a substring or a
// combination of individually valid symbols.
func SingleEmoji(text string) string {
	text = strings.TrimSpace(text)
	if _, err := gomoji.GetInfo(text); err != nil {
		return ""
	}
	return text
}
