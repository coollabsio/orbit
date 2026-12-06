package databases

// Formula values, what a property reads as inside a formula (spec 15.5) and the JSON a result
// writes into row.Values.

import (
	"fmt"
	"strings"
	"time"

	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/jsonx"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
)

// fpoint is a date point: a day without time (it has no zone; t is its midnight in UTC) or a moment.
type fpoint struct {
	day bool
	t   time.Time
}

func dayPoint(year int, month time.Month, day int) fpoint {
	return fpoint{day: true, t: time.Date(year, month, day, 0, 0, 0, 0, time.UTC)}
}

func atPoint(t time.Time) fpoint { return fpoint{t: t.UTC()} }

func (p fpoint) equal(other fpoint) bool { return p.day == other.day && p.t.Equal(other.t) }

// fdate is a date or a date range.
type fdate struct {
	start fpoint
	end   *fpoint
}

type fvalKind uint8

const (
	// valEmpty: no value, an empty number or date property, first([]).
	valEmpty fvalKind = iota
	valNumber
	valText
	valBool
	valDate
	valPerson
	valPage
	valList
)

type fval struct {
	kind   fvalKind
	number float64
	text   string // valText; valPage: the title
	flag   bool
	date   fdate
	id     id.ID // valPerson, valPage
	list   []fval
}

var emptyVal = fval{}

func numberVal(number float64) fval { return fval{kind: valNumber, number: number} }
func textVal(text string) fval      { return fval{kind: valText, text: text} }
func boolVal(flag bool) fval        { return fval{kind: valBool, flag: flag} }
func listVal(items []fval) fval     { return fval{kind: valList, list: items} }
func dateVal(point fpoint) fval     { return fval{kind: valDate, date: fdate{start: point}} }

// isEmpty is empty(): no value, "", 0 and [] (spec 15.5).
func (v fval) isEmpty() bool {
	switch v.kind {
	case valEmpty:
		return true
	case valNumber:
		return v.number == 0
	case valText:
		return v.text == ""
	case valList:
		return len(v.list) == 0
	}
	return false
}

// equal compares two values field by field.
func (v fval) equal(other fval) bool {
	if v.kind != other.kind {
		return false
	}
	switch v.kind {
	case valEmpty:
		return true
	case valNumber:
		return v.number == other.number
	case valText:
		return v.text == other.text
	case valBool:
		return v.flag == other.flag
	case valDate:
		return datesEqual(v.date, other.date)
	case valPerson:
		return v.id == other.id
	case valPage:
		return v.id == other.id && v.text == other.text
	}
	if len(v.list) != len(other.list) {
		return false
	}
	for i := range v.list {
		if !v.list[i].equal(other.list[i]) {
			return false
		}
	}
	return true
}

func datesEqual(a, b fdate) bool {
	if !a.start.equal(b.start) || (a.end == nil) != (b.end == nil) {
		return false
	}
	return a.end == nil || a.end.equal(*b.end)
}

// toJSON is the JSON written into row.Values, in the shape of a stored value of the type; ok false for no value
// (the key stays absent, as for an empty stored value).
func (v fval) toJSON() (any, bool) {
	switch v.kind {
	case valEmpty:
		return nil, false
	case valNumber:
		return jsonx.Float(v.number), true
	case valText:
		return v.text, true
	case valBool:
		return v.flag, true
	case valDate:
		var end any
		if v.date.end != nil {
			end = pointText(*v.date.end)
		}
		return map[string]any{"start": pointText(v.date.start), "end": end}, true
	case valPerson, valPage:
		return v.id.String(), true
	}
	items := make([]any, len(v.list))
	for i, item := range v.list {
		items[i], _ = item.toJSON()
	}
	return items, true
}

func yearText(year int, wide bool) string {
	if year < 0 {
		if wide {
			return fmt.Sprintf("-%06d", -year)
		}
		return fmt.Sprintf("-%04d", -year)
	}
	if wide && year > 9999 {
		return fmt.Sprintf("+%06d", year)
	}
	return fmt.Sprintf("%04d", year)
}

