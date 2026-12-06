package databases

// The evaluator. Every node costs a step, and list work costs steps by size, so one cell stops
// after maxFormulaSteps with the same result each time; a deadline per database read stops a slow read as a
// whole.

import (
	"fmt"
	"math"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"golang.org/x/text/cases"
	"golang.org/x/text/language"

	"github.com/coollabsio/orbit/server/internal/platform/id"
)

// formulaMember is a workspace member as name() and email() read them.
type formulaMember struct{ name, email string }

// evalContext is what every cell of one read shares.
type evalContext struct {
	tz       *time.Location
	now      time.Time
	people   map[id.ID]formulaMember
	deadline time.Time
	// Property names by index, for the message of a reference to a failed formula.
	names []string
}

const formulaTooSlow = "Formulas took too long for this database. Simplify them."

// evalError is a cell's error message.
type evalError string

func (e evalError) Error() string { return string(e) }

// formulaInput is a row's input to a formula: failed for a formula of this row that failed.
type formulaInput struct {
	val    fval
	failed bool
}

type machine struct {
	ctx    *evalContext
	inputs []formulaInput
	rowID  id.ID
	locals []fval
	steps  uint32
}

func finite(value float64) (fval, error) {
	if isInfOrNaN(value) {
		return fval{}, evalError("The result is not a finite number.")
	}
	return numberVal(value), nil
}

func textTooLong() error { return evalError("The text is longer than 10,000 characters.") }

func checkedText(value string) (fval, error) {
	if len(value) > maxFormulaResult && utf8.RuneCountInString(value) > maxFormulaResult {
		return fval{}, textTooLong()
	}
	return textVal(value), nil
}

func checkedList(items []fval) (fval, error) {
	if len(items) > maxFormulaList {
		return fval{}, evalError("A list in this formula has more than 1,000 items.")
	}
	return listVal(items), nil
}

func asText(value fval) string {
	if value.kind == valText {
		return value.text
	}
	return ""
}

func asList(value fval) []fval {
	if value.kind == valList {
		return value.list
	}
	return nil
}

func truthy(value fval) bool { return value.kind == valBool && value.flag }

// wholeIndex is an index argument as a whole number (toward zero).
func wholeIndex(value fval) (int64, bool) {
	if value.kind != valNumber || isInfOrNaN(value.number) {
		return 0, false
	}
	return saturatingInt(math.Trunc(value.number)), true
}

// saturatingInt is a float64 as an int64, saturated at the limits.
func saturatingInt(value float64) int64 {
	switch {
	case value >= math.MaxInt64:
		return math.MaxInt64
	case value <= math.MinInt64:
		return math.MinInt64
	case isInfOrNaN(value):
		return 0
	}
	return int64(value)
}

// sliceBounds are JavaScript slice bounds: a negative index counts from the end.
func sliceBounds(length int, start, end *int64) (int, int) {
	n := int64(length)
	clamp := func(at int64) int {
		if at < 0 {
			return int(max(n+at, 0))
		}
		return int(min(at, n))
	}
	from, to := 0, length
	if start != nil {
		from = clamp(*start)
	}
	if end != nil {
		to = clamp(*end)
	}
	return from, max(to, from)
}

func (m *machine) step(cost int) error {
	before := m.steps
	next := uint64(m.steps) + uint64(cost)
	if next > math.MaxUint32 {
		next = math.MaxUint32
	}
	m.steps = uint32(next)
	if m.steps > maxFormulaSteps {
		return evalError("This formula needs more than 2,000 steps for this row.")
	}
	if before/64 != m.steps/64 && time.Now().After(m.ctx.deadline) {
		return evalError(formulaTooSlow)
	}
	return nil
}

func (m *machine) instant(point fpoint) time.Time { return formulaInstant(m.ctx.tz, point) }

