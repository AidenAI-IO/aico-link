package feed

import (
	"testing"
	"time"
)

func TestParseFrequency(t *testing.T) {
	for in, want := range map[string]Frequency{"": FrequencyMedium, "HIGH": FrequencyHigh, " low ": FrequencyLow, "medium": FrequencyMedium} {
		got, err := ParseFrequency(in)
		if err != nil || got != want {
			t.Errorf("ParseFrequency(%q) = %q, %v", in, got, err)
		}
	}
	if _, err := ParseFrequency("off"); err == nil {
		t.Error("off is not a frequency")
	}
}

// sent is a log of n notifications at the given time.
func sent(n int, at time.Time) DeliveryLog {
	var log DeliveryLog
	for range n {
		log = log.Record(at)
	}
	return log
}

func TestNextNotificationSlot(t *testing.T) {
	loc := time.FixedZone("CST", 8*3600)
	at := func(day, hour, minute int) time.Time { return time.Date(2026, 12, day, hour, minute, 0, 0, loc) }
	tomorrowMorning := at(21, NextDayHour, 0)
	cases := []struct {
		name string
		freq Frequency
		log  DeliveryLog
		now  time.Time
		want time.Time
	}{
		{"first ever", FrequencyMedium, DeliveryLog{}, at(20, 10, 0), at(20, 10, 0)},
		{"high gap open", FrequencyHigh, sent(9, at(20, 9, 30)), at(20, 10, 0), at(20, 10, 0)},
		{"high gap closed", FrequencyHigh, sent(1, at(20, 9, 50)), at(20, 10, 0), at(20, 10, 20)},
		{"medium gap closed", FrequencyMedium, sent(1, at(20, 9, 0)), at(20, 10, 0), at(20, 11, 0)},
		{"medium daily cap", FrequencyMedium, sent(4, at(20, 7, 0)), at(20, 10, 0), tomorrowMorning},
		{"medium cap from yesterday resets", FrequencyMedium, sent(4, at(19, 22, 0)), at(20, 10, 0), at(20, 10, 0)},
		{"medium gap crossing midnight", FrequencyMedium, sent(1, at(20, 23, 30)), at(21, 0, 30), at(21, 1, 30)},
		{"medium capped late at night waits for the morning", FrequencyMedium, sent(4, at(20, 23, 30)), at(20, 23, 45), tomorrowMorning},
		{"medium below cap late at night keeps the gap", FrequencyMedium, sent(3, at(20, 23, 30)), at(20, 23, 45), at(21, 1, 30)},
		{"low second today", FrequencyLow, sent(1, at(20, 8, 0)), at(20, 18, 0), tomorrowMorning},
		{"clock set back ignores the gap", FrequencyMedium, sent(1, at(22, 9, 0)), at(20, 10, 0), at(20, 10, 0)},
		{"low new day", FrequencyLow, sent(1, at(20, 8, 0)), at(21, 7, 0), at(21, 7, 0)},
	}
	for _, tc := range cases {
		got := NextNotificationSlot(tc.freq, tc.log, tc.now, loc)
		if !got.Equal(tc.want) {
			t.Errorf("%s: slot = %s, want %s", tc.name, got, tc.want)
		}
	}
}

func TestDailyCapFollowsATimeZoneChange(t *testing.T) {
	zone := time.FixedZone("CST", 8*3600)
	utc := func(hour, minute int) time.Time { return time.Date(2026, 12, 20, hour, minute, 0, 0, time.UTC) }
	// 16:00 UTC on the 20th starts the 21st in the new zone.
	for _, tc := range []struct {
		name string
		freq Frequency
		sent []time.Time
		want time.Time
	}{
		{"one sent on the new local day still counts", FrequencyLow, []time.Time{utc(23, 0)}, time.Date(2026, 12, 22, NextDayHour, 0, 0, 0, zone)},
		{"ones sent before the new local day do not", FrequencyMedium, []time.Time{utc(1, 0), utc(3, 0), utc(5, 0), utc(23, 0)}, time.Date(2026, 12, 21, 9, 0, 0, 0, zone)},
	} {
		var log DeliveryLog
		for _, at := range tc.sent {
			log = log.Record(at)
		}
		if got := NextNotificationSlot(tc.freq, log, utc(23, 45), zone); !got.Equal(tc.want) {
			t.Errorf("%s: slot = %s, want %s", tc.name, got, tc.want)
		}
	}
}

