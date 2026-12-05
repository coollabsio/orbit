package databases

// Date functions in the reader's time zone. A day without time has no zone: its parts are the
// day itself; it meets a moment at midnight of the reader's zone. Timestamps keep the range of Orbit 0.5.1.

import (
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

var (
	minTimestamp = time.Date(-9999, 1, 2, 1, 59, 59, 0, time.UTC)
	maxTimestamp = time.Date(9999, 12, 30, 22, 0, 0, 999_999_999, time.UTC)
)

func inTimestampRange(t time.Time) bool { return !t.Before(minTimestamp) && !t.After(maxTimestamp) }

func inDayRange(t time.Time) bool { return t.Year() >= -9999 && t.Year() <= 9999 }

var formulaMonths = [12]string{"January", "February", "March", "April", "May", "June", "July", "August",
	"September", "October", "November", "December"}

var formulaWeekdays = [7]string{"Monday", "Tuesday", "Wednesday", "Thursday", "Friday", "Saturday", "Sunday"}

// maxDateShift: dateAdd moves a date by at most this many units.
const maxDateShift = 10_000_000.0

var formulaZones sync.Map

// formulaZone is the time zone of name, UTC for an unknown zone.
func formulaZone(name string) *time.Location {
	if cached, ok := formulaZones.Load(name); ok {
		return cached.(*time.Location)
	}
	zone := time.UTC
	if name != "" && name != "Local" {
		if loaded, err := time.LoadLocation(name); err == nil {
			zone = loaded
		}
	}
	formulaZones.Store(name, zone)
	return zone
}

func outOfRange() string { return "The date is out of range." }

// zoned is the point in tz: a day at its midnight.
func zoned(tz *time.Location, point fpoint) (time.Time, bool) {
	if point.day {
		t := time.Date(point.t.Year(), point.t.Month(), point.t.Day(), 0, 0, 0, 0, tz)
		return t, inTimestampRange(t)
	}
	return point.t.In(tz), true
}

func formulaInstant(tz *time.Location, point fpoint) time.Time {
	t, ok := zoned(tz, point)
	if !ok {
		return minTimestamp
	}
	return t
}

// civilTime is the wall clock of the point: a day at midnight, a moment in tz (as UTC fields).
func civilTime(tz *time.Location, point fpoint) time.Time {
	if point.day {
		return point.t
	}
	local := point.t.In(tz)
	return time.Date(local.Year(), local.Month(), local.Day(), local.Hour(), local.Minute(), local.Second(),
		local.Nanosecond(), time.UTC)
}

func formulaToday(tz *time.Location, now time.Time) fpoint {
	local := now.In(tz)
	return dayPoint(local.Year(), local.Month(), local.Day())
}

func daysIn(year int, month time.Month) int {
	return time.Date(year, month+1, 0, 0, 0, 0, 0, time.UTC).Day()
}

// addMonths is the civil date months later, the day clamped to the month's last day.
func clampedMonths(t time.Time, months int64) time.Time {
	total := int64(t.Year())*12 + int64(t.Month()-1) + months
	year := int(floorDiv(total, 12))
	month := time.Month(total-floorDiv(total, 12)*12) + 1
	day := min(t.Day(), daysIn(year, month))
	return time.Date(year, month, day, t.Hour(), t.Minute(), t.Second(), t.Nanosecond(), t.Location())
}

func floorDiv(a, b int64) int64 {
	q := a / b
	if a%b != 0 && (a < 0) != (b < 0) {
		q--
	}
	return q
}

// spanLimits are the limits of each span unit, as in Orbit 0.5.1.
var spanLimits = map[string]int64{"years": 19_998, "months": 239_976, "weeks": 1_043_497, "days": 7_304_484,
	"hours": 175_307_616, "minutes": 10_518_456_960}

// formulaDateAdd is dateAdd(date, amount, unit); dateSubtract passes -amount.
func formulaDateAdd(tz *time.Location, date fdate, amount float64, unit string) (fdate, string) {
	if amount > maxDateShift || amount < -maxDateShift {
		return fdate{}, outOfRange()
	}
	whole := int64(amount)
	if unit == "quarters" {
		unit, whole = "months", whole*3
	}
	limit, ok := spanLimits[unit]
	if !ok {
		return fdate{}, unknownUnit(unit)
	}
	if whole > limit || whole < -limit {
		return fdate{}, outOfRange()
	}
	timed := unit == "hours" || unit == "minutes"
	calendar := func(t time.Time) time.Time {
		switch unit {
		case "years":
			return clampedMonths(t, whole*12)
		case "months":
			return clampedMonths(t, whole)
		case "weeks":
			return t.AddDate(0, 0, int(whole*7))
		}
		return t.AddDate(0, 0, int(whole))
	}
	shift := func(point fpoint) (fpoint, bool) {
		if point.day && !timed {
			t := calendar(point.t)
			return fpoint{day: true, t: t}, inDayRange(t)
		}
		start, ok := zoned(tz, point)
		if !ok {
			return fpoint{}, false
		}
		var t time.Time
		switch unit {
		case "hours":
			t = time.Unix(start.Unix()+whole*3600, int64(start.Nanosecond()))
		case "minutes":
			t = time.Unix(start.Unix()+whole*60, int64(start.Nanosecond()))
		default:
			t = calendar(start)
		}
		return atPoint(t), inTimestampRange(t)
	}
	start, ok := shift(date.start)
	if !ok {
		return fdate{}, outOfRange()
	}
	out := fdate{start: start}
	if date.end != nil {
		end, ok := shift(*date.end)
		if !ok {
			return fdate{}, outOfRange()
		}
		out.end = &end
	}
	return out, ""
}

func unknownUnit(unit string) string {
	return fmt.Sprintf("Unknown unit \"%s\". Use one of: %s.", unit, strings.Join(formulaUnits, ", "))
}

// formulaDateBetween is dateBetween(a, b, unit): a - b in whole units, toward zero.
func formulaDateBetween(tz *time.Location, a, b fpoint, unit string) (float64, string) {
	if _, ok := spanLimits[unit]; !ok && unit != "quarters" {
		return 0, unknownUnit(unit)
	}
	za, ok := zoned(tz, a)
	if !ok {
		return 0, outOfRange()
	}
	zb, ok := zoned(tz, b)
	if !ok {
		return 0, outOfRange()
	}
	switch unit {
	case "hours":
		return float64(wholeSeconds(za, zb) / 3600), ""
	case "minutes":
		return float64(wholeSeconds(za, zb) / 60), ""
	case "days", "weeks":
		days := calendarDays(za, zb)
		if unit == "weeks" {
			days /= 7
		}
		return float64(days), ""
	}
	months := calendarMonths(za, zb)
	switch unit {
	case "years":
		months /= 12
	case "quarters":
		months /= 3
	}
	return float64(months), ""
}

// wholeSeconds is a - b in whole seconds, toward zero.
func wholeSeconds(a, b time.Time) int64 {
	seconds := a.Unix() - b.Unix()
	nanos := a.Nanosecond() - b.Nanosecond()
	if nanos < 0 && seconds > 0 {
		seconds--
	} else if nanos > 0 && seconds < 0 {
		seconds++
	}
	return seconds
}

// calendarDays is the whole calendar days from b to a (in days), toward zero.
func calendarDays(a, b time.Time) int64 {
	da := time.Date(a.Year(), a.Month(), a.Day(), 0, 0, 0, 0, time.UTC)
	db := time.Date(b.Year(), b.Month(), b.Day(), 0, 0, 0, 0, time.UTC)
	days := (da.Unix() - db.Unix()) / 86400
	candidate := func(n int64) time.Time { return b.AddDate(0, 0, int(n)) }
	if !a.Before(b) {
		for days > 0 && candidate(days).After(a) {
			days--
		}
	} else {
		for days < 0 && candidate(days).Before(a) {
			days++
		}
	}
	return days
}

// calendarMonths is the whole months from b to a (in months), toward zero.
func calendarMonths(a, b time.Time) int64 {
	months := int64(a.Year()-b.Year())*12 + int64(a.Month()-b.Month())
	if !a.Before(b) {
		for months > 0 && clampedMonths(b, months).After(a) {
			months--
		}
	} else {
		for months < 0 && clampedMonths(b, months).Before(a) {
			months++
		}
	}
	return months
}

// formulaDateRange is dateRange(a, b): from the start of a to the start of b, in order. A day meets a moment as
// the moment at its midnight.
func formulaDateRange(tz *time.Location, a, b fpoint) (fdate, string) {
	if a.day != b.day {
		za, ok := zoned(tz, a)
		if !ok {
			return fdate{}, outOfRange()
		}
		zb, ok := zoned(tz, b)
		if !ok {
			return fdate{}, outOfRange()
		}
		a, b = atPoint(za), atPoint(zb)
	}
	if !formulaInstant(tz, a).After(formulaInstant(tz, b)) {
		return fdate{start: a, end: &b}, ""
	}
	return fdate{start: b, end: &a}, ""
}

// formulaPart is year(), month() (1 to 12), date() (day of the month), day() (1 Monday to 7 Sunday), hour(),
// minute(), week() (ISO week) and timestamp() (milliseconds).
func formulaPart(tz *time.Location, point fpoint, function string) float64 {
	t := civilTime(tz, point)
	switch function {
	case "year":
		return float64(t.Year())
	case "month":
		return float64(t.Month())
	case "date":
		return float64(t.Day())
	case "day":
		return float64((int(t.Weekday())+6)%7 + 1)
	case "hour":
		return float64(t.Hour())
	case "minute":
		return float64(t.Minute())
	case "week":
		_, week := t.ISOWeek()
		return float64(week)
	}
	return float64(formulaInstant(tz, point).UnixMilli())
}

func formulaFromTimestamp(millis float64) (fpoint, string) {
	if isInfOrNaN(millis) || millis > 9.3e18 || millis < -9.3e18 {
		return fpoint{}, outOfRange()
	}
	t := time.UnixMilli(int64(millis))
	if !inTimestampRange(t) {
		return fpoint{}, outOfRange()
	}
	return atPoint(t), ""
}

// formulaParseDate is parseDate: 2026-01-31, 2026-01-31T14:30[:00] (in the reader's zone), or a moment with Z
// or an offset.
func formulaParseDate(tz *time.Location, text string) (fpoint, string) {
	text = strings.TrimSpace(text)
	if !strings.ContainsAny(text, "T ") {
		if day, ok := parseCivilDate(text); ok {
			return fpoint{day: true, t: day}, ""
		}
	}
	if t, ok := parseCivilDateTime(text, tz, true); ok {
		return atPoint(t), ""
	}
	if t, ok := parseCivilDateTime(text, tz, false); ok {
		return atPoint(t), ""
	}
	runes := []rune(text)
	if len(runes) > 40 {
		runes = runes[:40]
	}
	return fpoint{}, fmt.Sprintf(
		"parseDate() cannot read \"%s\". Use a date like 2026-01-31 or 2026-01-31T14:30.", string(runes))
}

func digitsAt(text string, at, count int) (int, bool) {
	if at+count > len(text) {
		return 0, false
	}
	value := 0
	for i := at; i < at+count; i++ {
		if !isDigit(text[i]) {
			return 0, false
		}
		value = value*10 + int(text[i]-'0')
	}
	return value, true
}

// parseCivilDate reads YYYY-MM-DD (or ±YYYYYY-MM-DD) as a day.
func parseCivilDate(text string) (time.Time, bool) {
	day, rest, ok := parseDatePrefix(text)
	return day, ok && rest == ""
}

func parseDatePrefix(text string) (time.Time, string, bool) {
	year, at := 0, 0
	if text != "" && (text[0] == '+' || text[0] == '-') {
		value, ok := digitsAt(text, 1, 6)
		if !ok {
			return time.Time{}, "", false
		}
		if text[0] == '-' {
			if value == 0 {
				return time.Time{}, "", false
			}
			value = -value
		}
		year, at = value, 7
	} else {
		value, ok := digitsAt(text, 0, 4)
		if !ok {
			return time.Time{}, "", false
		}
		year, at = value, 4
	}
	if at >= len(text) || text[at] != '-' {
		return time.Time{}, "", false
	}
	month, ok := digitsAt(text, at+1, 2)
	if !ok || at+3 >= len(text) || text[at+3] != '-' {
		return time.Time{}, "", false
	}
	day, ok := digitsAt(text, at+4, 2)
	if !ok || year < -9999 || year > 9999 || month < 1 || month > 12 || day < 1 ||
		day > daysIn(year, time.Month(month)) {
		return time.Time{}, "", false
	}
	return time.Date(year, time.Month(month), day, 0, 0, 0, 0, time.UTC), text[at+6:], true
}

// parseCivilDateTime reads a date, T or a space, and HH[:MM[:SS[.fraction]]]; with offset, then Z or ±HH[:MM]
// (a moment), otherwise nothing more (a wall clock in tz).
func parseCivilDateTime(text string, tz *time.Location, offset bool) (time.Time, bool) {
	day, rest, ok := parseDatePrefix(text)
	if !ok || rest == "" || (rest[0] != 'T' && rest[0] != 't' && rest[0] != ' ') {
		return time.Time{}, false
	}
	rest = rest[1:]
	hour, ok := digitsAt(rest, 0, 2)
	if !ok || hour > 23 {
		return time.Time{}, false
	}
	rest = rest[2:]
	minute, second, nanos := 0, 0, 0
	if strings.HasPrefix(rest, ":") {
		if minute, ok = digitsAt(rest, 1, 2); !ok || minute > 59 {
			return time.Time{}, false
		}
		rest = rest[3:]
		if strings.HasPrefix(rest, ":") {
			if second, ok = digitsAt(rest, 1, 2); !ok || second > 60 {
				return time.Time{}, false
			}
			if second == 60 {
				second = 59
			}
			rest = rest[3:]
			if strings.HasPrefix(rest, ".") || strings.HasPrefix(rest, ",") {
				end := 1
				for end < len(rest) && isDigit(rest[end]) {
					end++
				}
				if end == 1 || end > 10 {
					return time.Time{}, false
				}
				fraction := rest[1:end] + strings.Repeat("0", 10-end)
				nanos, _ = strconv.Atoi(fraction)
				rest = rest[end:]
			}
		}
	}
	if !offset {
		if rest != "" {
			return time.Time{}, false
		}
		t := time.Date(day.Year(), day.Month(), day.Day(), hour, minute, second, nanos, tz)
		return t, inTimestampRange(t)
	}
	var shift int
	switch {
	case rest == "Z" || rest == "z":
	case rest != "" && (rest[0] == '+' || rest[0] == '-'):
		hours, ok := digitsAt(rest, 1, 2)
		if !ok {
			return time.Time{}, false
		}
		minutes := 0
		tail := rest[3:]
		if strings.HasPrefix(tail, ":") {
			tail = tail[1:]
		}
		if tail != "" {
			if minutes, ok = digitsAt(tail, 0, 2); !ok || len(tail) != 2 {
				return time.Time{}, false
			}
		}
		if hours > 25 || minutes > 59 {
			return time.Time{}, false
		}
		shift = hours*3600 + minutes*60
		if rest[0] == '-' {
			shift = -shift
		}
	default:
		return time.Time{}, false
	}
	t := time.Date(day.Year(), day.Month(), day.Day(), hour, minute, second, nanos, time.UTC).
		Add(-time.Duration(shift) * time.Second)
	return t, inTimestampRange(t)
}

var formulaDateTokens = []string{"YYYY", "YY", "MMMM", "MMM", "MM", "M", "DD", "D", "dddd", "ddd", "HH", "H", "hh",
	"h", "mm", "A"}

// formulaFormatDate is formatDate(date, pattern) with the tokens of spec 15.6; text in […] stays as is.
func formulaFormatDate(tz *time.Location, point fpoint, pattern string) string {
	t := civilTime(tz, point)
	month := formulaMonths[t.Month()-1]
	weekday := formulaWeekdays[(int(t.Weekday())+6)%7]
	twelve := t.Hour() % 12
	if twelve == 0 {
		twelve = 12
	}
	pad := func(value, width int) string {
		if value < 0 {
			return "-" + fmt.Sprintf("%0*d", width-1, -value)
		}
		return fmt.Sprintf("%0*d", width, value)
	}
	var out strings.Builder
	rest := pattern
	for rest != "" {
		if literal, ok := strings.CutPrefix(rest, "["); ok {
			inside, after, found := strings.Cut(literal, "]")
			if !found {
				inside, after = literal, ""
			}
			out.WriteString(inside)
			rest = after
			continue
		}
		token := ""
		for _, candidate := range formulaDateTokens {
			if strings.HasPrefix(rest, candidate) {
				token = candidate
				break
			}
		}
		if token == "" {
			_, size := utf8.DecodeRuneInString(rest)
			out.WriteString(rest[:size])
			rest = rest[size:]
			continue
		}
		switch token {
		case "YYYY":
			out.WriteString(pad(t.Year(), 4))
		case "YY":
			out.WriteString(pad(((t.Year()%100)+100)%100, 2))
		case "MMMM":
			out.WriteString(month)
		case "MMM":
			out.WriteString(month[:3])
		case "MM":
			out.WriteString(pad(int(t.Month()), 2))
		case "M":
			out.WriteString(strconv.Itoa(int(t.Month())))
		case "DD":
			out.WriteString(pad(t.Day(), 2))
		case "D":
			out.WriteString(strconv.Itoa(t.Day()))
		case "dddd":
			out.WriteString(weekday)
		case "ddd":
			out.WriteString(weekday[:3])
		case "HH":
			out.WriteString(pad(t.Hour(), 2))
		case "H":
			out.WriteString(strconv.Itoa(t.Hour()))
		case "hh":
			out.WriteString(pad(twelve, 2))
		case "h":
			out.WriteString(strconv.Itoa(twelve))
		case "mm":
			out.WriteString(pad(t.Minute(), 2))
		default:
			if t.Hour() < 12 {
				out.WriteString("AM")
			} else {
				out.WriteString("PM")
			}
		}
		rest = rest[len(token):]
	}
	return out.String()
}