func (m *machine) same(left, right fval) bool {
	switch {
	case left.kind == valDate && right.kind == valDate:
		a, b := left.date, right.date
		if !m.instant(a.start).Equal(m.instant(b.start)) || (a.end == nil) != (b.end == nil) {
			return false
		}
		return a.end == nil || m.instant(*a.end).Equal(m.instant(*b.end))
	case left.kind == valPage && right.kind == valPage:
		return left.id == right.id
	case left.kind == valList && right.kind == valList:
		if len(left.list) != len(right.list) {
			return false
		}
		for i := range left.list {
			if !m.same(left.list[i], right.list[i]) {
				return false
			}
		}
		return true
	}
	return left.equal(right)
}

func (m *machine) order(left, right fval) (int, bool) { return formulaCompare(left, right, m.instant) }

func (m *machine) format(value fval) string {
	switch value.kind {
	case valNumber:
		return formatNumber(value.number)
	case valText:
		return value.text
	case valBool:
		return strconv.FormatBool(value.flag)
	case valDate:
		if value.date.end != nil {
			return pointText(value.date.start) + " → " + pointText(*value.date.end)
		}
		return pointText(value.date.start)
	case valPerson:
		return m.ctx.people[value.id].name
	case valPage:
		return value.text
	case valList:
		var out strings.Builder
		for at, item := range value.list {
			if at > 0 {
				out.WriteString(", ")
			}
			out.WriteString(m.format(item))
			if out.Len() > maxFormulaResult*4 {
				break
			}
		}
		return out.String()
	}
	return ""
}

func (m *machine) run(ir *fir) (fval, error) { return m.eval(ir) }

func (m *machine) eval(ir *fir) (fval, error) {
	if err := m.step(1); err != nil {
		return fval{}, err
	}
	switch ir.kind {
	case irConst:
		return ir.val, nil
	case irList:
		values := make([]fval, 0, len(ir.items))
		for _, item := range ir.items {
			value, err := m.eval(item)
			if err != nil {
				return fval{}, err
			}
			values = append(values, value)
		}
		return checkedList(values)
	case irProp:
		input := m.inputs[ir.index]
		if input.failed {
			name := ""
			if ir.index < len(m.ctx.names) {
				name = m.ctx.names[ir.index]
			}
			return fval{}, evalError(fmt.Sprintf("\"%s\" has an error.", name))
		}
		return input.val, nil
	case irLocal:
		return m.locals[ir.index], nil
	case irLet:
		value, err := m.eval(ir.items[0])
		if err != nil {
			return fval{}, err
		}
		m.locals = append(m.locals, value)
		result, err := m.eval(ir.items[1])
		m.locals = m.locals[:len(m.locals)-1]
		return result, err
	case irIf:
		test, err := m.eval(ir.items[0])
		if err != nil {
			return fval{}, err
		}
		if truthy(test) {
			return m.eval(ir.items[1])
		}
		return m.eval(ir.items[2])
	case irNegate:
		value, err := m.eval(ir.items[0])
		if err != nil {
			return fval{}, err
		}
		if value.kind == valNumber {
			return finite(-value.number)
		}
		return emptyVal, nil
	case irNot:
		value, err := m.eval(ir.items[0])
		if err != nil {
			return fval{}, err
		}
		return boolVal(!truthy(value)), nil
	case irBinary:
		left, err := m.eval(ir.items[0])
		if err != nil {
			return fval{}, err
		}
		switch ir.op {
		case opAnd:
			if !truthy(left) {
				return boolVal(false), nil
			}
			right, err := m.eval(ir.items[1])
			if err != nil {
				return fval{}, err
			}
			return boolVal(truthy(right)), nil
		case opOr:
			if truthy(left) {
				return boolVal(true), nil
			}
			right, err := m.eval(ir.items[1])
			if err != nil {
				return fval{}, err
			}
			return boolVal(truthy(right)), nil
		}
		right, err := m.eval(ir.items[1])
		if err != nil {
			return fval{}, err
		}
		return m.binary(ir.op, left, right)
	case irChain:
		if err := m.step(len(ir.rest)); err != nil {
			return fval{}, err
		}
		value, err := m.eval(ir.items[0])
		if err != nil {
			return fval{}, err
		}
		for _, step := range ir.rest {
			switch step.op {
			case opAnd:
				if truthy(value) {
					right, err := m.eval(step.ir)
					if err != nil {
						return fval{}, err
					}
					value = boolVal(truthy(right))
				} else {
					value = boolVal(false)
				}
			case opOr:
				if !truthy(value) {
					right, err := m.eval(step.ir)
					if err != nil {
						return fval{}, err
					}
					value = boolVal(truthy(right))
				} else {
					value = boolVal(true)
				}
			default:
				right, err := m.eval(step.ir)
				if err != nil {
					return fval{}, err
				}
				if value, err = m.binary(step.op, value, right); err != nil {
					return fval{}, err
				}
			}
		}
		return value, nil
	case irLambda:
		items, err := m.eval(ir.items[0])
		if err != nil {
			return fval{}, err
		}
		return m.lambda(ir.fn, asList(items), ir.items[1])
	}
	values := make([]fval, 0, len(ir.items))
	for _, arg := range ir.items {
		value, err := m.eval(arg)
		if err != nil {
			return fval{}, err
		}
		values = append(values, value)
	}
	return m.call(ir.fn, values)
}

