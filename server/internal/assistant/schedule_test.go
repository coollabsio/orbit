package assistant

import (
	"errors"
	"testing"
	"time"
)

func mustZone(t *testing.T, name string) *time.Location {
	t.Helper()
	loc, err := time.LoadLocation(name)
	if err != nil {
		t.Fatal(err)
	}
	return loc
}

func mustSchedule(t *testing.T, expr string) schedule {
	t.Helper()
	s, err := parseSchedule(expr)
	if err != nil {
		t.Fatalf("parseSchedule(%q): %v", expr, err)
	}
	return s
}

func TestScheduleNextInZone(t *testing.T) {
	berlin := mustZone(t, "Europe/Berlin")
	newYork := mustZone(t, "America/New_York")
	cases := []struct {
		name  string
		expr  string
		loc   *time.Location
		after time.Time
		want  time.Time
	}{
		{"monday 9:00 berlin", "0 9 * * 1", berlin,
			time.Date(2026, 12, 19, 12, 0, 0, 0, berlin), time.Date(2026, 12, 21, 9, 0, 0, 0, berlin)},
		{"strictly after", "0 9 * * *", berlin,
			time.Date(2026, 12, 19, 9, 0, 0, 0, berlin), time.Date(2026, 12, 20, 9, 0, 0, 0, berlin)},
		{"hourly at quarter past", "15 * * * *", newYork,
			time.Date(2026, 12, 19, 23, 20, 0, 0, newYork), time.Date(2026, 12, 20, 0, 15, 0, 0, newYork)},
		// 2:30 does not exist on 2027-03-28 in Berlin: the run is at the gap's end, 3:00, once.
		{"spring forward", "30 2 * * *", berlin,
			time.Date(2027, 3, 27, 12, 0, 0, 0, berlin), time.Date(2027, 3, 28, 3, 0, 0, 0, berlin)},
		{"fall back keeps the wall time", "0 9 * * *", newYork,
			time.Date(2027, 11, 6, 12, 0, 0, 0, newYork), time.Date(2027, 11, 7, 9, 0, 0, 0, newYork)},
		{"sunday as 7", "0 8 * * 7", berlin,
			time.Date(2026, 12, 19, 12, 0, 0, 0, berlin), time.Date(2026, 12, 20, 8, 0, 0, 0, berlin)},
		{"names", "0 8 * JAN MON-FRI", berlin,
			time.Date(2026, 12, 19, 12, 0, 0, 0, berlin), time.Date(2027, 1, 1, 8, 0, 0, 0, berlin)},
		{"leap day", "0 0 29 2 *", time.UTC,
			time.Date(2026, 12, 19, 0, 0, 0, 0, time.UTC), time.Date(2028, 2, 29, 0, 0, 0, 0, time.UTC)},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, ok := mustSchedule(t, c.expr).next(c.after, c.loc)
			if !ok || !got.Equal(c.want) {
				t.Fatalf("next = %v (%v), want %v", got.In(c.loc), ok, c.want)
			}
		})
	}
}

func TestScheduleNeverMatching(t *testing.T) {
	if _, ok := mustSchedule(t, "0 9 31 2 *").next(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC), time.UTC); ok {
		t.Fatal("February 31 matched")
	}
}

func TestScheduleDayFieldsMatchEither(t *testing.T) {
	// Both day fields restricted: a day matches when either does, as in cron.
	s := mustSchedule(t, "0 9 1 * 1")
	got, ok := s.next(time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC), time.UTC)
	if want := time.Date(2026, 12, 21, 9, 0, 0, 0, time.UTC); !ok || !got.Equal(want) {
		t.Fatalf("next = %v, want the Monday %v", got, want)
	}
	got, _ = s.next(time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC), time.UTC)
	if want := time.Date(2027, 1, 1, 9, 0, 0, 0, time.UTC); !got.Equal(want) {
		t.Fatalf("next = %v, want the 1st %v", got, want)
	}
}

