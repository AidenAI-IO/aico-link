// Package gateway shares the persisted update setting between Config Web and
// the standalone OTA CLI without loading the Agent or its provider credentials.
package gateway

import (
	"fmt"
	"net/url"
	"os"
	"strings"
	"unicode"

	"github.com/BurntSushi/toml"
)

const DefaultURL = "https://ota.aico.link"

type Config struct {
	GatewayURL string `toml:"gateway_url,omitempty"`
}

func (c Config) GatewayURLOrDefault() string {
	base := strings.TrimSpace(c.GatewayURL)
	if base == "" {
		return DefaultURL
	}
	return strings.TrimRight(base, "/")
}

func (c Config) Validate() error {
	base := c.GatewayURLOrDefault()
	u, err := url.Parse(base)
	if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil || strings.ContainsAny(base, "?#") || strings.IndexFunc(base, unicode.IsSpace) >= 0 {
		return fmt.Errorf("ota.gateway_url: expected an HTTPS base URL without credentials, query or fragment")
	}
	return nil
}

func Load(path string) (string, error) {
	var doc struct {
		Advanced struct {
			Runtime struct {
				OTA Config `toml:"ota"`
			} `toml:"runtime"`
		} `toml:"advanced_settings"`
	}
	if _, err := toml.DecodeFile(path, &doc); err != nil && !os.IsNotExist(err) {
		return "", fmt.Errorf("read OTA gateway from %s: %w", path, err)
	}
	cfg := doc.Advanced.Runtime.OTA
	if err := cfg.Validate(); err != nil {
		return "", err
	}
	return cfg.GatewayURLOrDefault(), nil
}
