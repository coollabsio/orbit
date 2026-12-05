package jobs

import (
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
)

// The cron rules of stored schedules, the same as in Orbit 0.5.1, with no seconds field (seconds are always 0):
// five fields (minute, hour, day of month, month, day of week), evaluated in UTC. Days of the week are 1–7 from
// Sunday (0 is invalid), names are accepted for months and days, `?` means any in the two day fields, a step
// is 1 to the field's maximum, and a time must match both day fields. Times run from 1970 to 2100.

type cronField struct {
	name     string
	min, max int
	names    map[string]int
	anyMark  bool
}

var (
	cronMinutes     = cronField{name: "Minutes", min: 0, max: 59}
	cronHours       = cronField{name: "Hours", min: 0, max: 23}
	cronDaysOfMonth = cronField{name: "Days of Month", min: 1, max: 31, anyMark: true}
	cronMonths      = cronField{name: "Months", min: 1, max: 12, names: map[string]int{
		"jan": 1, "january": 1, "feb": 2, "february": 2, "mar": 3, "march": 3, "apr": 4, "april": 4,
		"may": 5, "jun": 6, "june": 6, "jul": 7, "july": 7, "aug": 8, "august": 8,
		"sep": 9, "september": 9, "oct": 10, "october": 10, "nov": 11, "november": 11, "dec": 12, "december": 12,
	}}
	cronDaysOfWeek = cronField{name: "Days of Week", min: 1, max: 7, anyMark: true, names: map[string]int{
		"sun": 1, "sunday": 1, "mon": 2, "monday": 2, "tue": 3, "tues": 3, "tuesday": 3,
		"wed": 4, "wednesday": 4, "thu": 5, "thurs": 5, "thursday": 5, "fri": 6, "friday": 6,
		"sat": 7, "saturday": 7,
	}}
)

const (
	cronFirstYear = 1970
	cronLastYear  = 2100
)

// CronSchedule is a parsed five-field cron expression.
type CronSchedule struct {
	expression string
	// Indexed by value: minutes[0..59], hours[0..23], daysOfMonth[1..31], months[1..12], daysOfWeek[1..7].
	minutes, hours, daysOfMonth, months, daysOfWeek []bool
}

func ParseCron(expression string) (*CronSchedule, error) {
	fields := strings.Fields(expression)
	if len(fields) != 5 {
		return nil, ErrCronFieldCount
	}
	schedule := &CronSchedule{expression: expression}
	for i, target := range []struct {
		field cronField
		set   *[]bool
	}{
		{cronMinutes, &schedule.minutes},
		{cronHours, &schedule.hours},
		{cronDaysOfMonth, &schedule.daysOfMonth},
		{cronMonths, &schedule.months},
		{cronDaysOfWeek, &schedule.daysOfWeek},
	} {
		set, err := target.field.parse(fields[i])
		if err != nil {
			return nil, &InvalidCronError{Message: err.Error()}
		}
		*target.set = set
	}
	return schedule, nil
}

func (f cronField) parse(text string) ([]bool, error) {
	set := make([]bool, f.max+1)
	for item := range strings.SplitSeq(text, ",") {
		values, err := f.parseItem(item)
		if err != nil {
			return nil, err
		}
		for _, value := range values {
			if value < f.min || value > f.max {
				return nil, fmt.Errorf("%s must be between %d and %d. ('%d' specified.)", f.name, f.min, f.max, value)
			}
			set[value] = true
		}
	}
	return set, nil
}

// parseItem is the values of one list item: *, ?, n, n-m or name-name, each with an optional /step, or a name.
func (f cronField) parseItem(item string) ([]int, error) {
	base, stepText, stepped := strings.Cut(item, "/")
	start, end, single, err := f.parseBase(base, stepped)
	if err != nil {
		return nil, err
	}
	step := 1
	if stepped {
		step, err = cronNumber(stepText)
		if err != nil {
			return nil, err
		}
		if step == 0 {
			return nil, fmt.Errorf("range step cannot be zero")
		}
		if step > f.max {
			return nil, fmt.Errorf("%s must be between 1 and %d. ('%d' specified.)", f.name, f.max, step)
		}
		if single {
			// A point before a step is a range from the point to the field's maximum.
			if start < f.min || start > f.max {
				return nil, fmt.Errorf("%s must be between %d and %d. ('%d' specified.)", f.name, f.min, f.max, start)
			}
			end = f.max
		}
	}
	var values []int
	for value := start; value <= end; value += step {
		values = append(values, value)
	}
	return values, nil
}

