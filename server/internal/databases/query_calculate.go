package databases

// Footer calculations of a query (spec P2 4.3), as calculationResult of @orbit/database (calculate.ts): the
// server returns the number, and the client formats it.

import (
	"encoding/json"
	"math"
	"math/big"
	"slices"
	"strconv"
	"time"
)

// CalculationResult is a footer result before formatting.
type CalculationResult struct {
	// The count, the percentage (one decimal), the number, the epoch ms of the earliest or latest date (a day
	// counts from its local midnight), or the span of a date range in ms; nil when there is none (the average of
	// no values).
	Raw *float64 `json:"raw"`
	// Earliest and latest date: the point Raw comes from, a day (2026-11-05) or a UTC time to the second
	// (2026-11-05T10:00:00Z).
	Date *string `json:"date,omitempty"`
	// Date range: no value has a time, so the span counts whole days.
	DaysOnly *bool `json:"days_only,omitempty"`
}

func rawResult(raw float64) CalculationResult { return CalculationResult{Raw: &raw} }

// calculationResult is function over rows for property. Empty follows the filter's rule (a status without a
// value counts as its default option); a multi-select, person, relation or rollup list counts each item.
func calculationResult(rows []DatabaseRow, property *Property, function Calculation,
	location *time.Location) CalculationResult {
	var filled []*cell
	for i := range rows {
		if c := cellOf(&rows[i], property); c != nil {
			filled = append(filled, c)
		}
	}
	switch function {
	case "count_values":
		count := 0
		for _, c := range filled {
			count += len(calculationItems(c))
		}
		return tallyResult(function, len(rows), count)
	case "count_unique":
		unique := map[string]bool{}
		for _, c := range filled {
			for _, item := range calculationItems(c) {
				unique[item] = true
			}
		}
		return tallyResult(function, len(rows), len(unique))
	case "sum", "average", "median", "min", "max", "range":
		var numbers []float64
		for _, c := range filled {
			if c.kind == cellNumber {
				numbers = append(numbers, c.number)
			}
		}
		return CalculationResult{Raw: numeric(function, numbers)}
	case "earliest_date", "latest_date", "date_range":
		return dateResult(filled, function, location)
	}
	return tallyResult(function, len(rows), len(filled))
}

// tallyResult is a counting function over rows rows: count is the filled rows (empty, filled and their
// percentages), the values (count_values) or the different values (count_unique).
func tallyResult(function Calculation, rows, count int) CalculationResult {
	switch function {
	case "count_all":
		return rawResult(float64(rows))
	case "count_empty", "unchecked":
		return rawResult(float64(rows - count))
	case "percent_empty", "percent_unchecked":
		return rawResult(percent(rows-count, rows))
	case "percent_not_empty", "percent_checked":
		return rawResult(percent(count, rows))
	}
	return rawResult(float64(count))
}

// calculationItems is what count_values and count_unique count: each item of a list (options, people, pages,
// rollup texts), else the value itself. Two values have the same key exactly when the JSON of their API values
// is the same (JSON.stringify(apiValue(cell)) in calculate.ts).
func calculationItems(c *cell) []string {
	switch c.kind {
	case cellChoices, cellPages, cellList:
		return c.ids
	case cellPeople:
		out := make([]string, len(c.people))
		for i, person := range c.people {
			out[i] = person.String()
		}
		return out
	case cellText, cellChoice:
		return []string{"s" + c.text}
	case cellNumber:
		// JSON.stringify(-0) is 0.
		return []string{"n" + strconv.FormatFloat(c.number+0, 'g', -1, 64)}
	case cellChecked:
		return []string{"c"}
	case cellDate:
		end := ""
		if c.end != nil {
			end = c.end.text()
		}
		return []string{"d" + c.start.text() + "/" + end}
	case cellFiles:
		text, _ := json.Marshal(c.files)
		return []string{"f" + string(text)}
	}
	return nil
}

// percent is a share in percent with one decimal; 0 of no rows.
func percent(part, total int) float64 {
	if total == 0 {
		return 0
	}
	return jsRound(float64(part)/float64(total)*1000) / 10
}

