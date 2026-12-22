package feed

import (
	"fmt"
	"strings"
	"time"
)

// Frequency limits how often feed items reach the phone as notifications.
type Frequency string

const (
	FrequencyHigh   Frequency = "high"
	FrequencyMedium Frequency = "medium"
	FrequencyLow    Frequency = "low"
)

// NextDayHour is the local hour a notification deferred by a daily cap is
// sent the next day, so a capped day never spills into the night.
const NextDayHour = 8

type frequencyRule struct {
	minGap   time.Duration
	dailyCap int // 0 is unlimited
}

var frequencyRules = map[Frequency]frequencyRule{
	FrequencyHigh:   {minGap: 15 * time.Minute},
	FrequencyMedium: {minGap: 2 * time.Hour, dailyCap: 4},
	FrequencyLow:    {dailyCap: 1},
}

// ParseFrequency accepts high, medium or low; empty is medium.
func ParseFrequency(value string) (Frequency, error) {
	value = strings.ToLower(strings.TrimSpace(value))
	if value == "" {
		return FrequencyMedium, nil
	}
	if _, ok := frequencyRules[Frequency(value)]; !ok {
		return "", fmt.Errorf("notification frequency must be high, medium or low, got %q", value)
	}
	return Frequency(value), nil
}

// DeliveryLog counts notifications on the local day of the last one. The day
// is derived from LastAt in the zone in effect, so a time zone change does
// not start a new count.
type DeliveryLog struct {
	Count  int       `json:"count,omitempty"`
	LastAt time.Time `json:"last_at,omitzero"`
}

// Record counts one notification sent at the given time.
func (l DeliveryLog) Record(at time.Time, loc *time.Location) DeliveryLog {
	if !l.sentOnDayOf(at, loc) {
		l.Count = 0
	}
	l.Count++
	l.LastAt = at
	return l
}

func (l DeliveryLog) sentOnDayOf(at time.Time, loc *time.Location) bool {
	return !l.LastAt.IsZero() && localDay(l.LastAt, loc) == localDay(at, loc)
}

// NextNotificationSlot is the earliest time at or after now when the
// frequency allows another notification.
func NextNotificationSlot(freq Frequency, log DeliveryLog, now time.Time, loc *time.Location) time.Time {
	rule, ok := frequencyRules[freq]
	if !ok {
		rule = frequencyRules[FrequencyMedium]
	}
	if loc == nil {
		loc = time.Local
	}
	// A capped day waits for the next morning, even when the minimum gap
	// alone would end shortly after midnight.
	if rule.dailyCap > 0 && log.Count >= rule.dailyCap && log.sentOnDayOf(now, loc) {
		local := now.In(loc)
		return time.Date(local.Year(), local.Month(), local.Day()+1, NextDayHour, 0, 0, 0, loc)
	}
	slot := now
	if !log.LastAt.IsZero() && !clockSetBack(log.LastAt, now) && rule.minGap > 0 {
		if gapEnd := log.LastAt.Add(rule.minGap); gapEnd.After(slot) {
			slot = gapEnd
		}
	}
	return slot
}

func localDay(at time.Time, loc *time.Location) string {
	if loc == nil {
		loc = time.Local
	}
	return at.In(loc).Format(time.DateOnly)
}
