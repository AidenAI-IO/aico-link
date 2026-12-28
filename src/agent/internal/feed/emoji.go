package feed

import (
	"strings"
	"unicode"
)

// singleEmoji returns text when it is exactly one emoji, and "" otherwise.
// The emoji only decorates an item, so a bad one is dropped instead of
// costing the item.
func singleEmoji(text string) string {
	const (
		joiner       = '\u200d'
		variation    = '\ufe0f'
		maxRunes     = 10
		firstSymbol  = 0x2190 // skips ©, ® and °
		firstTone    = 0x1f3fb
		lastTone     = 0x1f3ff
		firstTag     = 0xe0020
		lastTag      = 0xe007f
		firstCountry = 0x1f1e6
		lastCountry  = 0x1f1ff
	)
	text = strings.TrimSpace(text)
	runes := []rune(text)
	if len(runes) == 0 || len(runes) > maxRunes {
		return ""
	}
	country := func(r rune) bool { return r >= firstCountry && r <= lastCountry }
	if country(runes[0]) {
		if len(runes) == 2 && country(runes[1]) {
			return text
		}
		return ""
	}
	wantSymbol := true
	for _, r := range runes {
		switch {
		case wantSymbol:
			if r < firstSymbol || !unicode.Is(unicode.So, r) {
				return ""
			}
			wantSymbol = false
		case r == joiner:
			wantSymbol = true
		case r == variation, r >= firstTone && r <= lastTone, r >= firstTag && r <= lastTag:
		default:
			return ""
		}
	}
	if wantSymbol {
		return ""
	}
	return text
}
