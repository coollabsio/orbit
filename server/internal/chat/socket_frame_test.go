package chat

import (
	"testing"
	"time"
)

func TestAnActivityFrameTakesAnAbsenceOfADayAtMost(t *testing.T) {
	frame, err := parseClientFrame([]byte(`{"type":"activity","idle":false,"away":true,"absent_ms":60000}`))
	if err != nil || !frame.away || frame.absent == nil || *frame.absent != time.Minute {
		t.Fatalf("frame %+v %v", frame, err)
	}
	if frame, err := parseClientFrame([]byte(`{"type":"activity","idle":true}`)); err != nil || frame.absent != nil {
		t.Fatalf("without absent_ms: %+v %v", frame, err)
	}
	for _, bad := range []string{`-1`, `86400001`, `1.5`, `"5"`, `null`} {
		if _, err := parseClientFrame([]byte(`{"type":"activity","idle":true,"absent_ms":` + bad + `}`)); err == nil {
			t.Fatalf("took absent_ms %s", bad)
		}
	}
}