func (m *machine) binary(op binaryOp, left, right fval) (fval, error) {
	switch op {
	case opEqual:
		return boolVal(m.same(left, right)), nil
	case opNotEqual:
		return boolVal(!m.same(left, right)), nil
	case opLess, opLessEqual, opGreater, opGreaterEqual:
		if left.kind == valEmpty || right.kind == valEmpty {
			return boolVal(false), nil
		}
		ordering, ok := m.order(left, right)
		if !ok {
			return boolVal(false), nil
		}
		switch op {
		case opLess:
			return boolVal(ordering < 0), nil
		case opLessEqual:
			return boolVal(ordering <= 0), nil
		case opGreater:
			return boolVal(ordering > 0), nil
		}
		return boolVal(ordering >= 0), nil
	case opAdd:
		if left.kind == valText || right.kind == valText {
			return checkedText(asText(left) + asText(right))
		}
	}
	if left.kind != valNumber || right.kind != valNumber {
		return emptyVal, nil
	}
	a, b := left.number, right.number
	switch op {
	case opAdd:
		return finite(a + b)
	case opSubtract:
		return finite(a - b)
	case opMultiply:
		return finite(a * b)
	case opDivide, opRemainder:
		if b == 0 {
			return fval{}, evalError("Division by zero.")
		}
		if op == opDivide {
			return finite(a / b)
		}
		return finite(math.Mod(a, b))
	}
	return finite(math.Pow(a, b))
}

func (m *machine) lambda(name string, items []fval, body *fir) (fval, error) {
	var kept []fval
	for at, item := range items {
		m.locals = append(m.locals, item, numberVal(float64(at)))
		result, err := m.eval(body)
		m.locals = m.locals[:len(m.locals)-2]
		if err != nil {
			return fval{}, err
		}
		if name == "map" {
			kept = append(kept, result)
			continue
		}
		if !truthy(result) {
			if name == "every" {
				return boolVal(false), nil
			}
			continue
		}
		switch name {
		case "filter":
			kept = append(kept, item)
		case "find":
			return item, nil
		case "findIndex":
			return numberVal(float64(at)), nil
		case "some":
			return boolVal(true), nil
		}
	}
	switch name {
	case "map", "filter":
		if kept == nil {
			kept = []fval{}
		}
		return checkedList(kept)
	case "find":
		return emptyVal, nil
	case "findIndex":
		return numberVal(-1), nil
	case "some":
		return boolVal(false), nil
	}
	return boolVal(true), nil
}

