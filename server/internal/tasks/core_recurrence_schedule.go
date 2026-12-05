package tasks

// Owner: CORE-RECUR. When the next occurrence of a recurring task is due. Pure: the
// rule is parsed already, and all calendar math happens in the rule's time zone, with the rules of Orbit 0.5.1
// (month arithmetic clamps the day, the civil calendar spans the years -9999 to 9999, and a local time in a
// daylight saving gap or fold takes the later offset of the gap and the earlier of the fold).

import (
	"strings"
	"sync"
	"time"
	_ "time/tzdata" // A bundled tzdb: a zone does not depend on the host's tzdata.
)

// recurrenceSchedule is a recurrence rule with its anchor and time zone.
type recurrenceSchedule struct {
	Frequency RecurrenceFrequency
	// 1 to 365, checked when the rule is set.
	Interval uint16
	// Weekly rules on a fixed calendar only (WeekdaySet bits).
	Weekdays uint8
	Base     RecurrenceBase
	// The due date the rule was set from: day 0 of the fixed calendar, and the time of day when the occurrence
	// has no due date.
	Anchor time.Time
	Zone   *time.Location
}

// nextDue is the due date of the occurrence after one due at prevDue (nil: none) and completed at
// completedAt. It keeps the local time of day of prevDue (or of the anchor). On a fixed calendar the result is the
// first date after both the previous due date and the completion, so a late completion never creates an overdue
// task. ok is false only past the end of the calendar.
func nextDue(rule recurrenceSchedule, prevDue *time.Time, completedAt time.Time) (time.Time, bool) {
	local := func(at time.Time) time.Time { return at.In(rule.Zone) }
	clockOf := rule.Anchor
	if prevDue != nil {
		clockOf = *prevDue
	}
	clock := local(clockOf)
	completed := dateOf(local(completedAt))
	interval := int64(max(rule.Interval, 1))
	var date time.Time
	var ok bool
	switch rule.Base {
	case BaseCompletion:
		switch rule.Frequency {
		case FrequencyDaily:
			date, ok = addDays(completed, interval)
		case FrequencyWeekly:
			date, ok = addDays(completed, interval*7)
		case FrequencyMonthly:
			date, ok = addMonths(completed, interval)
		case FrequencyYearly:
			date, ok = addMonths(completed, interval*12)
		}
	case BaseDue:
		previousOf := completedAt
		if prevDue != nil {
			previousOf = *prevDue
		}
		after := dateOf(local(previousOf))
		if completed.After(after) {
			after = completed
		}
		anchor := dateOf(local(rule.Anchor))
		switch rule.Frequency {
		case FrequencyDaily:
			date, ok = everyDays(anchor, interval, after)
		case FrequencyWeekly:
			if rule.Weekdays == 0 {
				date, ok = everyDays(anchor, interval*7, after)
			} else {
				date, ok = onWeekdays(anchor, interval, rule.Weekdays, after)
			}
		case FrequencyMonthly:
			date, ok = everyMonths(anchor, interval, after)
		case FrequencyYearly:
			date, ok = everyMonths(anchor, interval*12, after)
		}
	}
	if !ok {
		return time.Time{}, false
	}
	return zonedCompatible(date, clock, rule.Zone)
}

// The range of timestamps the recurrence math accepts: -9999-01-01 at offset -25:59:59 to 9999-12-31 at +25:59:59.
var (
	jiffTimestampMin = time.Date(-9999, 1, 2, 1, 59, 59, 0, time.UTC)
	jiffTimestampMax = time.Date(9999, 12, 30, 22, 0, 0, 999_999_999, time.UTC)
)

// jiffTimestamp is ms as a time: ok is false outside that range.
func jiffTimestamp(ms int64) (time.Time, bool) {
	at := time.UnixMilli(ms).UTC()
	return at, !at.Before(jiffTimestampMin) && !at.After(jiffTimestampMax)
}

// A civil date is a time.Time at midnight UTC.
func civilDate(year int, month time.Month, day int) (time.Time, bool) {
	date := time.Date(year, month, day, 0, 0, 0, 0, time.UTC)
	return date, date.Year() >= -9999 && date.Year() <= 9999
}

func dateOf(at time.Time) time.Time {
	date, _ := civilDate(at.Year(), at.Month(), at.Day())
	return date
}

func addDays(date time.Time, days int64) (time.Time, bool) {
	if days > 7_300_000 || days < -7_300_000 {
		return time.Time{}, false
	}
	return civilDate(date.Year(), date.Month(), date.Day()+int(days))
}

// addMonths adds months (or years): the day is clamped to the last day of the target month.
func addMonths(date time.Time, months int64) (time.Time, bool) {
	return monthDay(monthIndex(date)+months, date.Day())
}

func monthIndex(date time.Time) int64 { return int64(date.Year())*12 + int64(date.Month()) - 1 }

