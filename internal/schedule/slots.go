package schedule

import (
	"fmt"
	"math"
	"regexp"
	"strings"
	"time"
)

// Slots turns a schedule spec into its timer slots. Only anchored cadences are
// allowed ("every saturday at 00:00", "every day at 09:00", "biweekly on
// saturdays at 06:00"): an interval such as "every 6h" counts from whenever it
// was parsed, so its slots would move on every restart.
//
// "biweekly on <weekday>s" uses every second week, counted from the last slot
// the timer handled (the store's LastSlot: fired, skipped, or marked on first
// start), so the rhythm survives restarts and a switch from a weekly schedule
// carries on from its last slot. Manual runs do not move it.
type Slots struct {
	weekly string // the spec as one slot a week, of which every weeks-th is used
	weeks  int
	every  time.Duration
	loc    *time.Location
}

// ParseSlots validates spec in loc. An empty spec means no timer.
func ParseSlots(spec string, loc *time.Location) (*Slots, error) {
	if spec == "" {
		return nil, nil
	}
	if loc == nil {
		loc = time.Local
	}
	weekly, weeks := spec, 1
	if m := biweeklyRe.FindStringSubmatch(spec); m != nil {
		weekly, weeks = "every "+m[1]+" "+m[2], 2
	}
	if weeks == 1 && strings.HasPrefix(strings.ToLower(strings.TrimSpace(spec)), "biweekly") {
		return nil, fmt.Errorf("schedule %q: name a weekday and a time, e.g. \"biweekly on saturdays at 06:00\"", spec)
	}
	e, rest, err := Parse(weekly, time.Now().In(loc))
	if err != nil {
		return nil, fmt.Errorf("schedule %q: %w", spec, err)
	}
	if rest != "" || e.At == "" {
		return nil, fmt.Errorf("schedule %q: use a fixed time, e.g. \"every saturday at 00:00\"", spec)
	}
	return &Slots{weekly: weekly, weeks: weeks, every: time.Duration(weeks) * time.Duration(e.Every), loc: loc}, nil
}

// biweeklyRe matches "biweekly on saturdays at 06:00" (or "saturday", "at"
// optional). "biweekly" alone, or with no weekday or time, is rejected below.
var biweeklyRe = regexp.MustCompile(`(?i)^\s*biweekly\s+on\s+(monday|tuesday|wednesday|thursday|friday|saturday|sunday)s?\s+((?:at\s+)?\d{1,2}:\d{2})\s*$`)

// Next is the first slot strictly after now. prev is the last slot the timer
// handled: for "biweekly", a slot an odd number of weeks from it is passed over.
// Zero prev (none handled yet) accepts any weekly slot.
func (s *Slots) Next(now, prev time.Time) time.Time {
	e, _, _ := Parse(s.weekly, now.In(s.loc))
	t := e.Next
	if s.weeks > 1 && !prev.IsZero() {
		for i := 0; i < s.weeks && weeksApart(prev, t, s.loc)%s.weeks != 0; i++ {
			t = t.AddDate(0, 0, 7)
		}
	}
	return t
}

// Last is the latest slot at or before now; prev as for Next. For "biweekly"
// with zero prev, it is instead the weekly slot one to two weeks back, so that
// marking it leaves the next weekly slot as the first to fire.
func (s *Slots) Last(now, prev time.Time) time.Time { return s.Next(now.Add(-s.every), prev) }

// weeksApart is how many whole weeks lie between the calendar days of a and b
// in loc, rounded, and never negative. Counted in days, not hours, so a
// daylight-saving change in between does not shift it.
func weeksApart(a, b time.Time, loc *time.Location) int {
	day := func(t time.Time) time.Time {
		y, m, d := t.In(loc).Date()
		return time.Date(y, m, d, 0, 0, 0, 0, time.UTC)
	}
	days := int(math.Round(day(b).Sub(day(a)).Hours() / 24))
	if days < 0 {
		days = -days
	}
	return (days + 3) / 7
}

// Biweekly reports whether the cadence runs every two weeks.
func (s *Slots) Biweekly() bool { return s.weeks == 2 }
