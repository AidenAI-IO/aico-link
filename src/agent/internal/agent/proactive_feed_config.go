package agent

import (
	"fmt"

	"aico-agent/internal/feed"
)

// ProactiveFeedConfig controls the background evaluator that publishes feed
// items from memory, recent conversation and connected phone data.
type ProactiveFeedConfig struct {
	Enabled *bool `toml:"enabled,omitempty"`
	// NotificationFrequency is high, medium or low.
	NotificationFrequency string                     `toml:"notification_frequency,omitempty"`
	Sources               ProactiveFeedSourcesConfig `toml:"sources,omitempty"`
}

// ProactiveFeedSourcesConfig chooses which connected phone data the
// evaluator may read. A source is read only when it is also connected in
// the companion App.
type ProactiveFeedSourcesConfig struct {
	Calendar *bool `toml:"calendar,omitempty"`
	Location *bool `toml:"location,omitempty"`
	Health   *bool `toml:"health,omitempty"`
}

func (c ProactiveFeedConfig) EnabledOrDefault() bool { return boolOrDefault(c.Enabled, true) }

// FrequencyOrDefault falls back to medium for an empty or invalid value;
// Validate rejects invalid values when the config is loaded.
func (c ProactiveFeedConfig) FrequencyOrDefault() feed.Frequency {
	freq, err := feed.ParseFrequency(c.NotificationFrequency)
	if err != nil {
		return feed.FrequencyMedium
	}
	return freq
}

func (c ProactiveFeedConfig) Validate() error {
	if _, err := feed.ParseFrequency(c.NotificationFrequency); err != nil {
		return fmt.Errorf("proactive_feed.notification_frequency: %w", err)
	}
	return nil
}

func (c ProactiveFeedSourcesConfig) CalendarOrDefault() bool { return boolOrDefault(c.Calendar, true) }
func (c ProactiveFeedSourcesConfig) LocationOrDefault() bool { return boolOrDefault(c.Location, false) }
func (c ProactiveFeedSourcesConfig) HealthOrDefault() bool   { return boolOrDefault(c.Health, false) }

func boolOrDefault(value *bool, fallback bool) bool {
	if value != nil {
		return *value
	}
	return fallback
}
