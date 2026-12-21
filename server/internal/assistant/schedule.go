package assistant

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
	_ "time/tzdata" // A bundled tzdb: an automation's zone does not depend on the host.
)

// ErrBadSchedule: an automation's schedule is not a five-field cron that runs at most hourly.
var ErrBadSchedule = errors.New("assistant: bad schedule")

// schedule is a parsed five-field Unix cron (minute, hour, day of month, month, day of week), read in the
// automation's time zone. The minute is one number, so it runs at most hourly. Day of week is 0–6 from Sunday
// (7 is Sunday too); months and days take their English names. As in cron, when both day fields are restricted a
// day matches when either does.
type schedule struct {
	minute         int
	hours          [24]bool
	days           [32]bool // 1–31
	months         [13]bool // 1–12
	weekdays       [7]bool  // 0 Sunday … 6 Saturday
	anyDay, anyDow bool
}

var (
	monthNames = map[string]int{"JAN": 1, "FEB": 2, "MAR": 3, "APR": 4, "MAY": 5, "JUN": 6, "JUL": 7, "AUG": 8,
		"SEP": 9, "OCT": 10, "NOV": 11, "DEC": 12}
	dayNames = map[string]int{"SUN": 0, "MON": 1, "TUE": 2, "WED": 3, "THU": 4, "FRI": 5, "SAT": 6}
)

func badSchedule(format string, args ...any) error {
	return fmt.Errorf("%w: %s", ErrBadSchedule, fmt.Sprintf(format, args...))
}

func parseSchedule(expr string) (schedule, error) {
	var s schedule
	fields := strings.Fields(expr)
	if len(fields) != 5 {
		return s, badSchedule("a schedule has five fields: minute, hour, day of month, month, day of week")
	}
	minute, err := strconv.Atoi(fields[0])
	if err != nil || minute < 0 || minute > 59 {
		return s, badSchedule("the minute is one number from 0 to 59: an automation runs at most hourly")
	}
	s.minute = minute
	if err := parseField(fields[1], 0, 23, nil, s.hours[:]); err != nil {
		return s, badSchedule("hour: %v", err)
	}
	if err := parseField(fields[2], 1, 31, nil, s.days[:]); err != nil {
		return s, badSchedule("day of month: %v", err)
	}
	if err := parseField(fields[3], 1, 12, monthNames, s.months[:]); err != nil {
		return s, badSchedule("month: %v", err)
	}
	var weekdays [8]bool
	if err := parseField(fields[4], 0, 7, dayNames, weekdays[:]); err != nil {
		return s, badSchedule("day of week: %v", err)
	}
	copy(s.weekdays[:], weekdays[:7])
	s.weekdays[0] = s.weekdays[0] || weekdays[7]
	s.anyDay, s.anyDow = isStar(fields[2]), isStar(fields[4])
	return s, nil
}

func isStar(field string) bool { return field == "*" || field == "?" }

// parseField sets set[v] for each value of field: `*`, a value, a range `a-b`, a step `*/n` or `a-b/n`, or a
// comma list of them.
func parseField(field string, low, high int, names map[string]int, set []bool) error {
	value := func(text string) (int, error) {
		if n, ok := names[strings.ToUpper(text)]; ok {
			return n, nil
		}
		n, err := strconv.Atoi(text)
		if err != nil || n < low || n > high {
			return 0, fmt.Errorf("%q is not between %d and %d", text, low, high)
		}
		return n, nil
	}
	for item := range strings.SplitSeq(field, ",") {
		span, stepText, stepped := strings.Cut(item, "/")
		step := 1
		if stepped {
			n, err := strconv.Atoi(stepText)
			if err != nil || n < 1 || n > high {
				return fmt.Errorf("the step %q is not between 1 and %d", stepText, high)
			}
			step = n
		}
		from, to := low, high
		switch {
		case isStar(span):
		case strings.Contains(span, "-"):
			a, b, _ := strings.Cut(span, "-")
			var err error
			if from, err = value(a); err != nil {
				return err
			}
			if to, err = value(b); err != nil {
				return err
			}
			if from > to {
				return fmt.Errorf("the range %q runs backwards", span)
			}
		default:
			n, err := value(span)
			if err != nil {
				return err
			}
			from, to = n, n
			if stepped {
				to = high
			}
		}
		for v := from; v <= to; v += step {
			set[v] = true
		}
	}
	return nil
}

// dayMatches applies cron's rule for the two day fields.
func (s schedule) dayMatches(t time.Time) bool {
	day, dow := s.days[t.Day()], s.weekdays[int(t.Weekday())]
	switch {
	case s.anyDay && s.anyDow:
		return true
	case s.anyDay:
		return dow
	case s.anyDow:
		return day
	default:
		return day || dow
	}
}