// monthDay is the date in month index (year*12 + month-1) on day, or on the month's last day when it is shorter.
func monthDay(index int64, day int) (time.Time, bool) {
	year := floorDiv(index, 12)
	if year < -9999 || year > 9999 {
		return time.Time{}, false
	}
	month := time.Month(index-year*12) + 1
	last := time.Date(int(year), month+1, 0, 0, 0, 0, 0, time.UTC).Day()
	return civilDate(int(year), month, min(day, last))
}

func floorDiv(a, b int64) int64 {
	q := a / b
	if a%b != 0 && (a < 0) != (b < 0) {
		q--
	}
	return q
}

func daysBetween(from, to time.Time) int64 { return (to.Unix() - from.Unix()) / 86400 }

// mondayOffset is the WeekdaySet bit of the date's weekday.
func mondayOffset(date time.Time) int { return (int(date.Weekday()) + 6) % 7 }

// everyDays is every_days: the first anchor + k*step days (k >= 0) after after.
func everyDays(anchor time.Time, step int64, after time.Time) (time.Time, bool) {
	elapsed := daysBetween(anchor, after)
	if elapsed < 0 {
		return anchor, true
	}
	return addDays(anchor, (elapsed/step+1)*step)
}

// onWeekdays is on_weekdays: the first date after after (and not before the anchor) that falls on one of weekdays
// in a week whose distance from the anchor's week is a multiple of interval.
func onWeekdays(anchor time.Time, interval int64, weekdays uint8, after time.Time) (time.Time, bool) {
	anchorMonday, ok := addDays(anchor, -int64(mondayOffset(anchor)))
	if !ok {
		return time.Time{}, false
	}
	day, ok := addDays(after, 1)
	if !ok {
		return time.Time{}, false
	}
	if anchor.After(day) {
		day = anchor
	}
	for range 7 * (interval + 1) {
		week := floorDiv(daysBetween(anchorMonday, day), 7)
		if week%interval == 0 && weekdays&(1<<mondayOffset(day)) != 0 {
			return day, true
		}
		if day, ok = addDays(day, 1); !ok {
			return time.Time{}, false
		}
	}
	return time.Time{}, false
}

// everyMonths is every_months: the first anchor + k*step months (k >= 0) after after, each on the anchor's day of
// the month or the month's last day, whichever comes first (the 31st never drifts to the 28th).
func everyMonths(anchor time.Time, step int64, after time.Time) (time.Time, bool) {
	start := max((monthIndex(after)-monthIndex(anchor))/step-1, 0)
	for k := start; k < start+3; k++ {
		if date, ok := monthDay(monthIndex(anchor)+k*step, anchor.Day()); ok && date.After(after) {
			return date, true
		}
	}
	return time.Time{}, false
}

// zonedCompatible puts date at the clock time of clock in zone. A time in a gap moves forward by
// the gap (the offset before it), and a time in a fold takes its earlier instant.
func zonedCompatible(date, clock time.Time, zone *time.Location) (time.Time, bool) {
	naive := time.Date(date.Year(), date.Month(), date.Day(), clock.Hour(), clock.Minute(), clock.Second(),
		clock.Nanosecond(), time.UTC)
	offsetAt := func(at time.Time) time.Duration {
		_, seconds := at.In(zone).Zone()
		return time.Duration(seconds) * time.Second
	}
	before, after := offsetAt(naive.Add(-36*time.Hour)), offsetAt(naive.Add(36*time.Hour))
	early, late := naive.Add(-before), naive.Add(-after)
	earlyValid, lateValid := offsetAt(early) == before, offsetAt(late) == after
	at := early // a gap, or no transition
	switch {
	case earlyValid && lateValid:
		if late.Before(early) {
			at = late
		}
	case lateValid:
		at = late
	}
	return at, !at.Before(jiffTimestampMin) && !at.After(jiffTimestampMax)
}

var recurrenceZones = sync.OnceValue(func() map[string]string {
	names := strings.Fields(recurrenceZoneNames)
	zones := make(map[string]string, len(names))
	for _, name := range names {
		zones[strings.ToLower(name)] = name
	}
	return zones
})

// recurrenceZone is the zone of a name from the bundled tzdb: a zone name in any ASCII case; UTC and
// Etc/Unknown are UTC. ok is false for an unknown name.
func recurrenceZone(name string) (*time.Location, bool) {
	lower := asciiLower(name)
	if lower == "utc" || lower == "etc/unknown" {
		return time.UTC, true
	}
	canonical, ok := recurrenceZones()[lower]
	if !ok {
		return nil, false
	}
	zone, err := time.LoadLocation(canonical)
	if err != nil {
		// A zone of the bundled tzdb that Go's is missing: the name is valid; UTC is the closest.
		return time.UTC, true
	}
	return zone, true
}

func asciiLower(text string) string {
	return strings.Map(func(r rune) rune {
		if r >= 'A' && r <= 'Z' {
			return r + ('a' - 'A')
		}
		return r
	}, text)
}
