package agent

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"aico-agent/internal/feed"
)

func TestProactiveFeedConfigDefaults(t *testing.T) {
	var c ProactiveFeedConfig
	if !c.EnabledOrDefault() {
		t.Error("proactive feed is on by default")
	}
	if c.FrequencyOrDefault() != feed.FrequencyMedium {
		t.Errorf("frequency = %q", c.FrequencyOrDefault())
	}
	if !c.Sources.CalendarOrDefault() || c.Sources.LocationOrDefault() || c.Sources.HealthOrDefault() {
		t.Errorf("source defaults = calendar %v location %v health %v",
			c.Sources.CalendarOrDefault(), c.Sources.LocationOrDefault(), c.Sources.HealthOrDefault())
	}
}

func TestLoadConfigReadsGroupedProactiveFeed(t *testing.T) {
	path := filepath.Join(t.TempDir(), "agent.toml")
	const source = `
[model_settings.model]
provider = "fake"

[memory_settings.proactive_feed]
enabled = false
notification_frequency = "low"

[memory_settings.proactive_feed.sources]
calendar = false
health = true
`
	if err := os.WriteFile(path, []byte(source), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadConfig(path)
	if err != nil {
		t.Fatalf("LoadConfig() error = %v", err)
	}
	c := cfg.ProactiveFeed
	if c.EnabledOrDefault() || c.FrequencyOrDefault() != feed.FrequencyLow {
		t.Fatalf("proactive feed = %+v", c)
	}
	if c.Sources.CalendarOrDefault() || c.Sources.LocationOrDefault() || !c.Sources.HealthOrDefault() {
		t.Fatalf("sources = %+v", c.Sources)
	}
}

func TestValidateRejectsUnknownProactiveFeedFrequency(t *testing.T) {
	cfg := DefaultConfig()
	cfg.ProactiveFeed.NotificationFrequency = "off"
	err := cfg.Validate()
	if err == nil || !strings.Contains(err.Error(), "proactive_feed.notification_frequency") {
		t.Fatalf("Validate() = %v", err)
	}
}

func TestProactiveFeedFrequencyErrorNamesItsOwnField(t *testing.T) {
	cfg := DefaultConfig()
	// ParseFrequency echoes the rejected value, which here contains another
	// field's path.
	cfg.ProactiveFeed.NotificationFrequency = "model.provider"
	got := ParseConfigValidationErrors(cfg.Validate())
	if len(got) != 1 || got[0].Field != "proactive_feed.notification_frequency" {
		t.Fatalf("validation errors = %+v", got)
	}
}