// pointText is YYYY-MM-DD or YYYY-MM-DDTHH:MM:SSZ, as stored dates are written.
func pointText(point fpoint) string {
	t := point.t
	if point.day {
		return fmt.Sprintf("%s-%02d-%02d", yearText(t.Year(), true), int(t.Month()), t.Day())
	}
	return fmt.Sprintf("%s-%02d-%02dT%02d:%02d:%02dZ", yearText(t.Year(), false), int(t.Month()), t.Day(), t.Hour(),
		t.Minute(), t.Second())
}

func parseFormulaPoint(point DatePoint) (fpoint, bool) {
	if !point.Moment {
		t, err := time.Parse("2006-01-02", point.Text)
		if err != nil {
			return fpoint{}, false
		}
		return fpoint{day: true, t: t}, true
	}
	t, err := time.Parse(time.RFC3339Nano, point.Text)
	if err != nil || !inTimestampRange(t) {
		return fpoint{}, false
	}
	return atPoint(t), true
}

func momentVal(millis timestamp.Millis) fval {
	t := time.UnixMilli(millis.Int64())
	if !inTimestampRange(t) {
		return emptyVal
	}
	return dateVal(atPoint(t))
}

// formulaPropertyType is how a property reads in a formula: its formula type, or why formulas cannot read it.
func formulaPropertyType(kind PropertyKind) (FormulaType, string) {
	switch kind.Type {
	case TypeTitle, TypeText, TypeURL, TypeEmail, TypePhone, TypeSelect, TypeStatus:
		return formulaScalar(FormulaText), ""
	case TypeNumber, TypeUniqueID:
		return formulaScalar(FormulaNumber), ""
	case TypeCheckbox:
		return formulaScalar(FormulaBoolean), ""
	case TypeDate, TypeCreatedTime, TypeLastEditedTime:
		return formulaScalar(FormulaDate), ""
	case TypeMultiSelect:
		return listOf(formulaScalar(FormulaText)), ""
	case TypePerson, TypeCreatedBy, TypeLastEditedBy:
		return listOf(formulaScalar(FormulaPerson)), ""
	case TypeFormula:
		return kind.Formula.ResultType, ""
	case TypeRelation:
		return listOf(formulaScalar(FormulaPage)), ""
	case TypeRollup:
		switch rollupResult(kind.Rollup.Function) {
		case rollupList:
			return listOf(formulaScalar(FormulaText)), ""
		case rollupDate:
			return formulaScalar(FormulaDate), ""
		}
		return formulaScalar(FormulaNumber), ""
	}
	return FormulaType{}, "Formulas cannot read " + strings.ReplaceAll(string(kind.Type), "_", " ") +
		" properties yet."
}

