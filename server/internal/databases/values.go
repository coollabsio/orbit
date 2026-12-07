package databases

import (
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/jsonx"
)

// Cell values, dates, parsing and checking a raw value against its property, display text and type
// conversion. Raw JSON values are decoded with jsonx.Decode (numbers as json.Number), as JSON values.

// DatePoint is a date (2026-11-09) or a UTC time (2026-11-09T14:00:00Z), stored normalized.
type DatePoint struct {
	Moment bool // a time; false: a day
	Text   string
}

// Less orders days before moments, then by text (the order of the variants).
func (p DatePoint) Less(other DatePoint) bool {
	if p.Moment != other.Moment {
		return !p.Moment
	}
	return p.Text < other.Text
}

// ParseDatePoint accepts YYYY-MM-DD, YYYY-MM-DDTHH:MM[:SS[.fraction]]Z and RFC 3339 times with an offset, which
// it stores as the UTC time.
func ParseDatePoint(value string) (DatePoint, bool) {
	day, timePart, hasTime := strings.Cut(value, "T")
	if !validDay(day) {
		return DatePoint{}, false
	}
	if !hasTime {
		return DatePoint{Text: day}, true
	}
	clock, zulu := strings.CutSuffix(timePart, "Z")
	if !zulu {
		if !strings.ContainsAny(timePart, "+-") {
			return DatePoint{}, false
		}
		moment, ok := parseTimestamp(value)
		if !ok {
			return DatePoint{}, false
		}
		return ParseDatePoint(moment.UTC().Format("2006-01-02T15:04:05Z"))
	}
	clock, fraction, hasFraction := strings.Cut(clock, ".")
	if !hasFraction {
		fraction = "0"
	}
	if fraction == "" || !allDigits(fraction) {
		return DatePoint{}, false
	}
	parts := strings.Split(clock, ":")
	number := func(part string, max int) (int, bool) {
		if len(part) != 2 || !allDigits(part) {
			return 0, false
		}
		value, _ := strconv.Atoi(part)
		return value, value <= max
	}
	var hour, minute, second int
	var ok bool
	switch len(parts) {
	case 2, 3:
		if hour, ok = number(parts[0], 23); !ok {
			return DatePoint{}, false
		}
		if minute, ok = number(parts[1], 59); !ok {
			return DatePoint{}, false
		}
		if len(parts) == 3 {
			if second, ok = number(parts[2], 59); !ok {
				return DatePoint{}, false
			}
		}
	default:
		return DatePoint{}, false
	}
	return DatePoint{Moment: true, Text: fmt.Sprintf("%sT%02d:%02d:%02dZ", day, hour, minute, second)}, true
}

// parseTimestamp parses an RFC 3339 time with an offset, for the inputs that
// reach it (a day, a 'T', a time and an offset).
func parseTimestamp(value string) (time.Time, bool) {
	for _, layout := range []string{time.RFC3339Nano, "2006-01-02T15:04Z07:00"} {
		if moment, err := time.Parse(layout, value); err == nil {
			return moment, true
		}
	}
	return time.Time{}, false
}

