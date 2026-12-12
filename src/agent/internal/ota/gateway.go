package ota

import "strings"

const defaultRepo = "AidenAI-IO/aico-link"
const firmwarePath = "/v1/firmware/"

func (c UpdaterConfig) usesGateway() bool {
	return c.ManifestURL == "" && c.ReleaseURL == "" && (c.Repo == "" || c.Repo == defaultRepo)
}

// isGitHubURL identifies direct GitHub sources that support device authentication.
func isGitHubURL(url string) bool {
	// Match both api.github.com and github.com (for release assets)
	url = strings.ToLower(url)
	return strings.HasPrefix(url, "https://github.com/") ||
		strings.HasPrefix(url, "https://api.github.com/") ||
		strings.HasPrefix(url, "https://raw.githubusercontent.com/") ||
		strings.HasPrefix(url, "https://objects.githubusercontent.com/")
}
