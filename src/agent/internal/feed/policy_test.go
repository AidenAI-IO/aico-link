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
		{"high gap open", FrequencyHigh, DeliveryLog{LastAt: at(20, 9, 40), Count: 9}, at(20, 10, 0), at(20, 10, 0)},
		{"high gap closed", FrequencyHigh, DeliveryLog{LastAt: at(20, 9, 50), Count: 1}, at(20, 10, 0), at(20, 10, 5)},
		{"medium gap closed", FrequencyMedium, DeliveryLog{LastAt: at(20, 9, 0), Count: 1}, at(20, 10, 0), at(20, 11, 0)},
		{"medium daily cap", FrequencyMedium, DeliveryLog{LastAt: at(20, 7, 0), Count: 4}, at(20, 10, 0), tomorrowMorning},
		{"medium cap from yesterday resets", FrequencyMedium, DeliveryLog{LastAt: at(19, 22, 0), Count: 4}, at(20, 10, 0), at(20, 10, 0)},
		{"medium gap crossing midnight", FrequencyMedium, DeliveryLog{LastAt: at(20, 23, 30), Count: 1}, at(21, 0, 30), at(21, 1, 30)},
		{"medium capped late at night waits for the morning", FrequencyMedium, DeliveryLog{LastAt: at(20, 23, 30), Count: 4}, at(20, 23, 45), tomorrowMorning},
		{"medium below cap late at night keeps the gap", FrequencyMedium, DeliveryLog{LastAt: at(20, 23, 30), Count: 3}, at(20, 23, 45), at(21, 1, 30)},
		{"low second today", FrequencyLow, DeliveryLog{LastAt: at(20, 8, 0), Count: 1}, at(20, 18, 0), tomorrowMorning},
		{"clock set back ignores the gap", FrequencyMedium, DeliveryLog{LastAt: at(22, 9, 0), Count: 1}, at(20, 10, 0), at(20, 10, 0)},
		{"low new day", FrequencyLow, DeliveryLog{LastAt: at(20, 8, 0), Count: 1}, at(21, 7, 0), at(21, 7, 0)},
	}
	for _, tc := range cases {
		got := NextNotificationSlot(tc.freq, tc.log, tc.now, loc)
		if !got.Equal(tc.want) {
			t.Errorf("%s: slot = %s, want %s", tc.name, got, tc.want)
		}
	}
}

func TestDeliveryLogRecord(t *testing.T) {
	loc := time.FixedZone("CST", 8*3600)
	first := time.Date(2026, 12, 20, 23, 0, 0, 0, loc)
	log := DeliveryLog{}.Record(first, loc)
	log = log.Record(first.Add(30*time.Minute), loc)
	if log.Count != 2 {
		t.Fatalf("same day = %+v", log)
	}
	log = log.Record(first.Add(2*time.Hour), loc)
	if log.Count != 1 || !log.LastAt.Equal(first.Add(2*time.Hour)) {
		t.Fatalf("next day = %+v", log)
	}
}

func TestDailyCapFollowsATimeZoneChange(t *testing.T) {
	// 23:00 UTC on the 20th is already the 21st in the new zone.
	sent := time.Date(2026, 12, 20, 23, 0, 0, 0, time.UTC)
	log := DeliveryLog{}.Record(sent, time.UTC)
	zone := time.FixedZone("CST", 8*3600)
	now := sent.Add(45 * time.Minute)
	if got, want := NextNotificationSlot(FrequencyLow, log, now, zone), time.Date(2026, 12, 22, NextDayHour, 0, 0, 0, zone); !got.Equal(want) {
		t.Fatalf("slot = %s, want %s: one notification was already sent that day", got, want)
	}
	if log = log.Record(now, zone); log.Count != 2 {
		t.Fatalf("count = %d, want both notifications on the same local day", log.Count)
	}
}
