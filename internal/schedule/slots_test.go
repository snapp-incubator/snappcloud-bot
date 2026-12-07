package schedule

import (
	"testing"
	"time"
)

func tehran(t *testing.T) *time.Location {
	t.Helper()
	loc, err := time.LoadLocation("Asia/Tehran")
	if err != nil {
		t.Skip("no tzdata")
	}
	return loc
}

func TestSlotsSaturdayMidnight(t *testing.T) {
	loc := tehran(t)
	sl, err := ParseSlots("every saturday at 00:00", loc)
	if err != nil {
		t.Fatal(err)
	}
	// Sunday 18 Oct 2026, 10:00 Tehran.
	now := time.Date(2026, 10, 18, 10, 0, 0, 0, loc)
	if got, want := sl.Last(now, time.Time{}), time.Date(2026, 10, 17, 0, 0, 0, 0, loc); !got.Equal(want) {
		t.Errorf("last = %s, want %s", got, want)
	}
	if got, want := sl.Next(now, time.Time{}), time.Date(2026, 10, 24, 0, 0, 0, 0, loc); !got.Equal(want) {
		t.Errorf("next = %s, want %s", got, want)
	}
	// Exactly at the slot, it is the last one.
	at := time.Date(2026, 10, 24, 0, 0, 0, 0, loc)
	if got := sl.Last(at, time.Time{}); !got.Equal(at) {
		t.Errorf("last at the slot = %s", got)
	}

	for _, bad := range []string{"every 6h", "every saturday at 00:00 and more", "whenever"} {
		if _, err := ParseSlots(bad, loc); err == nil {
			t.Errorf("%q must be rejected", bad)
		}
	}
	if sl, err := ParseSlots("", loc); sl != nil || err != nil {
		t.Errorf("empty spec = no timer, got %v %v", sl, err)
	}
}

func TestSlotsBiweeklyOnSaturdays(t *testing.T) {
	loc := tehran(t)
	sl, err := ParseSlots("biweekly on saturdays at 06:00", loc)
	if err != nil {
		t.Fatal(err)
	}
	at := func(m time.Month, d, h int) time.Time { return time.Date(2026, m, d, h, 0, 0, 0, loc) }
	prev := at(10, 31, 6) // the last report fired on Saturday 31 Oct

	for _, c := range []struct {
		now, last, next time.Time
	}{
		{at(11, 2, 10), at(10, 31, 6), at(11, 14, 6)},                // the next Saturday (7 Nov) is skipped
		{at(11, 7, 7), at(10, 31, 6), at(11, 14, 6)},                 // past the skipped slot
		{at(11, 14, 6), at(11, 14, 6), at(11, 28, 6)},                // exactly at the slot
		{at(12, 30, 0), at(12, 26, 6), at(1, 9, 6).AddDate(1, 0, 0)}, // across the new year
	} {
		if got := sl.Last(c.now, prev); !got.Equal(c.last) {
			t.Errorf("now %s: last = %s, want %s", c.now, got, c.last)
		}
		if got := sl.Next(c.now, prev); !got.Equal(c.next) {
			t.Errorf("now %s: next = %s, want %s", c.now, got, c.next)
		}
	}
	// Nothing fired yet: any Saturday will do.
	if got := sl.Next(at(11, 2, 10), time.Time{}); !got.Equal(at(11, 7, 6)) {
		t.Errorf("next with no previous slot = %s", got)
	}

	for _, bad := range []string{"biweekly", "biweekly on saturdays", "biweekly at 06:00", "biweekly on days at 06:00", "biweekly on saturdays at 06:00 and more"} {
		if _, err := ParseSlots(bad, loc); err == nil {
			t.Errorf("%q must be rejected", bad)
		}
	}
}