func TestNotifyTime(t *testing.T) {
	loc := time.FixedZone("CST", 8*3600)
	at := func(day, hour, minute int) time.Time { return time.Date(2026, 12, day, hour, minute, 0, 0, loc) }
	now := at(22, 17, 0)
	for _, tc := range []struct {
		name string
		m    Matter
		now  time.Time
		want time.Time // zero notifies now
	}{
		{"no time", Matter{}, now, time.Time{}},
		{"all day: the evening before", Matter{At: at(24, 0, 0), AllDay: true}, now, at(23, 20, 0)},
		{"all day, evening before passed: that morning", Matter{At: at(23, 0, 0), AllDay: true}, at(22, 21, 0), at(23, 8, 0)},
		{"all day, already notified the evening before", Matter{At: at(23, 0, 0), AllDay: true, Notified: true}, at(22, 21, 0), time.Time{}},
		{"all day, morning passed too", Matter{At: at(22, 0, 0), AllDay: true}, now, time.Time{}},
		{"morning: the evening before", Matter{At: at(24, 8, 30)}, now, at(23, 20, 0)},
		{"morning, evening before passed", Matter{At: at(23, 8, 30)}, at(22, 21, 0), time.Time{}},
		{"later in the day: two hours before", Matter{At: at(23, 19, 30)}, now, at(23, 17, 30)},
		{"a longer lead", Matter{At: at(23, 19, 30), Lead: 3 * time.Hour}, now, at(23, 16, 30)},
		{"a shorter lead keeps two hours", Matter{At: at(23, 19, 30), Lead: 20 * time.Minute}, now, at(23, 17, 30)},
		{"two hours before passed", Matter{At: at(22, 18, 0)}, now, time.Time{}},
		{"timed deadline: the evening before", Matter{At: at(23, 20, 0), Deadline: true}, now, at(22, 20, 0)},
		{"timed deadline, evening before passed: that morning", Matter{At: at(23, 20, 0), Deadline: true}, at(22, 21, 0), at(23, 8, 0)},
		{"deadline before that morning", Matter{At: at(23, 7, 0), Deadline: true}, at(22, 21, 0), time.Time{}},
		{"preparation days ahead", Matter{At: at(30, 14, 0), PrepareDays: 4}, now, at(26, 20, 0)},
		{"preparation should have started", Matter{At: at(24, 14, 0), PrepareDays: 5}, now, time.Time{}},
		{"another zone keeps the local day", Matter{At: at(24, 7, 0).UTC()}, now, at(23, 20, 0)},
	} {
		if got := NotifyTime(tc.m, tc.now, loc); !got.Equal(tc.want) {
			t.Errorf("%s: %s, want %s", tc.name, got, tc.want)
		}
	}
}

func TestDiscoveryTimeStaysInTheDay(t *testing.T) {
	loc := time.FixedZone("CST", 8*3600)
	at := func(day, hour, minute int) time.Time { return time.Date(2026, 12, day, hour, minute, 0, 0, loc) }
	for _, tc := range []struct{ now, want time.Time }{
		{at(22, 7, 0), at(22, 10, 0)},
		{at(22, 15, 0), time.Time{}},
		{at(22, 20, 0), at(23, 10, 0)},
	} {
		if got := DiscoveryTime(tc.now.UTC(), loc); !got.Equal(tc.want) {
			t.Errorf("at %s: %s, want %s", tc.now, got, tc.want)
		}
	}
}