func numeric(function Calculation, numbers []float64) *float64 {
	result := func(value float64) *float64 { return &value }
	if function == "sum" {
		sum := 0.0
		for _, number := range numbers {
			sum += number
		}
		return result(clean(sum))
	}
	if len(numbers) == 0 {
		return nil
	}
	sorted := slices.Clone(numbers)
	slices.Sort(sorted)
	first, last := sorted[0], sorted[len(sorted)-1]
	switch function {
	case "average":
		sum := 0.0
		for _, number := range sorted {
			sum += number
		}
		return average(sum, len(sorted))
	case "median":
		middle := len(sorted) / 2
		if len(sorted)%2 == 1 {
			return result(clean(sorted[middle]))
		}
		return result(clean((sorted[middle-1] + sorted[middle]) / 2))
	case "min":
		return result(first)
	case "max":
		return result(last)
	}
	return result(clean(last - first))
}

// average is the average of count numbers whose sum is sum, to four decimals.
func average(sum float64, count int) *float64 {
	value := clean(jsRound(sum/float64(count)*10_000) / 10_000)
	return &value
}

// timedPoint is a date point and its epoch ms (a day from its local midnight).
type timedPoint struct {
	millis int64
	at     point
}

// dateResult is the earliest start, the latest end (or start), or the span between them; a day counts from its
// local midnight in location. On equal times the first row's point wins.
func dateResult(filled []*cell, function Calculation, location *time.Location) CalculationResult {
	var earliest, latest *timedPoint
	daysOnly := true
	for _, c := range filled {
		if c.kind != cellDate {
			continue
		}
		end := c.start
		if c.end != nil {
			end = *c.end
		}
		daysOnly = daysOnly && c.start.isDay
		if start := (timedPoint{c.start.millis(location), c.start}); earliest == nil || start.millis < earliest.millis {
			earliest = &start
		}
		if last := (timedPoint{end.millis(location), end}); latest == nil || last.millis > latest.millis {
			latest = &last
		}
	}
	if earliest == nil || latest == nil {
		return CalculationResult{}
	}
	return dateOutcome(function, earliest, latest, daysOnly)
}

// dateOutcome is a date function's result from the earliest start and the latest end.
func dateOutcome(function Calculation, earliest, latest *timedPoint, daysOnly bool) CalculationResult {
	at := func(t *timedPoint) CalculationResult {
		date := t.at.secondText()
		result := rawResult(float64(t.millis))
		result.Date = &date
		return result
	}
	switch function {
	case "earliest_date":
		return at(earliest)
	case "latest_date":
		return at(latest)
	}
	result := rawResult(float64(latest.millis - earliest.millis))
	result.DaysOnly = &daysOnly
	return result
}

// jsRound is Math.round: the nearest integer, a half toward positive infinity.
func jsRound(number float64) float64 {
	floor := math.Floor(number)
	if number-floor >= 0.5 {
		return floor + 1
	}
	return floor
}

// clean is Number(number.toPrecision(15)): it drops binary noise (0.1 + 0.2 is 0.3). It rounds the exact decimal
// value half away from zero, as toPrecision does.
func clean(number float64) float64 {
	if number == 0 || math.IsInf(number, 0) || math.IsNaN(number) {
		return number + 0
	}
	exact := new(big.Float).SetFloat64(math.Abs(number)).Text('e', 800)
	mantissa, exponentText, _ := cutLast(exact, 'e')
	digits := mantissa[:1] + mantissa[2:]
	head, err := strconv.ParseUint(digits[:15], 10, 64)
	exponent, err2 := strconv.Atoi(exponentText)
	if err != nil || err2 != nil {
		return number
	}
	if digits[15] >= '5' {
		head++
	}
	rounded, err := strconv.ParseFloat(strconv.FormatUint(head, 10)+"e"+strconv.Itoa(exponent-14), 64)
	if err != nil {
		return number
	}
	return math.Copysign(rounded, number)
}

func cutLast(text string, separator byte) (before, after string, found bool) {
	for i := len(text) - 1; i >= 0; i-- {
		if text[i] == separator {
			return text[:i], text[i+1:], true
		}
	}
	return text, "", false
}
