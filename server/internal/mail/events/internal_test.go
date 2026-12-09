package events

import "testing"

// Unit tests of the event readers.

func TestReadsIsoTimesWithZones(t *testing.T) {
	for text, want := range map[string]int64{
		"1970-01-01T00:00:01Z":             1000,
		"1970-01-01T00:00:01.5Z":           1500,
		"1970-01-01T01:00:01.2345+01:00":   1234,
		"2019-11-05T16:33:54.9070259Z":     1_572_971_634_907,
		"2024-11-22T23:41:11.894719+00:00": 1_732_318_871_894,
	} {
		if got := isoMillis(&text); got == nil || *got != want {
			t.Errorf("%s: %v, want %d", text, got, want)
		}
	}
	if got := isoMillis(some("yesterday")); got != nil {
		t.Errorf("yesterday: %d", *got)
	}
}

func TestPolicyRefusalsGetAPolicyStatus(t *testing.T) {
	if !hasEnhanced("550 5.7.1 blocked") || hasEnhanced("550 blocked 2024") {
		t.Error("hasEnhanced")
	}
	if got := policy(some("550 5.7.1 x")); *got != "550 5.7.1 x" {
		t.Error(*got)
	}
	if got := policy(some("blocked")); *got != "5.7.1 blocked" {
		t.Error(*got)
	}
}
