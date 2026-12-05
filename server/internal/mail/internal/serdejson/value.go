package serdejson

import (
	"math"
	"strconv"
	"strings"
)

// Kind is the type of a Value.
type Kind uint8

const (
	Null Kind = iota
	Bool
	Number
	String
	Array
	Object
)

// Value is a serde_json::Value. A nil *Value reads as absent: Get and the As methods return
// nothing for it, like an optional value in a chain.
type Value struct {
	Kind Kind
	Bool bool
	Num  Num
	Str  string
	Arr  []*Value
	Obj  map[string]*Value
}

type numKind uint8

const (
	posInt numKind = iota
	negInt
	float
)

// Num is a serde_json::Number: a u64, a negative i64, or a finite f64.
type Num struct {
	kind numKind
	u    uint64
	i    int64
	f    float64
}

// Parse reads a whole document as a Value (serde_json::from_slice::<Value>).
func Parse(data []byte) (*Value, error) {
	d := NewDecoder(data)
	v, err := d.Value()
	if err != nil {
		return nil, err
	}
	return v, d.End()
}

// Value reads one value (serde_json's deserialize_any into a Value).
func (d *Decoder) Value() (*Value, error) {
	c, ok := d.skipWS()
	if !ok {
		return nil, d.fail("EOF while parsing a value")
	}
	switch {
	case c == 'n':
		d.pos++
		return &Value{Kind: Null}, d.parseIdent("ull")
	case c == 't':
		d.pos++
		return &Value{Kind: Bool, Bool: true}, d.parseIdent("rue")
	case c == 'f':
		d.pos++
		return &Value{Kind: Bool}, d.parseIdent("alse")
	case c == '-':
		d.pos++
		n, err := d.parseInteger(false)
		return &Value{Kind: Number, Num: n}, err
	case isDigit(c):
		n, err := d.parseInteger(true)
		return &Value{Kind: Number, Num: n}, err
	case c == '"':
		d.pos++
		s, err := d.parseStr()
		return &Value{Kind: String, Str: s}, err
	case c == '[':
		if err := d.enter(); err != nil {
			return nil, err
		}
		d.pos++
		v := &Value{Kind: Array}
		first := true
		for {
			more, err := d.hasNextElement(&first)
			if err != nil {
				return nil, err
			}
			if !more {
				break
			}
			item, err := d.Value()
			if err != nil {
				return nil, err
			}
			v.Arr = append(v.Arr, item)
		}
		d.leave()
		return v, d.endSeq()
	case c == '{':
		if err := d.enter(); err != nil {
			return nil, err
		}
		d.pos++
		v := &Value{Kind: Object, Obj: map[string]*Value{}}
		first := true
		for {
			key, more, err := d.nextKey(&first)
			if err != nil {
				return nil, err
			}
			if !more {
				break
			}
			item, err := d.Value()
			if err != nil {
				return nil, err
			}
			v.Obj[key] = item // the last of duplicate keys wins, as Map::insert
		}
		d.leave()
		return v, d.endMap()
	}
	return nil, d.fail("expected value")
}

// Get is Value::get with a string key: the member of an object, else nil.
func (v *Value) Get(key string) *Value {
	if v == nil || v.Kind != Object {
		return nil
	}
	return v.Obj[key]
}

// Path follows object members, as `path.iter().try_fold(value, |v, k| v.get(k))`.
func (v *Value) Path(keys ...string) *Value {
	for _, key := range keys {
		v = v.Get(key)
	}
	return v
}

// AsStr is Value::as_str.
func (v *Value) AsStr() (string, bool) {
	if v == nil || v.Kind != String {
		return "", false
	}
	return v.Str, true
}

// AsF64 is Value::as_f64.
func (v *Value) AsF64() (float64, bool) {
	if v == nil || v.Kind != Number {
		return 0, false
	}
	switch v.Num.kind {
	case posInt:
		return float64(v.Num.u), true
	case negInt:
		return float64(v.Num.i), true
	}
	return v.Num.f, true
}

// AsI64 is Value::as_i64.
func (v *Value) AsI64() (int64, bool) {
	if v == nil || v.Kind != Number {
		return 0, false
	}
	switch v.Num.kind {
	case posInt:
		if v.Num.u <= math.MaxInt64 {
			return int64(v.Num.u), true
		}
	case negInt:
		return v.Num.i, true
	}
	return 0, false
}

