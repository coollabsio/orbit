package tokenapi

import (
	"testing"

	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
	"github.com/coollabsio/orbit/server/internal/tasks"
)

// A plan date is a day (at the offset after its UTC midnight) or an RFC 3339 time (plan_dates_take_a_day_or_a_time).
func TestParsePlanTime(t *testing.T) {
	noon, ok := ParsePlanTime("2026-12-01", NoonMS)
	if !ok {
		t.Fatal("a day must parse")
	}
	at, ok := ParsePlanTime("2026-12-01T12:00:00Z", 0)
	if !ok || at != noon {
		t.Fatalf("day at noon %v, time %v (%v)", noon, at, ok)
	}
	for _, raw := range []string{"next week", "2026-02-30", "2026-13-01", ""} {
		if _, ok := ParsePlanTime(raw, 0); ok {
			t.Errorf("%q must not parse", raw)
		}
	}
}

// A new cycle follows the last one and keeps its length in whole days; the first starts today and lasts two weeks.
func TestNextCycleSpan(t *testing.T) {
	now := timestamp.FromMillis(10*dayMS + 5000)
	start, length := nextCycleSpan(nil, now)
	if start != timestamp.FromMillis(10*dayMS) || length != 14*dayMS {
		t.Fatalf("first cycle: %v %v", start, length)
	}
	cycles := []tasks.CycleRecord{
		{StartsAt: timestamp.FromMillis(0), EndsAt: timestamp.FromMillis(3*dayMS + dayMS/2)},
		{StartsAt: timestamp.FromMillis(20 * dayMS), EndsAt: timestamp.FromMillis(20*dayMS + 1000)},
	}
	start, length = nextCycleSpan(cycles, now)
	if start != timestamp.FromMillis(20*dayMS+1000) || length != dayMS {
		t.Fatalf("after the last cycle (at least a day): %v %v", start, length)
	}
}
