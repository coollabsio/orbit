package tasks

import (
	"testing"
	"time"
)

func recurAt(t *testing.T, value string) time.Time {
	t.Helper()
	at, err := time.Parse(time.RFC3339, value)
	if err != nil {
		t.Fatal(err)
	}
	return at
}

func recurRule(t *testing.T, frequency RecurrenceFrequency, interval uint16, base RecurrenceBase, anchor string) recurrenceSchedule {
	return recurrenceSchedule{Frequency: frequency, Interval: interval, Base: base, Anchor: recurAt(t, anchor), Zone: time.UTC}
}

func recurNext(t *testing.T, rule recurrenceSchedule, prevDue, completed string) string {
	t.Helper()
	var prev *time.Time
	if prevDue != "" {
		at := recurAt(t, prevDue)
		prev = &at
	}
	next, ok := nextDue(rule, prev, recurAt(t, completed))
	if !ok {
		t.Fatalf("no next due date after %s", completed)
	}
	return next.UTC().Format(time.RFC3339)
}

func recurExpect(t *testing.T, got, want string) {
	t.Helper()
	if got != want {
		t.Fatalf("next due = %s, want %s", got, want)
	}
}

const (
	recurMonday    = 1 << 0
	recurWednesday = 1 << 2
)

// The unit tests of the recurrence schedule.
func TestRecurrenceScheduleDueBase(t *testing.T) {
	daily := recurRule(t, FrequencyDaily, 1, BaseDue, "2026-11-02T09:00:00Z")
	recurExpect(t, recurNext(t, daily, "2026-11-02T09:00:00Z", "2026-11-02T08:00:00Z"), "2026-11-03T09:00:00Z")

	// due Nov 2, done Nov 7: Nov 4 and 6 are skipped, Nov 8 is the next date of the calendar
	everyTwoDays := recurRule(t, FrequencyDaily, 2, BaseDue, "2026-11-02T09:00:00Z")
	recurExpect(t, recurNext(t, everyTwoDays, "2026-11-02T09:00:00Z", "2026-11-07T18:00:00Z"), "2026-11-08T09:00:00Z")

	// early completion moves past the due date
	weekly := recurRule(t, FrequencyWeekly, 1, BaseDue, "2026-11-06T17:00:00Z")
	recurExpect(t, recurNext(t, weekly, "2026-11-06T17:00:00Z", "2026-11-04T10:00:00Z"), "2026-11-13T17:00:00Z")

	// without a due date the completion is the previous date
	early := recurRule(t, FrequencyDaily, 1, BaseDue, "2026-11-02T07:30:00Z")
	recurExpect(t, recurNext(t, early, "", "2026-11-05T15:00:00Z"), "2026-11-06T07:30:00Z")
}

func TestRecurrenceScheduleWeekdays(t *testing.T) {
	weekly := recurRule(t, FrequencyWeekly, 1, BaseDue, "2026-11-02T09:00:00Z")
	weekly.Weekdays = recurMonday | recurWednesday
	recurExpect(t, recurNext(t, weekly, "2026-11-02T09:00:00Z", "2026-11-02T10:00:00Z"), "2026-11-04T09:00:00Z")
	recurExpect(t, recurNext(t, weekly, "2026-11-04T09:00:00Z", "2026-11-04T10:00:00Z"), "2026-11-09T09:00:00Z")

	fortnightly := recurRule(t, FrequencyWeekly, 2, BaseDue, "2026-11-02T09:00:00Z")
	fortnightly.Weekdays = recurMonday | recurWednesday
	recurExpect(t, recurNext(t, fortnightly, "2026-11-04T09:00:00Z", "2026-11-04T10:00:00Z"), "2026-11-16T09:00:00Z")
}