// IsU64 is Number::is_u64 (a non-negative integer).
func (n Num) IsU64() bool { return n.kind == posInt }

// IsF64 is Number::is_f64 (a fraction, an exponent, -0 or an integer beyond 64 bits).
func (n Num) IsF64() bool { return n.kind == float }

// String is Number's Display: integers as digits, floats in zmij's shortest form ("1.5",
// "100.0", "1e+16", "1.5e-7").
func (n Num) String() string {
	switch n.kind {
	case posInt:
		return strconv.FormatUint(n.u, 10)
	case negInt:
		return strconv.FormatInt(n.i, 10)
	}
	return formatFloat(n.f)
}

func formatFloat(f float64) string {
	sign := ""
	if math.Signbit(f) {
		sign = "-"
		f = -f
	}
	if f == 0 {
		return sign + "0.0"
	}
	// shortest round-trip digits and the exponent of the first digit
	sci := strconv.FormatFloat(f, 'e', -1, 64)
	mantissa, expText, _ := strings.Cut(sci, "e")
	exp, _ := strconv.Atoi(expText)
	digits := strings.Replace(mantissa, ".", "", 1)
	n := len(digits)
	switch {
	case exp >= -5 && exp <= 15 && n-1 <= exp:
		return sign + digits + strings.Repeat("0", exp-(n-1)) + ".0"
	case exp >= 0 && exp <= 15:
		return sign + digits[:exp+1] + "." + digits[exp+1:]
	case exp >= -5 && exp < 0:
		return sign + "0." + strings.Repeat("0", -exp-1) + digits
	}
	out := sign + digits[:1]
	if n > 1 {
		out += "." + digits[1:]
	}
	if exp >= 0 {
		return out + "e+" + strconv.Itoa(exp)
	}
	return out + "e-" + strconv.Itoa(-exp)
}

// ---------------------------------------------------------------------------------- numbers

// pow10 is serde_json's POW10 table (1e0 … 1e308, each correctly rounded).
var pow10 = func() [309]float64 {
	var table [309]float64
	for i := range table {
		table[i], _ = strconv.ParseFloat("1e"+strconv.Itoa(i), 64)
	}
	return table
}()

func overflowU64(a, b uint64) bool {
	const max = math.MaxUint64
	return a >= max/10 && (a > max/10 || b > max%10)
}

func overflowI32(a, b int32) bool {
	const max = math.MaxInt32
	return a >= max/10 && (a > max/10 || b > max%10)
}

func floatNum(f float64) Num { return Num{kind: float, f: f} }

func (d *Decoder) parseInteger(positive bool) (Num, error) {
	if d.pos >= len(d.data) {
		return Num{}, d.fail("EOF while parsing a value")
	}
	c := d.data[d.pos]
	d.pos++
	switch {
	case c == '0':
		if isDigit(d.peekOrNull()) {
			return Num{}, d.fail("invalid number")
		}
		return d.parseNumber(positive, 0)
	case c >= '1' && c <= '9':
		significand := uint64(c - '0')
		for {
			next := d.peekOrNull()
			if !isDigit(next) {
				return d.parseNumber(positive, significand)
			}
			digit := uint64(next - '0')
			if overflowU64(significand, digit) {
				f, err := d.parseLongInteger(positive, significand)
				return floatNum(f), err
			}
			d.pos++
			significand = significand*10 + digit
		}
	}
	return Num{}, d.fail("invalid number")
}

func (d *Decoder) parseNumber(positive bool, significand uint64) (Num, error) {
	switch d.peekOrNull() {
	case '.':
		f, err := d.parseDecimal(positive, significand, 0)
		return floatNum(f), err
	case 'e', 'E':
		f, err := d.parseExponent(positive, significand, 0)
		return floatNum(f), err
	}
	if positive {
		return Num{kind: posInt, u: significand}, nil
	}
	neg := -int64(significand) // wrapping negation
	if neg >= 0 {
		// an underflow, or -0
		return floatNum(-float64(significand)), nil
	}
	return Num{kind: negInt, i: neg}, nil
}