func allDigits(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

func validDay(day string) bool {
	if len(day) != 10 || day[4] != '-' || day[7] != '-' {
		return false
	}
	if !allDigits(day[0:4]) || !allDigits(day[5:7]) || !allDigits(day[8:10]) {
		return false
	}
	year, _ := strconv.Atoi(day[0:4])
	month, _ := strconv.Atoi(day[5:7])
	date, _ := strconv.Atoi(day[8:10])
	leap := year%4 == 0 && (year%100 != 0 || year%400 == 0)
	days := 0
	switch month {
	case 1, 3, 5, 7, 8, 10, 12:
		days = 31
	case 4, 6, 9, 11:
		days = 30
	case 2:
		days = 28
		if leap {
			days = 29
		}
	default:
		return false
	}
	return date >= 1 && date <= days
}

// DateValue is a date or a range; both ends are dates or both are times, and the end is not before the start.
type DateValue struct {
	Start DatePoint
	End   *DatePoint
}

func newDateValue(start DatePoint, end *DatePoint) (DateValue, bool) {
	if end != nil && (end.Moment != start.Moment || end.Less(start)) {
		return DateValue{}, false
	}
	return DateValue{Start: start, End: end}, true
}

// text is start or the ISO 8601 interval start/end.
func (d DateValue) text() string {
	if d.End != nil {
		return d.Start.Text + "/" + d.End.Text
	}
	return d.Start.Text
}

func dateValueFromText(text string) (DateValue, bool) {
	if start, end, ok := strings.Cut(text, "/"); ok {
		startPoint, ok := ParseDatePoint(strings.TrimSpace(start))
		if !ok {
			return DateValue{}, false
		}
		endPoint, ok := ParseDatePoint(strings.TrimSpace(end))
		if !ok {
			return DateValue{}, false
		}
		return newDateValue(startPoint, &endPoint)
	}
	point, ok := ParseDatePoint(text)
	if !ok {
		return DateValue{}, false
	}
	return newDateValue(point, nil)
}

type CellKind int

const (
	// CellPages: related page ids of a relation cell (stored in page_relations, never as a value).
	CellPages CellKind = iota
	CellText
	CellNumber
	// CellChoice: a select or status option id.
	CellChoice
	// CellChoices: multi_select option ids, unique, at most 100.
	CellChoices
	CellDate
	// CellPeople: workspace members, unique, at most 100.
	CellPeople
	// CellChecked: a ticked checkbox (an unticked one stores nothing).
	CellChecked
	CellURL
	// CellFiles: files of the row page, unique, at most 20.
	CellFiles
	// CellUniqueID: a unique ID number (the prefix is the property's).
	CellUniqueID
)

// CellValue is a stored (non-empty) value; nil *CellValue is empty. Which kind a property holds follows from
// its PropertyKind.
type CellValue struct {
	Kind     CellKind
	Pages    []id.ID   // CellPages
	Text     string    // CellText, CellChoice, CellURL
	Number   float64   // CellNumber
	Choices  []string  // CellChoices
	Date     DateValue // CellDate
	People   []id.ID   // CellPeople
	Files    []FileRef // CellFiles
	UniqueID int64     // CellUniqueID
}

// ToJSON is the value as clients read it and as it is stored (to_json).
func (v CellValue) ToJSON() any {
	switch v.Kind {
	case CellPages:
		return idStrings(v.Pages)
	case CellText, CellChoice, CellURL:
		return v.Text
	case CellNumber:
		return jsonx.Float(v.Number)
	case CellChoices:
		return nonNil(v.Choices)
	case CellDate:
		var end any
		if v.Date.End != nil {
			end = v.Date.End.Text
		}
		return map[string]any{"start": v.Date.Start.Text, "end": end}
	case CellPeople:
		return idStrings(v.People)
	case CellChecked:
		return true
	case CellFiles:
		return nonNil(v.Files)
	case CellUniqueID:
		return v.UniqueID
	}
	return nil
}

// StoredJSON is the value_json text of the value.
func (v CellValue) StoredJSON() string {
	text, _ := jsonx.Marshal(v.ToJSON())
	return string(text)
}

func idStrings(ids []id.ID) []string {
	out := make([]string, len(ids))
	for i, value := range ids {
		out[i] = value.String()
	}
	return out
}

// withOptionIDs is the value with its option ids replaced by ids (old id → new id).
func (v CellValue) withOptionIDs(ids map[string]string) CellValue {
	swap := func(optionID string) string {
		if next, ok := ids[optionID]; ok {
			return next
		}
		return optionID
	}
	switch v.Kind {
	case CellChoice:
		v.Text = swap(v.Text)
	case CellChoices:
		list := make([]string, len(v.Choices))
		for i, choice := range v.Choices {
			list[i] = swap(choice)
		}
		v.Choices = list
	}
	return v
}

// errInvalidValue is parse_value's Err(()).
var errInvalidValue = fmt.Errorf("invalid value")

// parseValue parses a value sent for (or stored under) a property of kind. (nil, nil) clears the value: null,
// "", [] and false are empty. Person ids are only checked for shape here; membership is checked by the caller.
// raw is a decoded JSON value (jsonx.Decode).
func parseValue(kind PropertyKind, raw any) (*CellValue, error) {
	if raw == nil {
		return nil, nil
	}
	uniqueStrings := func(raw any) ([]string, error) {
		items, ok := raw.([]any)
		if !ok || len(items) > MaxCellItems {
			return nil, errInvalidValue
		}
		seen := map[string]bool{}
		out := make([]string, 0, len(items))
		for _, item := range items {
			text, ok := item.(string)
			if !ok || seen[text] {
				return nil, errInvalidValue
			}
			seen[text] = true
			out = append(out, text)
		}
		return out, nil
	}
	switch kind.Type {
	case TypeText:
		text, ok := raw.(string)
		if !ok || utf8.RuneCountInString(text) > MaxTextChars {
			return nil, errInvalidValue
		}
		if text == "" {
			return nil, nil
		}
		return &CellValue{Kind: CellText, Text: text}, nil
	case TypeNumber:
		number, ok := asF64(raw)
		if !ok {
			return nil, errInvalidValue
		}
		return &CellValue{Kind: CellNumber, Number: number}, nil
	case TypeSelect, TypeStatus:
		text, ok := raw.(string)
		if !ok || !kind.HasOption(text) {
			return nil, errInvalidValue
		}
		return &CellValue{Kind: CellChoice, Text: text}, nil
	case TypeMultiSelect:
		ids, err := uniqueStrings(raw)
		if err != nil {
			return nil, err
		}
		for _, optionID := range ids {
			if !kind.HasOption(optionID) {
				return nil, errInvalidValue
			}
		}
		if len(ids) == 0 {
			return nil, nil
		}
		return &CellValue{Kind: CellChoices, Choices: ids}, nil
	case TypeDate:
		object, ok := raw.(map[string]any)
		if !ok {
			return nil, errInvalidValue
		}
		startText, ok := object["start"].(string)
		if !ok {
			return nil, errInvalidValue
		}
		for key := range object {
			if key != "start" && key != "end" {
				return nil, errInvalidValue
			}
		}
		start, ok := ParseDatePoint(startText)
		if !ok {
			return nil, errInvalidValue
		}
		var end *DatePoint
		if rawEnd, present := object["end"]; present && rawEnd != nil {
			endText, ok := rawEnd.(string)
			if !ok {
				return nil, errInvalidValue
			}
			point, ok := ParseDatePoint(endText)
			if !ok {
				return nil, errInvalidValue
			}
			end = &point
		}
		date, ok := newDateValue(start, end)
		if !ok {
			return nil, errInvalidValue
		}
		return &CellValue{Kind: CellDate, Date: date}, nil
	case TypePerson:
		texts, err := uniqueStrings(raw)
		if err != nil {
			return nil, err
		}
		people := make([]id.ID, 0, len(texts))
		for _, text := range texts {
			person, err := id.Parse(text)
			if err != nil {
				return nil, errInvalidValue
			}
			people = append(people, person)
		}
		if len(people) == 0 {
			return nil, nil
		}
		return &CellValue{Kind: CellPeople, People: people}, nil
	case TypeCheckbox:
		checked, ok := raw.(bool)
		if !ok {
			return nil, errInvalidValue
		}
		if !checked {
			return nil, nil
		}
		return &CellValue{Kind: CellChecked}, nil
	case TypeURL:
		text, ok := raw.(string)
		if !ok {
			return nil, errInvalidValue
		}
		if text == "" {
			return nil, nil
		}
		if !validURL(text) {
			return nil, errInvalidValue
		}
		return &CellValue{Kind: CellURL, Text: text}, nil
	case TypeEmail:
		return parseContact(raw, validEmail)
	case TypePhone:
		return parseContact(raw, validPhone)
	case TypeFiles:
		return parseFiles(raw)
	case TypeUniqueID:
		number, ok := asI64(raw)
		if !ok || number <= 0 {
			return nil, errInvalidValue
		}
		return &CellValue{Kind: CellUniqueID, UniqueID: number}, nil
	case TypeRelation:
		ids, err := parseRelationIDs(kind.Relation, raw)
		if err != nil || ids == nil {
			return nil, err
		}
		return &CellValue{Kind: CellPages, Pages: ids}, nil
	}
	// rollup, title, created_*, last_edited_*, button, formula
	return nil, errInvalidValue
}

// AcceptsValue: raw is a valid value for a property of kind (person ids are checked for shape only).
func AcceptsValue(kind PropertyKind, raw any) bool {
	_, err := parseValue(kind, raw)
	return err == nil
}

// asF64 is a JSON number as a finite float64.
func asF64(raw any) (float64, bool) {
	switch value := raw.(type) {
	case json.Number:
		number, err := strconv.ParseFloat(string(value), 64)
		if err != nil {
			// An out-of-range literal is rejected.
			return 0, false
		}
		return number, !isInfOrNaN(number)
	case float64:
		return value, !isInfOrNaN(value)
	case int64:
		return float64(value), true
	case int:
		return float64(value), true
	case jsonx.Float:
		return float64(value), !isInfOrNaN(float64(value))
	}
	return 0, false
}

// asI64 is an integer literal in the int64 range.
func asI64(raw any) (int64, bool) {
	switch value := raw.(type) {
	case json.Number:
		number, err := strconv.ParseInt(string(value), 10, 64)
		return number, err == nil
	case int64:
		return value, true
	case int:
		return int64(value), true
	}
	return 0, false
}

func isInfOrNaN(f float64) bool {
	return f != f || f > 1.7976931348623157e308 || f < -1.7976931348623157e308
}

// validURL: http or https with a host, no whitespace, at most 2,000 characters (the WHATWG URL rules
// for the special schemes).
func validURL(text string) bool {
	if utf8.RuneCountInString(text) > MaxURLChars || strings.IndexFunc(text, unicode.IsSpace) >= 0 {
		return false
	}
	return validHTTPURL(text)
}

func validHTTPURL(text string) bool {
	scheme, rest, ok := strings.Cut(text, ":")
	if !ok {
		return false
	}
	scheme = strings.ToLower(scheme)
	if scheme != "http" && scheme != "https" {
		return false
	}
	rest = strings.TrimLeft(rest, "/\\")
	end := strings.IndexAny(rest, "/?#\\")
	authority := rest
	if end >= 0 {
		authority = rest[:end]
	}
	if at := strings.LastIndex(authority, "@"); at >= 0 {
		authority = authority[at+1:]
	}
	host := authority
	if strings.HasPrefix(host, "[") {
		closing := strings.Index(host, "]")
		if closing < 0 {
			return false
		}
		port := host[closing+1:]
		host = host[:closing+1]
		if port != "" && (!strings.HasPrefix(port, ":") || !validPort(port[1:])) {
			return false
		}
		return len(host) > 2
	}
	if colon := strings.LastIndex(host, ":"); colon >= 0 {
		if !validPort(host[colon+1:]) {
			return false
		}
		host = host[:colon]
	}
	if host == "" {
		return false
	}
	for _, r := range host {
		if strings.ContainsRune(" #%/:<>?@[\\]^|", r) || r < 0x20 || r == 0x7f {
			return false
		}
	}
	return true
}

func validPort(port string) bool {
	if port == "" {
		return true
	}
	if !allDigits(port) {
		return false
	}
	value, err := strconv.Atoi(port)
	return err == nil && value <= 65535
}

// Email and phone properties, text values with a shape check.

const (
	maxEmailChars = 320
	maxPhoneChars = 50
)

// validEmail: one @ with text on both sides, no whitespace.
func validEmail(text string) bool {
	if utf8.RuneCountInString(text) > maxEmailChars || strings.IndexFunc(text, unicode.IsSpace) >= 0 {
		return false
	}
	local, domain, ok := strings.Cut(text, "@")
	return ok && local != "" && domain != "" && !strings.Contains(domain, "@")
}

// validPhone: digits, spaces and + - ( ) ., with at least one digit.
func validPhone(text string) bool {
	if utf8.RuneCountInString(text) > maxPhoneChars {
		return false
	}
	digit := false
	for _, r := range text {
		switch {
		case r >= '0' && r <= '9':
			digit = true
		case strings.ContainsRune(" +-().", r):
		default:
			return false
		}
	}
	return digit
}

func parseContact(raw any, valid func(string) bool) (*CellValue, error) {
	text, ok := raw.(string)
	if !ok {
		return nil, errInvalidValue
	}
	if text == "" {
		return nil, nil
	}
	if !valid(text) {
		return nil, errInvalidValue
	}
	return &CellValue{Kind: CellText, Text: text}, nil
}

// displayText is the display text of a value (the any → text conversion).
func displayText(kind PropertyKind, value CellValue) string {
	switch value.Kind {
	case CellText, CellURL:
		return value.Text
	case CellNumber:
		return formatNumber(value.Number)
	case CellChoice:
		return kind.OptionName(value.Text)
	case CellChoices:
		names := make([]string, len(value.Choices))
		for i, choice := range value.Choices {
			names[i] = kind.OptionName(choice)
		}
		return strings.Join(names, ", ")
	case CellDate:
		return value.Date.text()
	case CellPeople:
		return strings.Join(idStrings(value.People), ", ")
	case CellChecked:
		return "true"
	case CellPages:
		// Titles need the reader's access: exports use relations' titles.
		return ""
	case CellFiles:
		names := make([]string, len(value.Files))
		for i, file := range value.Files {
			names[i] = file.Name
		}
		return strings.Join(names, ", ")
	case CellUniqueID:
		return uniqueIDText(kind, value.UniqueID)
	}
	return ""
}

// formatNumber writes a float64 as the shortest digits, never an exponent.
func formatNumber(number float64) string {
	text := strconv.FormatFloat(number, 'f', -1, 64)
	if text == "-0" {
		return "-0"
	}
	return text
}

// Conversion is the result of a type change: the new kind and, for each converted row, its new value (nil
// clears it).
type Conversion struct {
	Kind   PropertyKind
	Values []RowValue
}

// RowValue is a row id (text) with an optional value.
type RowValue struct {
	Row   string
	Value *CellValue
}

// Convert converts the values of a property of old kind to newType (spec 4.2). Selects, multi-selects and
// statuses keep their options; person and computed types clear everything; any other change goes through the
// display text. values hold no nil values.
func Convert(old PropertyKind, newType PropertyType, values []RowValue) Conversion {
	oldType := old.Type
	if oldType == TypePerson || newType == TypePerson || newType == TypeFiles || newType == TypeUniqueID ||
		newType.Computed() {
		out := make([]RowValue, len(values))
		for i, value := range values {
			out[i] = RowValue{Row: value.Row}
		}
		return Conversion{Kind: DefaultKind(newType), Values: out}
	}
	optionType := func(t PropertyType) bool { return t == TypeSelect || t == TypeMultiSelect || t == TypeStatus }
	if optionType(oldType) && optionType(newType) {
		options := make([]StatusOption, len(old.Options))
		copy(options, old.Options)
		if oldType != TypeStatus {
			options = selectOptions(options)
		}
		kind := optionsKind(newType, options)
		out := make([]RowValue, len(values))
		for i, value := range values {
			var ids []string
			switch value.Value.Kind {
			case CellChoice:
				ids = []string{value.Value.Text}
			case CellChoices:
				ids = value.Value.Choices
			}
			var next *CellValue
			if newType == TypeMultiSelect {
				if len(ids) > 0 {
					next = &CellValue{Kind: CellChoices, Choices: ids}
				}
			} else if len(ids) > 0 {
				next = &CellValue{Kind: CellChoice, Text: ids[0]}
			}
			out[i] = RowValue{Row: value.Row, Value: next}
		}
		return Conversion{Kind: kind, Values: out}
	}
	texts := make([]rowText, len(values))
	for i, value := range values {
		texts[i] = rowText{row: value.Row, text: displayText(old, *value.Value)}
	}
	return fromText(newType, texts)
}

type rowText struct{ row, text string }

func optionsKind(t PropertyType, options []StatusOption) PropertyKind {
	switch t {
	case TypeSelect, TypeMultiSelect:
		return PropertyKind{Type: t, Options: selectOptions(options)}
	}
	for _, option := range options {
		if option.Group == GroupTodo {
			return PropertyKind{Type: TypeStatus, Options: options}
		}
	}
	defaults := defaultStatusOptions()
	return PropertyKind{Type: TypeStatus, Options: append([]StatusOption{defaults[0]}, options...)}
}

// scalarFromText is the text → type rule of spec 4.2 for a type without options (nil for the others).
func scalarFromText(newType PropertyType, text string) *CellValue {
	text = strings.TrimSpace(text)
	switch newType {
	case TypeText:
		text = takeChars(text, MaxTextChars)
		if text == "" {
			return nil
		}
		return &CellValue{Kind: CellText, Text: text}
	case TypeNumber:
		number, ok := parseRustF64(text)
		if !ok {
			return nil
		}
		return &CellValue{Kind: CellNumber, Number: number}
	case TypeURL:
		if !validURL(text) {
			return nil
		}
		return &CellValue{Kind: CellURL, Text: text}
	case TypeEmail:
		if !validEmail(text) {
			return nil
		}
		return &CellValue{Kind: CellText, Text: text}
	case TypePhone:
		if !validPhone(text) {
			return nil
		}
		return &CellValue{Kind: CellText, Text: text}
	case TypeCheckbox:
		for _, truthy := range []string{"true", "yes", "1", "x"} {
			if strings.EqualFold(text, truthy) && isASCII(text) {
				return &CellValue{Kind: CellChecked}
			}
		}
		return nil
	case TypeDate:
		date, ok := dateValueFromText(text)
		if !ok {
			return nil
		}
		return &CellValue{Kind: CellDate, Date: date}
	}
	return nil
}

func isASCII(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] >= 0x80 {
			return false
		}
	}
	return true
}