// formulaNumbers are the numbers of min, max, sum, mean and median: number arguments and the items of number
// lists, without empty values.
func formulaNumbers(args []fval) []float64 {
	var out []float64
	for _, arg := range args {
		switch arg.kind {
		case valNumber:
			out = append(out, arg.number)
		case valList:
			for _, item := range arg.list {
				if item.kind == valNumber {
					out = append(out, item.number)
				}
			}
		}
	}
	return out
}

func dateArg(value fval) (fdate, bool) { return value.date, value.kind == valDate }

// floatSum is the sum of values (it starts at -0.0).
func floatSum(values []float64) float64 {
	total := math.Copysign(0, -1)
	for _, value := range values {
		total += value
	}
	return total
}

// midpoint is the midpoint of a and b, without overflow.
func midpoint(a, b float64) float64 {
	const lo = 2.2250738585072014e-308 * 2
	const hi = math.MaxFloat64 / 2
	absA, absB := math.Abs(a), math.Abs(b)
	switch {
	case absA <= hi && absB <= hi:
		return (a + b) / 2
	case absA < lo:
		return a + b/2
	case absB < lo:
		return a/2 + b
	}
	return a/2 + b/2
}

// pow10i is 10f64.powi(n).
func pow10i(n int) float64 {
	result := 1.0
	for i := 0; i < abs(n); i++ {
		result *= 10
	}
	if n < 0 {
		return 1 / result
	}
	return result
}

func abs(n int) int {
	if n < 0 {
		return -n
	}
	return n
}

// parseRustFloat parses decimal text as a float64: no hex, no underscores; ok is false for a non-finite result.
func parseRustFloat(text string) (float64, bool) {
	at := 0
	if at < len(text) && (text[at] == '+' || text[at] == '-') {
		at++
	}
	digits := 0
	for at < len(text) && isDigit(text[at]) {
		at, digits = at+1, digits+1
	}
	if at < len(text) && text[at] == '.' {
		at++
		for at < len(text) && isDigit(text[at]) {
			at, digits = at+1, digits+1
		}
	}
	if digits == 0 {
		return 0, false
	}
	if at < len(text) && (text[at] == 'e' || text[at] == 'E') {
		at++
		if at < len(text) && (text[at] == '+' || text[at] == '-') {
			at++
		}
		exponent := 0
		for at < len(text) && isDigit(text[at]) {
			at, exponent = at+1, exponent+1
		}
		if exponent == 0 {
			return 0, false
		}
	}
	if at != len(text) {
		return 0, false
	}
	value, err := strconv.ParseFloat(text, 64)
	if err != nil && !isRangeError(err) {
		return 0, false
	}
	return value, !isInfOrNaN(value)
}

// rustLower lower-cases text (full Unicode case mapping). A Caser keeps state, so each call makes its own.
func rustLower(text string) string {
	if isASCII(text) {
		return strings.ToLower(text)
	}
	return cases.Lower(language.Und).String(text)
}

// rustUpper upper-cases text (full Unicode case mapping).
func rustUpper(text string) string {
	if isASCII(text) {
		return strings.ToUpper(text)
	}
	return cases.Upper(language.Und).String(text)
}