func (d *Decoder) parseDecimal(positive bool, significand uint64, exponentBefore int32) (float64, error) {
	d.pos++
	var exponentAfter int32
	for isDigit(d.peekOrNull()) {
		digit := uint64(d.peekOrNull() - '0')
		if overflowU64(significand, digit) {
			return d.parseDecimalOverflow(positive, significand, exponentBefore+exponentAfter)
		}
		d.pos++
		significand = significand*10 + digit
		exponentAfter--
	}
	if exponentAfter == 0 {
		return 0, d.fail("invalid number")
	}
	exponent := exponentBefore + exponentAfter
	if c := d.peekOrNull(); c == 'e' || c == 'E' {
		return d.parseExponent(positive, significand, exponent)
	}
	return d.f64FromParts(positive, significand, exponent)
}

func (d *Decoder) parseExponent(positive bool, significand uint64, startingExp int32) (float64, error) {
	d.pos++
	positiveExp := true
	switch d.peekOrNull() {
	case '+':
		d.pos++
	case '-':
		d.pos++
		positiveExp = false
	}
	if d.pos >= len(d.data) {
		return 0, d.fail("EOF while parsing a value")
	}
	next := d.data[d.pos]
	d.pos++
	if !isDigit(next) {
		return 0, d.fail("invalid number")
	}
	exp := int32(next - '0')
	for isDigit(d.peekOrNull()) {
		digit := int32(d.peekOrNull() - '0')
		d.pos++
		if overflowI32(exp, digit) {
			return d.parseExponentOverflow(positive, significand == 0, positiveExp)
		}
		exp = exp*10 + digit
	}
	var final int32
	if positiveExp {
		final = saturatingAdd(startingExp, exp)
	} else {
		final = saturatingAdd(startingExp, -exp)
	}
	return d.f64FromParts(positive, significand, final)
}

func saturatingAdd(a, b int32) int32 {
	sum := int64(a) + int64(b)
	switch {
	case sum > math.MaxInt32:
		return math.MaxInt32
	case sum < math.MinInt32:
		return math.MinInt32
	}
	return int32(sum)
}

// f64FromParts is serde_json's (not correctly rounded) conversion without float_roundtrip.
func (d *Decoder) f64FromParts(positive bool, significand uint64, exponent int32) (float64, error) {
	f := float64(significand)
	for {
		abs := exponent
		if abs < 0 {
			abs = -abs // wraps for MinInt32, which stays negative: not in the table
		}
		if abs >= 0 && int(abs) < len(pow10) {
			if exponent >= 0 {
				f *= pow10[abs]
				if math.IsInf(f, 0) {
					return 0, d.fail("number out of range")
				}
			} else {
				f /= pow10[abs]
			}
			break
		}
		if f == 0 {
			break
		}
		if exponent >= 0 {
			return 0, d.fail("number out of range")
		}
		f /= 1e308
		exponent += 308
	}
	if positive {
		return f, nil
	}
	return -f, nil
}

func (d *Decoder) parseLongInteger(positive bool, significand uint64) (float64, error) {
	var exponent int32
	for {
		switch c := d.peekOrNull(); {
		case isDigit(c):
			d.pos++
			exponent++
		case c == '.':
			return d.parseDecimal(positive, significand, exponent)
		case c == 'e' || c == 'E':
			return d.parseExponent(positive, significand, exponent)
		default:
			return d.f64FromParts(positive, significand, exponent)
		}
	}
}

func (d *Decoder) parseDecimalOverflow(positive bool, significand uint64, exponent int32) (float64, error) {
	for isDigit(d.peekOrNull()) {
		d.pos++
	}
	if c := d.peekOrNull(); c == 'e' || c == 'E' {
		return d.parseExponent(positive, significand, exponent)
	}
	return d.f64FromParts(positive, significand, exponent)
}

func (d *Decoder) parseExponentOverflow(positive, zeroSignificand, positiveExp bool) (float64, error) {
	if !zeroSignificand && positiveExp {
		return 0, d.fail("number out of range")
	}
	for isDigit(d.peekOrNull()) {
		d.pos++
	}
	if positive {
		return 0, nil
	}
	return math.Copysign(0, -1), nil
}