// scheduleSearchDays bounds the search for the next run: past a leap day four years on.
const scheduleSearchDays = 366 * 5

// next is the first run strictly after after, by the wall clock of loc; ok is false when the schedule never
// matches (February 31). A time that a clock change skips runs at the end of the gap; one it repeats runs once.
func (s schedule) next(after time.Time, loc *time.Location) (time.Time, bool) {
	local := after.In(loc)
	day := time.Date(local.Year(), local.Month(), local.Day(), 0, 0, 0, 0, time.UTC)
	for range scheduleSearchDays {
		if s.months[int(day.Month())] && s.dayMatches(day) {
			for hour := range 24 {
				if !s.hours[hour] {
					continue
				}
				at := wallTime(day, hour, s.minute, loc)
				if at.After(after) {
					return at, true
				}
			}
		}
		day = day.AddDate(0, 0, 1)
	}
	return time.Time{}, false
}

// wallTime is hour:minute of day by the clock of loc. A time a clock change skips is the end of the gap: time.Date
// may give an instant an hour later, or the evening before, depending on the zone.
func wallTime(day time.Time, hour, minute int, loc *time.Location) time.Time {
	at := time.Date(day.Year(), day.Month(), day.Day(), hour, minute, 0, 0, loc)
	want := time.Date(day.Year(), day.Month(), day.Day(), hour, minute, 0, 0, time.UTC)
	got := time.Date(at.Year(), at.Month(), at.Day(), at.Hour(), at.Minute(), 0, 0, time.UTC)
	switch {
	case got.Before(want):
		// in the zone before the gap: the gap ends where that zone ends
		_, end := at.ZoneBounds()
		return end
	case got.After(want):
		// in the zone after the gap: the gap ends where this zone starts
		start, _ := at.ZoneBounds()
		return start
	}
	return at
}

// scheduleText says when an automation runs, in words for the common shapes ("Mondays at 9:00 (Berlin time)"),
// else with its cron.
func scheduleText(expr, zone string) string {
	where := zoneText(zone)
	s, err := parseSchedule(expr)
	if err != nil {
		return expr + " (" + where + ")"
	}
	fallback := "On the schedule " + strings.Join(strings.Fields(expr), " ") + " (" + where + ")"
	var hours []int
	for h, on := range s.hours {
		if on {
			hours = append(hours, h)
		}
	}
	allMonths := true
	for m := 1; m <= 12; m++ {
		allMonths = allMonths && s.months[m]
	}
	if !allMonths {
		return fallback
	}
	at := ""
	switch {
	case len(hours) == 24:
		if !s.anyDay || !s.anyDow {
			return fallback
		}
		return fmt.Sprintf("Every hour at :%02d (%s)", s.minute, where)
	case len(hours) == 1:
		at = fmt.Sprintf("%d:%02d", hours[0], s.minute)
	default:
		return fallback
	}
	switch {
	case s.anyDay && s.anyDow:
		return "Every day at " + at + " (" + where + ")"
	case s.anyDay:
		var names []string
		for d, on := range s.weekdays {
			if on {
				names = append(names, time.Weekday(d).String()+"s")
			}
		}
		if s.weekdays == [7]bool{false, true, true, true, true, true, false} {
			return "Weekdays at " + at + " (" + where + ")"
		}
		return joinWords(names) + " at " + at + " (" + where + ")"
	case s.anyDow:
		var days []int
		for d, on := range s.days {
			if on {
				days = append(days, d)
			}
		}
		if len(days) != 1 {
			return fallback
		}
		return "Monthly on the " + ordinal(days[0]) + " at " + at + " (" + where + ")"
	}
	return fallback
}

// zoneText names a time zone as people say it: "Berlin time", "UTC".
func zoneText(zone string) string {
	if zone == "" || zone == "UTC" || zone == "Etc/UTC" {
		return "UTC"
	}
	city := zone[strings.LastIndex(zone, "/")+1:]
	return strings.ReplaceAll(city, "_", " ") + " time"
}

func joinWords(words []string) string {
	switch len(words) {
	case 0:
		return ""
	case 1:
		return words[0]
	}
	return strings.Join(words[:len(words)-1], ", ") + " and " + words[len(words)-1]
}

func ordinal(n int) string {
	suffix := "th"
	if n%100 < 11 || n%100 > 13 {
		switch n % 10 {
		case 1:
			suffix = "st"
		case 2:
			suffix = "nd"
		case 3:
			suffix = "rd"
		}
	}
	return strconv.Itoa(n) + suffix
}