func TestScheduleRejectsMoreThanHourly(t *testing.T) {
	for _, expr := range []string{"* * * * *", "*/30 * * * *", "0,30 9 * * *", "0-5 9 * * *"} {
		if _, err := parseSchedule(expr); !errors.Is(err, ErrBadSchedule) {
			t.Errorf("parseSchedule(%q) = %v, want ErrBadSchedule", expr, err)
		}
	}
}

func TestScheduleRejectsBadExpressions(t *testing.T) {
	for _, expr := range []string{"", "0 9 * *", "0 9 * * * *", "60 9 * * *", "0 24 * * *", "0 9 0 * *", "0 9 * 13 *",
		"0 9 * * 8", "0 9 * * FUNDAY", "0 9-7 * * *", "0 */0 * * *", "x 9 * * *"} {
		if _, err := parseSchedule(expr); !errors.Is(err, ErrBadSchedule) {
			t.Errorf("parseSchedule(%q) = %v, want ErrBadSchedule", expr, err)
		}
	}
}

func TestScheduleText(t *testing.T) {
	cases := []struct{ expr, zone, want string }{
		{"0 9 * * 1", "Europe/Berlin", "Mondays at 9:00 (Berlin time)"},
		{"30 17 * * 1,4", "America/New_York", "Mondays and Thursdays at 17:30 (New York time)"},
		{"0 8 * * MON,WED,FRI", "UTC", "Mondays, Wednesdays and Fridays at 8:00 (UTC)"},
		{"0 9 * * 1-5", "Europe/Berlin", "Weekdays at 9:00 (Berlin time)"},
		{"0 9 * * *", "America/Argentina/Buenos_Aires", "Every day at 9:00 (Buenos Aires time)"},
		{"15 * * * *", "UTC", "Every hour at :15 (UTC)"},
		{"0 7 1 * *", "Europe/Berlin", "Monthly on the 1st at 7:00 (Berlin time)"},
		{"0 7 22 * *", "UTC", "Monthly on the 22nd at 7:00 (UTC)"},
		{"0 9 1-7 * 1", "UTC", "On the schedule 0 9 1-7 * 1 (UTC)"},
		{"0 9,17 * * *", "UTC", "On the schedule 0 9,17 * * * (UTC)"},
	}
	for _, c := range cases {
		if got := scheduleText(c.expr, c.zone); got != c.want {
			t.Errorf("scheduleText(%q, %q) = %q, want %q", c.expr, c.zone, got, c.want)
		}
	}
}

// A run time a clock change skips runs at the end of the gap, on its own day: never an hour late, never the evening
// before (Santiago skips from 00:00 to 01:00).
func TestScheduleSkippedTimeRunsAtTheEndOfTheGap(t *testing.T) {
	for _, tc := range []struct {
		zone, cron    string
		after         time.Time
		want          string
		nextAfterWant string
	}{
		{"Europe/Berlin", "30 2 * * *", time.Date(2027, 3, 27, 12, 0, 0, 0, time.UTC), "2027-03-28 03:00 CEST", "2027-03-29 02:30 CEST"},
		{"America/Santiago", "30 0 * * *", time.Date(2027, 9, 4, 12, 0, 0, 0, time.UTC), "2027-09-05 01:00 -03", "2027-09-06 00:30 -03"},
	} {
		loc, err := time.LoadLocation(tc.zone)
		if err != nil {
			t.Fatal(err)
		}
		s, err := parseSchedule(tc.cron)
		if err != nil {
			t.Fatal(err)
		}
		at, ok := s.next(tc.after, loc)
		if got := at.In(loc).Format("2006-01-02 15:04 MST"); !ok || got != tc.want {
			t.Fatalf("%s %s: next = %s, want %s", tc.zone, tc.cron, got, tc.want)
		}
		then, _ := s.next(at, loc)
		if got := then.In(loc).Format("2006-01-02 15:04 MST"); got != tc.nextAfterWant {
			t.Fatalf("%s %s: the run after = %s, want %s", tc.zone, tc.cron, got, tc.nextAfterWant)
		}
	}
}
