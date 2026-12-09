package jsonx

import (
	"math"
	"testing"
)

// Expected texts are the output of serde_json 1.0.151, which wrote the stored JSON of Orbit 0.5.1.
func TestFormatFloatMatchesSerdeJSON(t *testing.T) {
	cases := []struct {
		value float64
		want  string
	}{
		{0, "0.0"},
		{math.Copysign(0, -1), "-0.0"},
		{1, "1.0"},
		{0.30000000000000004, "0.30000000000000004"},
		{1e15, "1000000000000000.0"},
		{9007199254740992, "9007199254740992.0"},
		{1e16, "1e+16"},
		{1.5e16, "1.5e+16"},
		{1e19, "1e+19"},
		{1e21, "1e+21"},
		{123456789012345680, "1.2345678901234568e+17"},
		{3e100, "3e+100"},
		{math.MaxFloat64, "1.7976931348623157e+308"},
		{1e-5, "0.00001"},
		{0.000123, "0.000123"},
		{1e-6, "1e-6"},
		{1.5e-7, "1.5e-7"},
		{-2.5e-10, "-2.5e-10"},
		{math.SmallestNonzeroFloat64, "5e-324"},
		{2.2250738585072014e-308, "2.2250738585072014e-308"},
		{12345.678, "12345.678"},
		{123456789.125, "123456789.125"},
		{math.Inf(1), "null"},
		{math.NaN(), "null"},
	}
	for _, c := range cases {
		if got := FormatFloat(c.value); got != c.want {
			t.Errorf("FormatFloat(%v) = %s, want %s", c.value, got, c.want)
		}
	}
}

// Expected texts are what serde_json 1.0.151 writes after it reads the input as a JSON value.
func TestDecodeWritesNumbersBackAsSerdeJSON(t *testing.T) {
	cases := []struct{ input, want string }{
		{`[1.50,{"a":1e2}]`, `[1.5,{"a":100.0}]`},
		{`-0`, `-0.0`},
		{`0`, `0`},
		{`1.0`, `1.0`},
		{`0.1e1`, `1.0`},
		{`2.5E-10`, `2.5e-10`},
		{`1e-400`, `0.0`},
		{`18446744073709551615`, `18446744073709551615`},
		{`18446744073709551616`, `1.8446744073709552e+19`},
		{`-9223372036854775808`, `-9223372036854775808`},
		{`-9223372036854775809`, `-9.223372036854776e+18`},
	}
	for _, c := range cases {
		var value any
		if err := Decode([]byte(c.input), &value); err != nil {
			t.Fatalf("Decode(%s): %v", c.input, err)
		}
		got, err := Marshal(value)
		if err != nil || string(got) != c.want {
			t.Errorf("Decode then Marshal of %s = %s (%v), want %s", c.input, got, err, c.want)
		}
	}
	var value any
	if err := Decode([]byte(`1e400`), &value); err == nil {
		t.Errorf("Decode(1e400) = %v, want the error serde_json gives (number out of range)", value)
	}
}

// Floats inside `any` values (formula results, stored JSON read into maps) use the stored JSON format too.
func TestMarshalWritesFloatsInsideAnyLikeSerde(t *testing.T) {
	got, err := Marshal(map[string]any{"a": 1e16, "b": []any{3.0, 1.5e-7}, "c": struct {
		X float64 `json:"x"`
	}{1e19}})
	if err != nil {
		t.Fatal(err)
	}
	if want := `{"a":1e+16,"b":[3.0,1.5e-7],"c":{"x":1e+19}}`; string(got) != want {
		t.Fatalf("got %s, want %s", got, want)
	}
}