// formulaRead is the value of a non-formula property of row as a formula reads it.
func formulaRead(kind PropertyKind, row *DatabaseRow, raw any, present bool, pages map[string]RelatedPage) fval {
	switch kind.Type {
	case TypeTitle:
		return textVal(row.Title)
	case TypeCreatedTime:
		return momentVal(row.CreatedAt)
	case TypeLastEditedTime:
		return momentVal(row.UpdatedAt)
	case TypeCreatedBy:
		return listVal([]fval{{kind: valPerson, id: row.CreatedBy}})
	case TypeLastEditedBy:
		return listVal([]fval{{kind: valPerson, id: row.UpdatedBy}})
	case TypeRelation:
		return formulaRelated(raw, pages)
	case TypeRollup:
		return formulaRollup(raw, present, kind.Rollup.Function)
	}
	var value *CellValue
	if present {
		if parsed, err := parseValue(kind, raw); err == nil {
			value = parsed
		}
	}
	if value == nil {
		switch kind.Type {
		case TypeStatus:
			for _, option := range kind.Options {
				if option.Group == GroupTodo {
					return textVal(option.Name)
				}
			}
			return textVal("")
		case TypeNumber, TypeUniqueID, TypeDate:
			return emptyVal
		case TypeCheckbox:
			return boolVal(false)
		case TypeMultiSelect, TypePerson:
			return listVal([]fval{})
		}
		return textVal("")
	}
	switch value.Kind {
	case CellText, CellURL:
		return textVal(value.Text)
	case CellNumber:
		return numberVal(value.Number)
	case CellUniqueID:
		return numberVal(float64(value.UniqueID))
	case CellChoice:
		return textVal(kind.OptionName(value.Text))
	case CellChoices:
		items := make([]fval, len(value.Choices))
		for i, choice := range value.Choices {
			items[i] = textVal(kind.OptionName(choice))
		}
		return listVal(items)
	case CellDate:
		start, ok := parseFormulaPoint(value.Date.Start)
		if !ok {
			return emptyVal
		}
		date := fdate{start: start}
		if value.Date.End != nil {
			if end, ok := parseFormulaPoint(*value.Date.End); ok {
				date.end = &end
			}
		}
		return fval{kind: valDate, date: date}
	case CellPeople:
		items := make([]fval, len(value.People))
		for i, person := range value.People {
			items[i] = fval{kind: valPerson, id: person}
		}
		return listVal(items)
	case CellChecked:
		return boolVal(true)
	}
	return emptyVal
}

// formulaRelated is a relation cell (page ids after the relation pass) as pages with their titles.
func formulaRelated(raw any, pages map[string]RelatedPage) fval {
	items := []fval{}
	for _, text := range stringList(raw) {
		pageID, err := id.Parse(text)
		if err != nil {
			continue
		}
		items = append(items, fval{kind: valPage, id: pageID, text: pages[text].Title})
	}
	return listVal(items)
}

// formulaRollup is a rollup result: a number, a date {start, end} or texts (show original and unique).
func formulaRollup(raw any, present bool, function RollupFunction) fval {
	if !present && rollupResult(function) == rollupList {
		return listVal([]fval{})
	}
	if !present {
		return emptyVal
	}
	point := func(value any) (fpoint, bool) {
		text, ok := value.(string)
		if !ok {
			return fpoint{}, false
		}
		parsed, ok := ParseDatePoint(text)
		if !ok {
			return fpoint{}, false
		}
		return parseFormulaPoint(parsed)
	}
	switch value := raw.(type) {
	case []any, []string:
		items := []fval{}
		for _, text := range stringList(value) {
			items = append(items, textVal(text))
		}
		return listVal(items)
	case map[string]any:
		start, ok := point(value["start"])
		if !ok {
			return emptyVal
		}
		date := fdate{start: start}
		if end, ok := point(value["end"]); ok {
			date.end = &end
		}
		return fval{kind: valDate, date: date}
	case bool, string, nil:
		return emptyVal
	}
	if number, ok := asF64(raw); ok {
		return numberVal(number)
	}
	return emptyVal
}

// formulaCompare is the order of sort(), min and comparisons: numbers, texts, booleans and dates by value; no
// value first. ok false when the values cannot be ordered.
func formulaCompare(left, right fval, instant func(fpoint) time.Time) (int, bool) {
	switch {
	case left.kind == valEmpty && right.kind == valEmpty:
		return 0, true
	case left.kind == valEmpty:
		return -1, true
	case right.kind == valEmpty:
		return 1, true
	case left.kind != right.kind:
		return 0, false
	}
	switch left.kind {
	case valNumber:
		switch {
		case left.number < right.number:
			return -1, true
		case left.number > right.number:
			return 1, true
		case left.number == right.number:
			return 0, true
		}
		return 0, false
	case valText:
		return strings.Compare(left.text, right.text), true
	case valBool:
		switch {
		case left.flag == right.flag:
			return 0, true
		case !left.flag:
			return -1, true
		}
		return 1, true
	case valDate:
		return instant(left.date.start).Compare(instant(right.date.start)), true
	}
	return 0, false
}