// parseBase is the range of an item without its step; single for a lone number.
func (f cronField) parseBase(base string, stepped bool) (start, end int, single bool, err error) {
	switch {
	case base == "*" || f.anyMark && base == "?":
		return f.min, f.max, false, nil
	case base != "" && base[0] >= '0' && base[0] <= '9':
		first, last, isRange := strings.Cut(base, "-")
		if start, err = cronNumber(first); err != nil {
			return 0, 0, false, err
		}
		if !isRange {
			return start, start, true, nil
		}
		if end, err = cronNumber(last); err != nil {
			return 0, 0, false, err
		}
	default:
		first, last, isRange := strings.Cut(base, "-")
		if !isRange && stepped {
			return 0, 0, false, fmt.Errorf("a name cannot have a step: %q", base)
		}
		if start, err = f.ordinalFromName(first); err != nil {
			return 0, 0, false, err
		}
		if !isRange {
			return start, start, false, nil
		}
		if end, err = f.ordinalFromName(last); err != nil {
			return 0, 0, false, err
		}
	}
	if start < f.min || start > f.max || end < f.min || end > f.max || start > end {
		return 0, 0, false, fmt.Errorf("Invalid range for %s: %d-%d", f.name, start, end)
	}
	return start, end, false, nil
}

func (f cronField) ordinalFromName(name string) (int, error) {
	for _, c := range name {
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z') {
			return 0, fmt.Errorf("invalid cron field item %q", name)
		}
	}
	if name == "" {
		return 0, fmt.Errorf("empty cron field item")
	}
	if f.names == nil {
		return 0, fmt.Errorf("The '%s' field does not support using names. '%s' specified.", f.name, name)
	}
	value, ok := f.names[strings.ToLower(name)]
	if !ok {
		return 0, fmt.Errorf("'%s' is not a valid %s name.", name, strings.ToLower(f.name))
	}
	return value, nil
}

func cronNumber(text string) (int, error) {
	if text == "" || strings.TrimLeft(text, "0123456789") != "" {
		return 0, fmt.Errorf("invalid cron number %q", text)
	}
	value, err := strconv.ParseUint(text, 10, 32)
	if err != nil {
		return 0, fmt.Errorf("invalid cron number %q", text)
	}
	return int(min(value, 1<<31-1)), nil
}

// NextAfter is the first time after at (strictly later, on a whole minute) that matches the schedule.
func (c *CronSchedule) NextAfter(at timestamp.Millis) (timestamp.Millis, error) {
	start := at.Time().Truncate(time.Minute).Add(time.Minute)
	if start.Year() < cronFirstYear {
		start = time.Date(cronFirstYear, 1, 1, 0, 0, 0, 0, time.UTC)
	}
	day := time.Date(start.Year(), start.Month(), start.Day(), 0, 0, 0, 0, time.UTC)
	firstHour, firstMinute := start.Hour(), start.Minute()
	for ; day.Year() <= cronLastYear; day = day.AddDate(0, 0, 1) {
		if !c.months[day.Month()] {
			day = time.Date(day.Year(), day.Month()+1, 0, 0, 0, 0, 0, time.UTC) // the last day of the month
			firstHour, firstMinute = 0, 0
			continue
		}
		if c.daysOfMonth[day.Day()] && c.daysOfWeek[int(day.Weekday())+1] {
			for hour := firstHour; hour < 24; hour++ {
				if !c.hours[hour] {
					continue
				}
				minuteStart := 0
				if hour == firstHour {
					minuteStart = firstMinute
				}
				for minute := minuteStart; minute < 60; minute++ {
					if c.minutes[minute] {
						return timestamp.Millis(day.Add(time.Duration(hour)*time.Hour +
							time.Duration(minute)*time.Minute).UnixMilli()), nil
					}
				}
			}
		}
		firstHour, firstMinute = 0, 0
	}
	return 0, ErrTimestampRange
}
