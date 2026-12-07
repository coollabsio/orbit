package jsonx

import (
	"bytes"
	"encoding/json"
	"errors"
	"math"
	"strconv"
	"strings"
)

// Float is a float64 that encodes in the stored JSON format: 3 → `3.0`, 1e16 → `1e+16`, 0.000001 → `1e-6`.
// Go's encoding writes `3`, `10000000000000000` and `0.000001`.
type Float float64

func (f Float) MarshalJSON() ([]byte, error) { return []byte(FormatFloat(float64(f))), nil }

// FormatFloat is the stored JSON text of a float64 (as serde_json 1.0.151 wrote it in Orbit 0.5.1): shortest
// round-trip digits, plain notation while the decimal point sits within 16 digits of the first one or within 4
// zeros after it, else `d.ddde±x`. NaN and ±Inf are `null`.
func FormatFloat(value float64) string {
	if math.IsNaN(value) || math.IsInf(value, 0) {
		return "null"
	}
	if value == 0 {
		if strconv.FormatFloat(value, 'g', -1, 64)[0] == '-' {
			return "-0.0"
		}
		return "0.0"
	}
	sci := strconv.FormatFloat(value, 'e', -1, 64) // -d.ddde±xx
	sign := ""
	if sci[0] == '-' {
		sign, sci = "-", sci[1:]
	}
	mantissa, expText, _ := strings.Cut(sci, "e")
	digits := strings.Replace(mantissa, ".", "", 1)
	exp, _ := strconv.Atoi(expText)
	length := len(digits)
	k := exp - (length - 1) // value = digits × 10^k
	kk := length + k        // position of the decimal point
	var out string
	switch {
	case 0 <= k && kk <= 16:
		out = digits + strings.Repeat("0", k) + ".0"
	case 0 < kk && kk <= 16:
		out = digits[:kk] + "." + digits[kk:]
	case -5 < kk && kk <= 0:
		out = "0." + strings.Repeat("0", -kk) + digits
	case length == 1:
		out = digits + "e" + exponent(kk-1)
	default:
		out = digits[:1] + "." + digits[1:] + "e" + exponent(kk-1)
	}
	return sign + out
}

// Decode parses JSON text. Numbers stay json.Number in the stored JSON format (see
// CanonicalNumber), so `1e2` encodes back as `100.0` and `-0` as `-0.0`. Numbers are rewritten only under a
// target of type *any, *map[string]any or *[]any.
func Decode(data []byte, v any) error {
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.UseNumber()
	if err := decoder.Decode(v); err != nil {
		return err
	}
	if decoder.More() {
		return &json.SyntaxError{}
	}
	var err error
	switch target := v.(type) {
	case *any:
		*target, err = canonical(*target)
	case *map[string]any:
		_, err = canonical(*target)
	case *[]any:
		_, err = canonical(*target)
	}
	return err
}

// CanonicalNumber reads JSON number text and writes it back in the stored JSON format: an integer that fits int64
// or uint64 keeps its text, any other number (`-0` included) is a float64. A number beyond the float64 range is an
// error.
func CanonicalNumber(text string) (json.Number, error) {
	if !strings.ContainsAny(text, ".eE") {
		if strings.HasPrefix(text, "-") {
			if i, err := strconv.ParseInt(text, 10, 64); err == nil && i != 0 {
				return json.Number(text), nil
			}
		} else if _, err := strconv.ParseUint(text, 10, 64); err == nil {
			return json.Number(text), nil
		}
	}
	f, err := strconv.ParseFloat(text, 64)
	if err != nil || math.IsInf(f, 0) {
		return "", errors.New("number out of range")
	}
	return json.Number(FormatFloat(f)), nil
}

// canonical rewrites the numbers of a decoded JSON value in place with CanonicalNumber.
func canonical(value any) (any, error) {
	switch v := value.(type) {
	case json.Number:
		return CanonicalNumber(string(v))
	case []any:
		for i, item := range v {
			c, err := canonical(item)
			if err != nil {
				return nil, err
			}
			v[i] = c
		}
	case map[string]any:
		for key, item := range v {
			c, err := canonical(item)
			if err != nil {
				return nil, err
			}
			v[key] = c
		}
	}
	return value, nil
}

// exponent is the exponent text of FormatFloat: a sign for positive exponents too (1e+16, 1e-7).
func exponent(e int) string {
	if e > 0 {
		return "+" + strconv.Itoa(e)
	}
	return strconv.Itoa(e)
}