func (m *machine) call(name string, args []fval) (fval, error) {
	size := 0
	for _, arg := range args {
		switch arg.kind {
		case valList:
			size += len(arg.list)
		case valText:
			size += len(arg.text) / 64
		}
	}
	if err := m.step(size / 4); err != nil {
		return fval{}, err
	}
	num := func(at int) (float64, bool) {
		if at < len(args) && args[at].kind == valNumber {
			return args[at].number, true
		}
		return 0, false
	}
	tz := m.ctx.tz
	switch name {
	case "empty":
		return boolVal(args[0].isEmpty()), nil
	case "equal":
		return boolVal(m.same(args[0], args[1])), nil
	case "unequal":
		return boolVal(!m.same(args[0], args[1])), nil
	case "length":
		if args[0].kind == valList {
			return numberVal(float64(len(args[0].list))), nil
		}
		return numberVal(float64(utf8.RuneCountInString(asText(args[0])))), nil
	case "substring":
		chars := []rune(asText(args[0]))
		var start, end *int64
		if at, ok := wholeIndex(args[1]); ok {
			at = max(at, 0)
			start = &at
		}
		if len(args) > 2 {
			if at, ok := wholeIndex(args[2]); ok {
				at = max(at, 0)
				end = &at
			}
		}
		from, to := sliceBounds(len(chars), start, end)
		return textVal(string(chars[from:to])), nil
	case "contains":
		return boolVal(strings.Contains(asText(args[0]), asText(args[1]))), nil
	case "lower":
		return textVal(rustLower(asText(args[0]))), nil
	case "upper":
		return checkedText(rustUpper(asText(args[0])))
	case "trim":
		return textVal(strings.TrimFunc(asText(args[0]), isRustWhitespace)), nil
	case "replace", "replaceAll":
		source, find, with := asText(args[0]), asText(args[1]), asText(args[2])
		if find == "" {
			return args[0], nil
		}
		count := strings.Count(source, find)
		if name == "replace" {
			count = min(count, 1)
		}
		if len(source)+count*max(len(with)-len(find), 0) > maxFormulaResult*4 {
			return fval{}, textTooLong()
		}
		return checkedText(strings.Replace(source, find, with, count))
	case "repeat":
		source := asText(args[0])
		times, _ := wholeIndex(args[1])
		times = max(times, 0)
		chars := int64(utf8.RuneCountInString(source))
		if chars > 0 && times > maxFormulaResult/chars || chars*times > maxFormulaResult {
			return fval{}, textTooLong()
		}
		return textVal(strings.Repeat(source, int(times))), nil
	case "format":
		return checkedText(m.format(args[0]))
	case "split":
		source := asText(args[0])
		separator := ""
		if len(args) > 1 {
			separator = asText(args[1])
		}
		var parts []fval
		if separator == "" {
			for _, r := range source {
				if len(parts) > maxFormulaList {
					break
				}
				parts = append(parts, textVal(string(r)))
			}
		} else {
			for _, part := range strings.SplitN(source, separator, maxFormulaList+2) {
				if len(parts) > maxFormulaList {
					break
				}
				parts = append(parts, textVal(part))
			}
		}
		if parts == nil {
			parts = []fval{}
		}
		return checkedList(parts)
	case "join":
		separator := ""
		if len(args) > 1 {
			separator = asText(args[1])
		}
		var out strings.Builder
		for at, item := range asList(args[0]) {
			if at > 0 {
				out.WriteString(separator)
			}
			out.WriteString(m.format(item))
			if out.Len() > maxFormulaResult*4 {
				return fval{}, textTooLong()
			}
		}
		return checkedText(out.String())
	case "link":
		return args[0], nil
	case "add":
		return m.binary(opAdd, args[0], args[1])
	case "subtract":
		return m.binary(opSubtract, args[0], args[1])
	case "multiply":
		return m.binary(opMultiply, args[0], args[1])
	case "divide":
		return m.binary(opDivide, args[0], args[1])
	case "mod":
		return m.binary(opRemainder, args[0], args[1])
	case "pow":
		return m.binary(opPower, args[0], args[1])
	case "abs", "ceil", "floor", "sqrt", "sign", "round":
		value, ok := num(0)
		if !ok {
			return emptyVal, nil
		}
		switch name {
		case "abs":
			return finite(math.Abs(value))
		case "ceil":
			return finite(math.Ceil(value))
		case "floor":
			return finite(math.Floor(value))
		case "sqrt":
			return finite(math.Sqrt(value))
		case "sign":
			switch {
			case value == 0:
				return finite(0)
			case value < 0:
				return finite(-1)
			}
			return finite(1)
		}
		placesArg, _ := num(1)
		places := int(math.Max(-15, math.Min(15, math.Trunc(placesArg))))
		scale := pow10i(places)
		return finite(math.Round(value*scale) / scale)
	case "min", "max", "sum", "mean", "median":
		values := formulaNumbers(args)
		if len(values) == 0 {
			if name == "sum" {
				return numberVal(0), nil
			}
			return emptyVal, nil
		}
		switch name {
		case "min":
			result := math.Inf(1)
			for _, value := range values {
				result = math.Min(result, value)
			}
			return finite(result)
		case "max":
			result := math.Inf(-1)
			for _, value := range values {
				result = math.Max(result, value)
			}
			return finite(result)
		case "sum":
			return finite(floatSum(values))
		case "mean":
			return finite(floatSum(values) / float64(len(values)))
		}
		sort.SliceStable(values, func(a, b int) bool {
			x, y := values[a], values[b]
			if x == y {
				return math.Signbit(x) && !math.Signbit(y)
			}
			return x < y
		})
		middle := len(values) / 2
		if len(values)%2 == 0 {
			return finite(midpoint(values[middle-1], values[middle]))
		}
		return finite(values[middle])
	case "toNumber":
		switch args[0].kind {
		case valNumber:
			return args[0], nil
		case valBool:
			if args[0].flag {
				return numberVal(1), nil
			}
			return numberVal(0), nil
		case valText:
			if value, ok := parseRustFloat(strings.TrimFunc(args[0].text, isRustWhitespace)); ok {
				return numberVal(value), nil
			}
			return emptyVal, nil
		case valDate:
			return numberVal(formulaPart(tz, args[0].date.start, "timestamp")), nil
		}
		return emptyVal, nil
	case "pi":
		return numberVal(math.Pi), nil
	case "e":
		return numberVal(math.E), nil
	case "now":
		return dateVal(atPoint(m.ctx.now)), nil
	case "today":
		return dateVal(formulaToday(tz, m.ctx.now)), nil
	case "dateAdd", "dateSubtract":
		date, ok := dateArg(args[0])
		amount, okAmount := num(1)
		if !ok || !okAmount {
			return emptyVal, nil
		}
		if name == "dateSubtract" {
			amount = -amount
		}
		shifted, message := formulaDateAdd(tz, date, amount, asText(args[2]))
		if message != "" {
			return fval{}, evalError(message)
		}
		return fval{kind: valDate, date: shifted}, nil
	case "dateBetween":
		a, okA := dateArg(args[0])
		b, okB := dateArg(args[1])
		if !okA || !okB {
			return emptyVal, nil
		}
		value, message := formulaDateBetween(tz, a.start, b.start, asText(args[2]))
		if message != "" {
			return fval{}, evalError(message)
		}
		return numberVal(value), nil
	case "dateStart", "dateEnd":
		date, ok := dateArg(args[0])
		if !ok {
			return emptyVal, nil
		}
		if name == "dateEnd" && date.end != nil {
			return dateVal(*date.end), nil
		}
		return dateVal(date.start), nil
	case "dateRange":
		a, okA := dateArg(args[0])
		b, okB := dateArg(args[1])
		if !okA || !okB {
			return emptyVal, nil
		}
		value, message := formulaDateRange(tz, a.start, b.start)
		if message != "" {
			return fval{}, evalError(message)
		}
		return fval{kind: valDate, date: value}, nil
	case "formatDate":
		date, ok := dateArg(args[0])
		if !ok {
			return textVal(""), nil
		}
		return checkedText(formulaFormatDate(tz, date.start, asText(args[1])))
	case "parseDate":
		point, message := formulaParseDate(tz, asText(args[0]))
		if message != "" {
			return fval{}, evalError(message)
		}
		return dateVal(point), nil
	case "year", "month", "date", "day", "hour", "minute", "week", "timestamp":
		date, ok := dateArg(args[0])
		if !ok {
			return emptyVal, nil
		}
		return numberVal(formulaPart(tz, date.start, name)), nil
	case "fromTimestamp":
		millis, ok := num(0)
		if !ok {
			return emptyVal, nil
		}
		point, message := formulaFromTimestamp(millis)
		if message != "" {
			return fval{}, evalError(message)
		}
		return dateVal(point), nil
	case "name", "email":
		read := func(value fval) fval {
			if value.kind != valPerson {
				return textVal("")
			}
			member := m.ctx.people[value.id]
			if name == "name" {
				return textVal(member.name)
			}
			return textVal(member.email)
		}
		if args[0].kind == valList {
			items := make([]fval, len(args[0].list))
			for i, item := range args[0].list {
				items[i] = read(item)
			}
			return listVal(items), nil
		}
		return read(args[0]), nil
	case "id":
		switch {
		case len(args) == 0:
			return textVal(m.rowID.String()), nil
		case args[0].kind == valPage:
			return textVal(args[0].id.String()), nil
		}
		return textVal(""), nil
	case "at":
		items := asList(args[0])
		at, _ := wholeIndex(args[1])
		index := at
		if at < 0 {
			index = int64(len(items)) + at
		}
		if index < 0 || index >= int64(len(items)) {
			return fval{}, evalError(fmt.Sprintf("at(): index %d is out of range (the list has %d items).", at,
				len(items)))
		}
		return items[index], nil
	case "first":
		if items := asList(args[0]); len(items) > 0 {
			return items[0], nil
		}
		return emptyVal, nil
	case "last":
		if items := asList(args[0]); len(items) > 0 {
			return items[len(items)-1], nil
		}
		return emptyVal, nil
	case "slice":
		var start, end *int64
		if len(args) > 1 {
			if at, ok := wholeIndex(args[1]); ok {
				start = &at
			}
		}
		if len(args) > 2 {
			if at, ok := wholeIndex(args[2]); ok {
				end = &at
			}
		}
		items := asList(args[0])
		from, to := sliceBounds(len(items), start, end)
		return listVal(append([]fval{}, items[from:to]...)), nil
	case "concat":
		out := []fval{}
		for _, arg := range args {
			out = append(out, asList(arg)...)
			if len(out) > maxFormulaList {
				return checkedList(out)
			}
		}
		return checkedList(out)
	case "sort":
		items := append([]fval{}, asList(args[0])...)
		sort.SliceStable(items, func(a, b int) bool {
			ordering, ok := m.order(items[a], items[b])
			return ok && ordering < 0
		})
		return listVal(items), nil
	case "reverse":
		items := asList(args[0])
		out := make([]fval, len(items))
		for i, item := range items {
			out[len(items)-1-i] = item
		}
		return listVal(out), nil
	case "unique":
		kept := []fval{}
		for _, item := range asList(args[0]) {
			seen := false
			for _, other := range kept {
				if m.same(other, item) {
					seen = true
					break
				}
			}
			if !seen {
				kept = append(kept, item)
			}
		}
		return listVal(kept), nil
	case "includes":
		for _, item := range asList(args[0]) {
			if m.same(item, args[1]) {
				return boolVal(true), nil
			}
		}
		return boolVal(false), nil
	case "flat":
		out := []fval{}
		for _, item := range asList(args[0]) {
			if item.kind == valList {
				out = append(out, item.list...)
			} else {
				out = append(out, item)
			}
			if len(out) > maxFormulaList {
				return checkedList(out)
			}
		}
		return checkedList(out)
	}
	return fval{}, evalError("This function needs a test.")
}

// isRustWhitespace reports Unicode White_Space.
func isRustWhitespace(r rune) bool {
	switch r {
	case '\t', '\n', '\v', '\f', '\r', ' ', 0x85, 0xA0, 0x1680, 0x2028, 0x2029, 0x202F, 0x205F, 0x3000:
		return true
	}
	return r >= 0x2000 && r <= 0x200A
}
