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
	FrequencyHigh:   {minGap: 30 * time.Minute},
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

// Local hours of a notification that is not tied to a time of the event.
const (
	eveningBeforeHour = 20
	sameMorningHour   = 8
)

// minNotifyLead is how long before an event later in the day its
// notification comes at least.
const minNotifyLead = 2 * time.Hour

// Matter is what decides when an item notifies.
type Matter struct {
	// At is when the matter happens or is due; zero has no time. AllDay
	// uses only its local day.
	At     time.Time
	AllDay bool
	// Deadline marks something to get done by At, not an event that starts.
	Deadline bool
	// PrepareDays is how many days before that day the user has to start.
	PrepareDays int
	// Lead is how long before At the user has to act, such as to leave.
	Lead time.Duration
	// Notified reports that an earlier version of the item was delivered.
	Notified bool
}

// NotifyTime is when the user should hear about a matter: the evening the
// preparation starts, the evening before a deadline or a morning or all-day
// matter, or some hours before a later one. A zero time means now.
func NotifyTime(m Matter, now time.Time, loc *time.Location) time.Time {
	if m.At.IsZero() {
		return time.Time{}
	}
	at := m.At.In(loc)
	onDay := func(days, hour int) time.Time {
		return time.Date(at.Year(), at.Month(), at.Day()+days, hour, 0, 0, 0, loc)
	}
	var notify time.Time
	switch {
	case m.PrepareDays > 0:
		notify = onDay(-m.PrepareDays, eveningBeforeHour)
	case m.AllDay || m.Deadline:
		notify = onDay(-1, eveningBeforeHour)
		morning := onDay(0, sameMorningHour)
		if !notify.After(now) && !m.Notified && (m.AllDay || morning.Before(at)) {
			notify = morning
		}
	case at.Hour() < 12:
		notify = onDay(-1, eveningBeforeHour)
	default:
		notify = at.Add(-max(m.Lead, minNotifyLead))
	}
	if !notify.After(now) {
		return time.Time{}
	}
	return notify
}

// Local hours between which a discovery may notify. Nobody waits for one, so
// it does not come in the evening or at night.
const (
	discoveryFromHour = 10
	discoveryToHour   = 20
)

// DiscoveryTime is when a discovery notifies: now during the day, or the next
// morning. A zero time means now.
func DiscoveryTime(now time.Time, loc *time.Location) time.Time {
	local := now.In(loc)
	day := local.Day()
	switch {
	case local.Hour() >= discoveryToHour:
		day++
	case local.Hour() >= discoveryFromHour:
		return time.Time{}
	}
	return time.Date(local.Year(), local.Month(), day, discoveryFromHour, 0, 0, 0, loc)
}