func TestRecurrenceScheduleMonthsClampWithoutDrifting(t *testing.T) {
	monthly := recurRule(t, FrequencyMonthly, 1, BaseDue, "2026-01-31T12:00:00Z")
	recurExpect(t, recurNext(t, monthly, "2026-01-31T12:00:00Z", "2026-01-31T13:00:00Z"), "2026-02-28T12:00:00Z")
	recurExpect(t, recurNext(t, monthly, "2026-02-28T12:00:00Z", "2026-02-28T13:00:00Z"), "2026-03-31T12:00:00Z")

	bimonthly := recurRule(t, FrequencyMonthly, 2, BaseDue, "2026-01-15T12:00:00Z")
	recurExpect(t, recurNext(t, bimonthly, "2026-01-15T12:00:00Z", "2026-04-20T12:00:00Z"), "2026-05-15T12:00:00Z")

	leapDay := recurRule(t, FrequencyYearly, 1, BaseDue, "2028-02-29T12:00:00Z")
	recurExpect(t, recurNext(t, leapDay, "2028-02-29T12:00:00Z", "2028-02-29T13:00:00Z"), "2029-02-28T12:00:00Z")
}

func TestRecurrenceScheduleCompletionBase(t *testing.T) {
	afterDone := recurRule(t, FrequencyDaily, 3, BaseCompletion, "2026-11-02T09:00:00Z")
	afterDone.Weekdays = recurMonday // ignored off a weekly fixed calendar
	recurExpect(t, recurNext(t, afterDone, "2026-11-02T09:00:00Z", "2026-11-10T20:00:00Z"), "2026-11-13T09:00:00Z")

	monthly := recurRule(t, FrequencyMonthly, 1, BaseCompletion, "2026-01-01T08:00:00Z")
	recurExpect(t, recurNext(t, monthly, "", "2026-01-31T20:00:00Z"), "2026-02-28T08:00:00Z")
}

func TestRecurrenceScheduleKeepsLocalTimeAcrossDaylightSaving(t *testing.T) {
	budapest, ok := recurrenceZone("Europe/Budapest")
	if !ok {
		t.Fatal("Europe/Budapest is unknown")
	}
	weekly := recurRule(t, FrequencyWeekly, 1, BaseDue, "2026-10-19T07:00:00Z")
	weekly.Zone = budapest
	// 09:00 CEST on Oct 19; Budapest leaves summer time on Oct 25, so 09:00 CET is 08:00 UTC
	recurExpect(t, recurNext(t, weekly, "2026-10-19T07:00:00Z", "2026-10-19T10:00:00Z"), "2026-10-26T08:00:00Z")

	// Gap and fold: 02:30 in the spring gap is 03:30 CEST; 02:30 in the autumn fold is the
	// earlier 02:30 CEST.
	gap := recurRule(t, FrequencyDaily, 1, BaseDue, "2026-03-28T01:30:00Z") // 02:30 CET
	gap.Zone = budapest
	recurExpect(t, recurNext(t, gap, "2026-03-28T01:30:00Z", "2026-03-28T02:00:00Z"), "2026-03-29T01:30:00Z")
	fold := recurRule(t, FrequencyDaily, 1, BaseDue, "2026-10-24T00:30:00Z") // 02:30 CEST
	fold.Zone = budapest
	recurExpect(t, recurNext(t, fold, "2026-10-24T00:30:00Z", "2026-10-24T02:00:00Z"), "2026-10-25T00:30:00Z")
}

// Zone names from the bundled tzdb: any ASCII case, UTC and Etc/Unknown, and no host-only names.
func TestRecurrenceZoneNamesFollowJiff(t *testing.T) {
	for _, name := range []string{"Europe/Budapest", "europe/BUDAPEST", "utc", "Etc/Unknown", "America/Port-au-Prince"} {
		if _, ok := recurrenceZone(name); !ok {
			t.Errorf("%q should be a time zone", name)
		}
	}
	for _, name := range []string{"", "Local", "Mars/Olympus", "posix/Europe/Budapest", "right/UTC", "localtime",
		"Europe/Budapest "} {
		if _, ok := recurrenceZone(name); ok {
			t.Errorf("%q should not be a time zone", name)
		}
	}
	zone, _ := recurrenceZone("america/new_york")
	if zone.String() != "America/New_York" {
		t.Errorf("america/new_york loads %s", zone)
	}
	for lower, name := range recurrenceZones() {
		if _, err := time.LoadLocation(name); err != nil {
			t.Errorf("%s (%s): Go's tzdata lacks it: %v", name, lower, err)
		}
	}
}
