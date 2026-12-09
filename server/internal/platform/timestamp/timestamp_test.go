package timestamp

import (
	"encoding/json"
	"testing"
)

// The JSON form is chrono's to_rfc3339_opts(Millis, true): always three fraction digits and a Z.
func TestJSONIsRFC3339WithMillis(t *testing.T) {
	encoded, _ := json.Marshal(FromMillis(1_764_806_400_000))
	if string(encoded) != `"2025-12-04T00:00:00.000Z"` {
		t.Fatal(string(encoded))
	}
	var m Millis
	if err := json.Unmarshal([]byte(`"2025-12-04T01:00:00.5+01:00"`), &m); err != nil || m != 1_764_806_400_500 {
		t.Fatal(m, err)
	}
	if err := json.Unmarshal([]byte(`"2025-12-04T00:00:00.0001Z"`), &m); err == nil {
		t.Fatal("sub-millisecond precision accepted")
	}
}
