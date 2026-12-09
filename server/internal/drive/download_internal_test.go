package drive

import "testing"

func rangeOf(value string, size uint64) byteRange { return evaluateRange(&value, size) }

func TestRangeForms(t *testing.T) {
	if got := evaluateRange(nil, 10); got.kind != rangeFull {
		t.Fatalf("no header: %+v", got)
	}
	for value, want := range map[string]byteRange{
		"bytes=0-3":  {rangePartial, 0, 3},
		"bytes=4-":   {rangePartial, 4, 9},
		"bytes=-3":   {rangePartial, 7, 9},
		"bytes=-30":  {rangePartial, 0, 9},
		"bytes=8-99": {rangePartial, 8, 9},
		"BYTES=1-2":  {rangePartial, 1, 2},
	} {
		if got := rangeOf(value, 10); got != want {
			t.Errorf("%s: %+v, want %+v", value, got, want)
		}
	}
	for _, value := range []string{"bytes=10-", "bytes=20-30", "bytes=5-2", "bytes=-0"} {
		if got := rangeOf(value, 10); got.kind != rangeUnsatisfiable {
			t.Errorf("%s: %+v, want unsatisfiable", value, got)
		}
	}
	for _, value := range []string{"bytes=0-1,4-5", "items=0-1", "bytes=x-1", "bytes=", "bytes=-", "bytes=+1-2"} {
		if got := rangeOf(value, 10); got.kind != rangeFull {
			t.Errorf("%s: %+v, want full", value, got)
		}
	}
}

func TestARangeOfAnEmptyFileIsUnsatisfiable(t *testing.T) {
	for _, value := range []string{"bytes=0-", "bytes=0-0", "bytes=-1"} {
		if got := rangeOf(value, 0); got.kind != rangeUnsatisfiable {
			t.Errorf("%s: %+v, want unsatisfiable", value, got)
		}
	}
}

func TestEntryNamesAreOneSafeSegment(t *testing.T) {
	for name, want := range map[string]string{
		"a/b\\c":     "a_b_c",
		"..":         "_",
		".":          "_",
		"x\u0007y":   "x_y",
		"report.pdf": "report.pdf",
	} {
		if got := entryName(name); got != want {
			t.Errorf("%q: %q, want %q", name, got, want)
		}
	}
}
