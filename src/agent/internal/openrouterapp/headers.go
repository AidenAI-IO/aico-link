// Package openrouterapp identifies Aico Link across the agent's OpenRouter clients.
package openrouterapp

import "net/http"

// SetHeaders pairs the display name with the URL OpenRouter uses as the app ID.
func SetHeaders(h http.Header) {
	h.Set("HTTP-Referer", "https://aico.link")
	h.Set("X-OpenRouter-Title", "Aico Link")
}