// parseRustF64 parses a float64 with a finite check: decimal literals with an optional sign and
// exponent, "inf"/"infinity"/"nan" (refused as not finite). No hex, no underscores, no surrounding spaces.
func parseRustF64(text string) (float64, bool) {
	body := strings.TrimLeft(text, "+-")
	if len(text)-len(body) > 1 || body == "" {
		return 0, false
	}
	for i := 0; i < len(body); i++ {
		c := body[i]
		if !(c >= '0' && c <= '9' || c == '.' || c == 'e' || c == 'E' || c == '+' || c == '-') {
			return 0, false
		}
	}
	if body[0] == 'e' || body[0] == 'E' || body == "." {
		return 0, false
	}
	number, err := strconv.ParseFloat(text, 64)
	if err != nil {
		return 0, false
	}
	return number, !isInfOrNaN(number)
}

func fromText(newType PropertyType, texts []rowText) Conversion {
	kind := DefaultKind(newType)
	if newType != TypeSelect && newType != TypeMultiSelect && newType != TypeStatus {
		out := make([]RowValue, len(texts))
		for i, text := range texts {
			out[i] = RowValue{Row: text.row, Value: scalarFromText(newType, text.text)}
		}
		return Conversion{Kind: kind, Values: out}
	}
	// Options from the distinct values, in first-seen order; values past 200 options clear.
	multi := newType == TypeMultiSelect
	var options []StatusOption
	ids := map[string]string{}
	out := make([]RowValue, 0, len(texts))
	for _, text := range texts {
		var names []string
		if multi {
			for _, name := range strings.Split(text.text, ",") {
				names = append(names, strings.TrimSpace(name))
			}
		} else {
			names = []string{strings.TrimSpace(text.text)}
		}
		var chosen []string
		for _, name := range names {
			name = takeChars(name, MaxNameChars)
			if name == "" {
				continue
			}
			optionID, ok := ids[name]
			if !ok {
				if len(options) >= MaxOptions {
					continue
				}
				optionID = id.New().String()
				options = append(options, StatusOption{ID: optionID, Name: name, Color: ColorDefault, Group: GroupTodo})
				ids[name] = optionID
			}
			if !containsString(chosen, optionID) && len(chosen) < MaxCellItems {
				chosen = append(chosen, optionID)
			}
		}
		var value *CellValue
		if multi {
			if len(chosen) > 0 {
				value = &CellValue{Kind: CellChoices, Choices: chosen}
			}
		} else if len(chosen) > 0 {
			value = &CellValue{Kind: CellChoice, Text: chosen[0]}
		}
		out = append(out, RowValue{Row: text.row, Value: value})
	}
	if len(options) > 0 {
		kind = optionsKind(newType, options)
	}
	return Conversion{Kind: kind, Values: out}
}

func containsString(list []string, value string) bool {
	for _, item := range list {
		if item == value {
			return true
		}
	}
	return false
}
