package feed

import (
	"fmt"
	"slices"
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
	FrequencyMedium: {minGap: 2 * time.Hour, dailyCap: maxDailyCap},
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

// maxDailyCap is the largest daily cap, so as many recent deliveries decide
// whether any cap is reached.
const maxDailyCap = 4

// DeliveryLog keeps the times of the latest notifications, oldest first. The
// daily count is derived from them in the time zone in effect, so a zone
// change counts exactly the notifications sent on the new local day.
type DeliveryLog struct {
	Recent []time.Time `json:"recent,omitempty"`
}

// Record adds one notification sent at the given time.
func (l DeliveryLog) Record(at time.Time) DeliveryLog {
	recent := append(slices.Clone(l.Recent), at)
	return DeliveryLog{Recent: recent[max(len(recent)-maxDailyCap, 0):]}
}

func (l DeliveryLog) last() time.Time {
	if len(l.Recent) == 0 {
		return time.Time{}
	}
	return l.Recent[len(l.Recent)-1]
}

// sentOnDayOf counts the kept notifications on the local day of a time.
func (l DeliveryLog) sentOnDayOf(at time.Time, loc *time.Location) int {
	count := 0
	for _, sent := range l.Recent {
		if localDay(sent, loc) == localDay(at, loc) {
			count++
		}
	}
	return count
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
	if rule.dailyCap > 0 && log.sentOnDayOf(now, loc) >= rule.dailyCap {
		local := now.In(loc)
		return time.Date(local.Year(), local.Month(), local.Day()+1, NextDayHour, 0, 0, 0, loc)
	}
	slot := now
	if last := log.last(); !last.IsZero() && !clockSetBack(last, now) && rule.minGap > 0 {
		if gapEnd := last.Add(rule.minGap); gapEnd.After(slot) {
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
